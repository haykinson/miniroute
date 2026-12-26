package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"flag"
	"fmt"
	geo "github.com/kellydunn/golang-geo"
	"github.com/ornen/go-sbs1"
	"github.com/weilunwu/go-geofence"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/timestamppb"
	"io"
	"math"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

func defineNorth() *geofence.Geofence {
	polygon := []*geo.Point{
		geo.NewPoint(33.9519407, -118.4362650),
		geo.NewPoint(33.9590602, -118.3768702),
		geo.NewPoint(33.9752902, -118.3785868),
		geo.NewPoint(33.9630468, -118.4462214),
	}

	fence := geofence.NewGeofence([][]*geo.Point{polygon, {}})
	return fence
}

func defineSouth() *geofence.Geofence {
	polygon := []*geo.Point{
		geo.NewPoint(33.9285849, -118.4249353),
		geo.NewPoint(33.9345669, -118.3772135),
		geo.NewPoint(33.9234571, -118.3744669),
		geo.NewPoint(33.9154800, -118.4184122),
	}

	fence := geofence.NewGeofence([][]*geo.Point{polygon, {}})
	return fence
}

const (
	locationUnknown = iota
	locationNorth   = iota
	locationSouth   = iota
)

type corridorRecord struct {
	FullCaptures int
	InNorth      bool
	InSouth      bool

	Processed bool
}

// The LAX Special Flight Rules Area (14 CFR 93.93-93.97) is flown along the Santa Monica
// VOR 132 radial, level at 3,500 ft MSL southeast-bound and 4,500 ft northwest-bound, at no
// more than 140 KIAS. Each pass along the radial is collected, then judged as a whole once the
// aircraft leaves. The limits leave room for VOR navigation, sloppy altitude holding, and
// climbing late or descending early.
const (
	smoLat = 34.01017
	smoLng = -118.45667
	// 132 magnetic plus the VOR's 15 degrees east variation
	sfraRadialTrue = 147.0

	// the part of the radial we look at, in nm from the VOR
	sfraAlongMin = 2.3
	sfraAlongMax = 5.7
	// positions farther than this from the radial end the pass
	sfraCrossMax = 2.5

	sfraMinSamples    = 5
	sfraMinProgress   = 2.0  // nm along the radial
	sfraCrossTol      = 1.25 // nm
	sfraCrossFraction = 0.9
	sfraAltFraction   = 0.7
	sfraMaxSpeed      = 200 // kt over the ground: 140 KIAS plus altitude and tailwind

	sfraAltitudeSoutheast = 3500
	sfraAltitudeNorthwest = 4500
	sfraAltTol            = 300 // ft, with pressure correction
	sfraAltTolUncorrected = 400 // ft, when no recent altimeter setting is available

	sfraSampleInterval = 2 * time.Second
	sfraPassGap        = 60 * time.Second
	sfraPassMaxLength  = 10 * time.Minute

	// altitudes and speeds older than this say nothing about the current position
	maxDataAge = 10 * time.Second
)

type sfraSample struct {
	At       time.Time
	Along    float64
	Cross    float64
	Altitude int // pressure altitude, as transmitted
	Speed    int // 0 if unknown
}

// radialPosition returns the distance in nm along the SFRA radial from the VOR, and the
// distance to the side of it.
func radialPosition(lat, lng float64) (along, cross float64) {
	north := (lat - smoLat) * 60
	east := (lng - smoLng) * 60 * math.Cos(33.95*math.Pi/180)
	sin, cos := math.Sincos(sfraRadialTrue * math.Pi / 180)
	return east*sin + north*cos, east*cos - north*sin
}

// evaluateSFRAPass decides whether a finished pass was an SFRA transition, and in which
// direction. correction is added to the pressure altitudes to get MSL.
func evaluateSFRAPass(pass []sfraSample, correction int, corrected bool) (int, bool) {
	if len(pass) < sfraMinSamples {
		return locationUnknown, false
	}

	progress := pass[len(pass)-1].Along - pass[0].Along
	if math.Abs(progress) < sfraMinProgress {
		return locationUnknown, false
	}

	direction, target := locationSouth, sfraAltitudeSoutheast
	if progress < 0 {
		direction, target = locationNorth, sfraAltitudeNorthwest
	}

	tolerance := sfraAltTol
	if !corrected {
		correction, tolerance = 0, sfraAltTolUncorrected
	}

	nearRadial, atAltitude := 0, 0
	var speeds []int
	for _, sample := range pass {
		if math.Abs(sample.Cross) <= sfraCrossTol {
			nearRadial++
		}
		diff := sample.Altitude + correction - target
		if diff >= -tolerance && diff <= tolerance {
			atAltitude++
		}
		if sample.Speed > 0 {
			speeds = append(speeds, sample.Speed)
		}
	}

	if len(speeds) > 0 {
		sort.Ints(speeds)
		if speeds[len(speeds)/2] > sfraMaxSpeed {
			return locationUnknown, false
		}
	}

	total := float64(len(pass))
	return direction, float64(nearRadial) >= sfraCrossFraction*total &&
		float64(atAltitude) >= sfraAltFraction*total
}

type measure struct {
	messagesReceived             uint64
	messagesWithErrors           uint64
	messagesWithAltitude         uint64
	messagesWithTrack            uint64
	messagesWithCallsign         uint64
	messagesWithLocation         uint64
	messagesWithMatchingAltitude uint64
	messagesWithMatchingLocation uint64
	flightsCreated               uint64
	flightsExpired               uint64
	flightsOutputMiniroute       uint64
	flightsOutputSFRA            uint64
}

type flightInfo struct {
	Altitude   int
	AltitudeAt time.Time
	Speed      int
	SpeedAt    time.Time

	Callsign  string
	Direction int
	Expires   time.Time

	Captures int

	Miniroute corridorRecord
	SFRAPass  []sfraSample
}

func (f *flightInfo) String() string {
	return fmt.Sprintf("{%v %v %v %v %v miniroute:%+v sfraSamples:%v}",
		f.Altitude, f.Callsign, f.Direction, f.Expires.Format(time.RFC3339), f.Captures, f.Miniroute, len(f.SFRAPass))
}

// a flight that was seen in one of the corridors
type detection struct {
	Callsign  string
	Direction int
	Corridor  RecordDetectedFlightRequest_Corridor
}

type capturedRegistration struct {
	HexId    string
	Callsign string
}

type capturedTrack struct {
	HexId string
	Track float64
	Speed int
}

type capturedAltitude struct {
	HexId    string
	Altitude int
}

type capturedLocation struct {
	HexId    string
	Location int
	Lat      float64
	Lng      float64
}

func (c capturedLocation) Key() string {
	return c.HexId
}

func (c capturedAltitude) Key() string {
	return c.HexId
}

func (c capturedTrack) Key() string {
	return c.HexId
}

func (c capturedRegistration) Key() string {
	return c.HexId
}

type keyedCapture interface {
	Key() string
}

func outputFlight(output chan detection, grpcClient FlightServiceClient) {
	for flight := range output {
		var directionType RecordDetectedFlightRequest_Direction
		switch flight.Direction {
		case locationSouth:
			directionType = RecordDetectedFlightRequest_SOUTH
		case locationNorth:
			directionType = RecordDetectedFlightRequest_NORTH
		default:
			directionType = RecordDetectedFlightRequest_UNKNOWN
		}

		logger.Printf("flightInfo: Reg %s, Moving: %s, Corridor: %s\n", flight.Callsign, directionType, flight.Corridor)

		request := RecordDetectedFlightRequest{
			Callsign:  flight.Callsign,
			Direction: directionType,
			Timestamp: timestamppb.Now(),
			Corridor:  flight.Corridor,
		}

		if useGrpc {
			ctx, cancel := grpcContext()
			_, err := grpcClient.RecordDetectedFlight(ctx, &request)
			cancel()
			if err != nil {
				logger.Printf("Error sending data via gRPC: %v", err)
			}
		}
	}
}

const grpcTimeout = 10 * time.Second

// grpcContext has a deadline, so that a call on a dead connection fails instead of hanging.
func grpcContext() (context.Context, context.CancelFunc) {
	ctx := context.Background()
	if tlsCert == "" {
		// servers without TLS expect this
		ctx = metadata.AppendToOutgoingContext(ctx, "auth", "password")
	}
	return context.WithTimeout(ctx, grpcTimeout)
}

// detector follows each aircraft and decides when it has flown one of the corridors. The caller
// must hold the lock on flights.
type detector struct {
	flights map[string]*flightInfo
	expiry  time.Duration
	// returns the feet to add to pressure altitude to get MSL; false if not known
	pressureCorrection func(now time.Time) (int, bool)
}

func (d *detector) handle(capture keyedCapture, now time.Time) (detections []detection, created bool) {
	flight, ok := d.flights[capture.Key()]
	if !ok {
		flight = &flightInfo{Direction: locationUnknown, Expires: now.Add(d.expiry)}
		d.flights[capture.Key()] = flight
		created = true
	} else if flight.Expires.Before(now) && !flight.Miniroute.Processed {
		// consider this a new miniroute session if the last one is very old
		flight.Miniroute = corridorRecord{}
		flight.Direction = locationUnknown
		flight.Expires = now.Add(d.expiry)
	}

	flight.Captures++

	switch e := capture.(type) {
	case capturedRegistration:
		if len(e.Callsign) > 0 {
			flight.Callsign = e.Callsign
		}
	case capturedTrack:
		if e.Speed > 0 {
			flight.Speed = e.Speed
			flight.SpeedAt = now
		}
		// don't overwrite direction with Unknown; first detected direction is good enough unless it flips
		if direction := getDirection(e.Track); direction != locationUnknown {
			flight.Direction = direction
		}
	case capturedAltitude:
		flight.Altitude = e.Altitude
		flight.AltitudeAt = now
	case capturedLocation:
		if flight.altitudeFresh(now) && altitudeMiniroute(flight.Altitude) {
			if e.Location == locationNorth {
				flight.Miniroute.InNorth = true
			} else if e.Location == locationSouth {
				flight.Miniroute.InSouth = true
			}
		}
		if found, ok := d.trackSFRA(flight, e, now); ok {
			detections = append(detections, found)
		}
	default:
		panic("unknown capture type")
	}

	// if the flight was already output for miniroute, don't output it again
	if !flight.Miniroute.Processed && satisfiesMiniroute(flight, now) {
		flight.Miniroute.FullCaptures++

		if flight.Miniroute.FullCaptures >= 2 {
			flight.Miniroute.Processed = true
			detections = append(detections, detection{
				Callsign:  flight.Callsign,
				Direction: flight.Direction,
				Corridor:  RecordDetectedFlightRequest_CORRIDOR_MINIROUTE,
			})
		}
	}

	return detections, created
}

// trackSFRA adds a position to the current pass along the SFRA radial, or finishes the pass if
// the aircraft has left.
func (d *detector) trackSFRA(flight *flightInfo, e capturedLocation, now time.Time) (found detection, ok bool) {
	if n := len(flight.SFRAPass); n > 0 && now.Sub(flight.SFRAPass[n-1].At) > sfraPassGap {
		found, ok = d.finishSFRAPass(flight, now)
	}

	along, cross := radialPosition(e.Lat, e.Lng)
	if along < sfraAlongMin || along > sfraAlongMax || math.Abs(cross) > sfraCrossMax {
		if len(flight.SFRAPass) > 0 {
			found, ok = d.finishSFRAPass(flight, now)
		}
		return found, ok
	}

	if !flight.altitudeFresh(now) {
		return found, ok
	}
	if n := len(flight.SFRAPass); n > 0 && now.Sub(flight.SFRAPass[n-1].At) < sfraSampleInterval {
		return found, ok
	}

	sample := sfraSample{At: now, Along: along, Cross: cross, Altitude: flight.Altitude}
	if now.Sub(flight.SpeedAt) <= maxDataAge {
		sample.Speed = flight.Speed
	}
	flight.SFRAPass = append(flight.SFRAPass, sample)

	// something that lingers, like a helicopter, shouldn't pile up samples forever
	for now.Sub(flight.SFRAPass[0].At) > sfraPassMaxLength {
		flight.SFRAPass = flight.SFRAPass[1:]
	}
	return found, ok
}

func (d *detector) finishSFRAPass(flight *flightInfo, now time.Time) (detection, bool) {
	correction, corrected := d.pressureCorrection(now)
	direction, ok := evaluateSFRAPass(flight.SFRAPass, correction, corrected)
	flight.SFRAPass = nil

	if !ok || len(flight.Callsign) == 0 {
		return detection{}, false
	}
	return detection{
		Callsign:  flight.Callsign,
		Direction: direction,
		Corridor:  RecordDetectedFlightRequest_CORRIDOR_SFRA,
	}, true
}

// finishStalePasses judges passes of aircraft that we stopped hearing from along the way.
func (d *detector) finishStalePasses(now time.Time) (detections []detection) {
	for _, flight := range d.flights {
		if n := len(flight.SFRAPass); n > 0 && now.Sub(flight.SFRAPass[n-1].At) > sfraPassGap {
			if found, ok := d.finishSFRAPass(flight, now); ok {
				detections = append(detections, found)
			}
		}
	}
	return detections
}

// clientTLSConfig identifies us with certFile, and only trusts the server that has the key for
// the certificate in serverCertFile.
func clientTLSConfig(certFile, keyFile, serverCertFile string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	pem, err := os.ReadFile(serverCertFile)
	if err != nil {
		return nil, err
	}
	servers := x509.NewCertPool()
	if !servers.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("no certificate in %v", serverCertFile)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		RootCAs:      servers,
		MinVersion:   tls.VersionTLS13,
	}, nil
}

func processFlights(detector *detector, mutex *sync.Mutex, captures chan keyedCapture, measures chan measure, grpcClient FlightServiceClient) {
	output := make(chan detection)
	go outputFlight(output, grpcClient)

	staleTicker := time.NewTicker(15 * time.Second)
	defer staleTicker.Stop()

	for {
		var detections []detection
		created := false

		select {
		case capture, ok := <-captures:
			if !ok {
				return
			}
			mutex.Lock()
			detections, created = detector.handle(capture, time.Now())
			mutex.Unlock()
		case <-staleTicker.C:
			mutex.Lock()
			detections = detector.finishStalePasses(time.Now())
			mutex.Unlock()
		}

		if created {
			measures <- measure{flightsCreated: 1}
		}
		for _, found := range detections {
			if found.Corridor == RecordDetectedFlightRequest_CORRIDOR_SFRA {
				measures <- measure{flightsOutputSFRA: 1}
			} else {
				measures <- measure{flightsOutputMiniroute: 1}
			}
			output <- found
		}
	}
}

func (f *flightInfo) altitudeFresh(now time.Time) bool {
	return !f.AltitudeAt.IsZero() && now.Sub(f.AltitudeAt) <= maxDataAge
}

func satisfiesMiniroute(flight *flightInfo, now time.Time) bool {
	return len(flight.Callsign) > 0 &&
		flight.altitudeFresh(now) &&
		altitudeMiniroute(flight.Altitude) &&
		flight.Miniroute.InNorth &&
		flight.Miniroute.InSouth &&
		flight.Direction != locationUnknown
}

func altitudeMiniroute(altitude int) bool {
	return altitude > 2250 && altitude < 2750
}

const (
	weatherURL      = "https://aviationweather.gov/api/data/metar?ids=KLAX&format=json"
	weatherInterval = 15 * time.Minute
	weatherMaxAge   = 3 * time.Hour
)

// altimeter holds the latest altimeter setting reported at LAX. Aircraft transmit pressure
// altitude, which is off by about 1,000 ft per inHg from the MSL altitude that pilots fly.
type altimeter struct {
	mutex      sync.Mutex
	inHg       float64
	observedAt time.Time
}

func (a *altimeter) correction(now time.Time) (int, bool) {
	a.mutex.Lock()
	defer a.mutex.Unlock()

	if a.observedAt.IsZero() || now.Sub(a.observedAt) > weatherMaxAge {
		return 0, false
	}
	return int(math.Round((a.inHg - 29.92) * 1000)), true
}

func (a *altimeter) update(body io.Reader) error {
	var reports []struct {
		ObsTime int64   `json:"obsTime"`
		Altim   float64 `json:"altim"` // hPa
	}
	if err := json.NewDecoder(body).Decode(&reports); err != nil {
		return err
	}
	if len(reports) == 0 {
		return fmt.Errorf("no reports returned")
	}
	if reports[0].Altim < 950 || reports[0].Altim > 1060 {
		return fmt.Errorf("implausible altimeter setting: %v hPa", reports[0].Altim)
	}

	a.mutex.Lock()
	defer a.mutex.Unlock()
	a.inHg = reports[0].Altim / 33.8639
	a.observedAt = time.Unix(reports[0].ObsTime, 0)
	return nil
}

func (a *altimeter) fetch(client *http.Client) error {
	request, err := http.NewRequest(http.MethodGet, weatherURL, nil)
	if err != nil {
		return err
	}
	request.Header.Set("User-Agent", "adsb-parser/1.0")

	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %v", response.Status)
	}
	return a.update(io.LimitReader(response.Body, 1<<20))
}

func (a *altimeter) run() {
	client := &http.Client{Timeout: 15 * time.Second}
	for {
		if err := a.fetch(client); err != nil {
			logger.Printf("Could not get the LAX altimeter setting: %v", err)
		}
		if correction, ok := a.correction(time.Now()); ok {
			logger.Printf("Altitude correction from LAX altimeter: %+d ft", correction)
		} else {
			logger.Println("No recent LAX altimeter setting; using uncorrected altitudes")
		}
		time.Sleep(weatherInterval)
	}
}

func getDirection(track float64) int {
	if track >= 110 && track <= 160 {
		return locationSouth
	}
	if track >= 290 && track <= 350 {
		return locationNorth
	}

	return locationUnknown
}

func evaluateSBS1Message(message *sbs1.Message, north *geofence.Geofence, south *geofence.Geofence, captures chan keyedCapture, measures chan measure) bool {
	if message.MessageType != sbs1.MessageTypeTransmission {
		return false
	}

	recorded := false

	if transmissionTypesWithCallsign[message.TransmissionType] {
		captures <- capturedRegistration{
			HexId:    message.HexId,
			Callsign: strings.TrimSpace(message.Callsign),
		}
		measures <- measure{messagesWithCallsign: 1}
		recorded = true
	}

	if transmissionTypesWithAltitude[message.TransmissionType] {
		measures <- measure{messagesWithAltitude: 1}

		// zero means that the message had no altitude
		if message.Altitude != 0 {
			captures <- capturedAltitude{
				HexId:    message.HexId,
				Altitude: int(message.Altitude),
			}
			recorded = true
		}

		if message.Altitude >= 2250 && message.Altitude <= 4750 {
			measures <- measure{messagesWithMatchingAltitude: 1}
		}
	}

	if transmissionTypesWithTrack[message.TransmissionType] {
		captures <- capturedTrack{
			HexId: message.HexId,
			Track: message.Track.Degrees(),
			Speed: int(message.GroundSpeed),
		}
		measures <- measure{messagesWithTrack: 1}
		recorded = true
	}

	if transmissionTypesWithCoords[message.TransmissionType] &&
		!(message.Coordinates.Lat.E5() == 0 && message.Coordinates.Lng.E5() == 0) {

		lat := message.Coordinates.Lat.Degrees()
		long := message.Coordinates.Lng.Degrees()
		point := geo.NewPoint(lat, long)
		location := locationUnknown

		if north.Inside(point) {
			location = locationNorth
			measures <- measure{messagesWithMatchingLocation: 1}
		} else if south.Inside(point) {
			location = locationSouth
			measures <- measure{messagesWithMatchingLocation: 1}
		}

		captures <- capturedLocation{
			HexId:    message.HexId,
			Location: location,
			Lat:      lat,
			Lng:      long,
		}
		measures <- measure{messagesWithLocation: 1}
		recorded = true
	}

	return recorded
}

func processSBS1(north *geofence.Geofence, south *geofence.Geofence) {
	conn, err := net.Dial("tcp", fmt.Sprintf("%v:30003", sbsHost))

	if err != nil {
		logger.Fatal(err)
	}

	defer conn.Close()

	var grpcClient FlightServiceClient = nil

	if useGrpc {
		transport := insecure.NewCredentials()
		if tlsCert != "" || tlsKey != "" || tlsServerCert != "" {
			config, err := clientTLSConfig(tlsCert, tlsKey, tlsServerCert)
			if err != nil {
				logger.Fatalf("Could not set up TLS: %v", err)
			}
			transport = credentials.NewTLS(config)
		} else {
			logger.Println("WARNING: sending to the gRPC server without TLS")
		}

		grpcConn, err := grpc.NewClient(
			fmt.Sprintf("%v:%v", submitRpcHost, submitRpcPort),
			grpc.WithTransportCredentials(transport),
			// Drops a connection when sent data isn't acknowledged within Timeout. Servers
			// reject pings more often than every 5 minutes by default.
			grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 6 * time.Minute, Timeout: 20 * time.Second}),
		)
		if err != nil {
			logger.Fatal(fmt.Sprintf("Could not connect to gRPC (host:port=%v:%v): %v", submitRpcHost, submitRpcPort, err))
		}
		defer grpcConn.Close()

		grpcClient = NewFlightServiceClient(grpcConn)
	}

	var reader = sbs1.NewReader(conn)

	captures := make(chan keyedCapture)
	flights := make(map[string]*flightInfo)
	measures := make(chan measure)
	expiration, _ := time.ParseDuration("20m")
	cleanup, _ := time.ParseDuration("60m")

	cleanupTicker := time.NewTicker(1 * time.Minute)
	cleanupDone := make(chan bool)
	reportTicker := time.NewTicker(30 * time.Second)
	reportDone := make(chan bool)
	flightsMutex := &sync.Mutex{}

	go func() {
		for {
			select {
			case <-cleanupDone:
				return
			case <-cleanupTicker.C:
				flightsMutex.Lock()
				logger.Println("Cleaning up flights...")
				removed := 0
				for key, flight := range flights {
					if time.Now().Sub(flight.Expires) > cleanup && len(flight.SFRAPass) == 0 {
						delete(flights, key)
						removed++
					}
				}
				logger.Printf("Removed %v flights\n", removed)
				flightsMutex.Unlock()

				measures <- measure{flightsExpired: uint64(removed)}
			}
		}
	}()

	go func() {
		aggregateMeasure := measure{}

		// allows incomplete writes into aggregateMeasure
		go func() {
			for {
				select {
				case measure, ok := <-measures:
					if !ok {
						return
					}

					aggregateMeasure.messagesReceived += measure.messagesReceived
					aggregateMeasure.messagesWithErrors += measure.messagesWithErrors
					aggregateMeasure.flightsCreated += measure.flightsCreated
					aggregateMeasure.flightsExpired += measure.flightsExpired
					aggregateMeasure.flightsOutputMiniroute += measure.flightsOutputMiniroute
					aggregateMeasure.flightsOutputSFRA += measure.flightsOutputSFRA
					aggregateMeasure.messagesWithAltitude += measure.messagesWithAltitude
					aggregateMeasure.messagesWithCallsign += measure.messagesWithCallsign
					aggregateMeasure.messagesWithLocation += measure.messagesWithLocation
					aggregateMeasure.messagesWithTrack += measure.messagesWithTrack
					aggregateMeasure.messagesWithMatchingAltitude += measure.messagesWithMatchingAltitude
					aggregateMeasure.messagesWithMatchingLocation += measure.messagesWithMatchingLocation
				}
			}
		}()

		var lastSentMessagesReceived uint64

		// The gRPC client should reconnect by itself after a network or DNS outage. In case
		// it doesn't, exit if heartbeats keep failing, so the supervisor (Docker,
		// restart: unless-stopped) starts a fresh process with a new connection.
		const maxHeartbeatFailures = 20 // 10 minutes at one heartbeat per 30 s
		heartbeatFailures := 0

		heartbeat := func() {
			if !useGrpc {
				return
			}

			messagesToSend := aggregateMeasure.messagesReceived - lastSentMessagesReceived
			ctx, cancel := grpcContext()
			defer cancel()
			_, err := grpcClient.Heartbeat(ctx, &HeartbeatRequest{Timestamp: timestamppb.Now(), MessageCount: messagesToSend})
			if err != nil {
				heartbeatFailures++
				logger.Println("Received error from heartbeat", err)
				if heartbeatFailures >= maxHeartbeatFailures {
					logger.Fatalf("%d heartbeats in a row failed; exiting so the process can be restarted", heartbeatFailures)
				}
			} else {
				heartbeatFailures = 0
				lastSentMessagesReceived += messagesToSend
			}
		}

		for {
			select {
			case <-reportDone:
				return
			case <-reportTicker.C:
				flightsMutex.Lock()
				flightCount := 0
				satisfiedMiniroute := 0
				inSFRA := 0
				for _, flight := range flights {
					flightCount++
					if len(flight.SFRAPass) > 0 {
						inSFRA++
					}
					if satisfiesMiniroute(flight, time.Now()) {
						satisfiedMiniroute++
						logger.Println("Miniroute", flight)
					} else {
						logger.Println("Partial", flight)
					}
				}
				flightsMutex.Unlock()
				logger.Printf("Flights: %v, miniroute: %v, near sfra radial: %v\n", flightCount, satisfiedMiniroute, inSFRA)

				logger.Printf("%+v\n", aggregateMeasure)
				heartbeat()
			}
		}
	}()

	defer cleanupTicker.Stop()
	defer reportTicker.Stop()

	defer func() {
		cleanupDone <- true
		reportDone <- true
	}()

	pressure := &altimeter{}
	go pressure.run()

	flightDetector := &detector{flights: flights, expiry: expiration, pressureCorrection: pressure.correction}
	go processFlights(flightDetector, flightsMutex, captures, measures, grpcClient)

	for {
		var message, err = reader.Read()
		measures <- measure{messagesReceived: 1}

		if err != nil {
			if err == io.EOF {
				break
			} else {
				logger.Println(err)
				measures <- measure{messagesWithErrors: 1}
				continue
			}
		}

		//logger.Println(message)
		evaluateSBS1Message(message, north, south, captures, measures)
		//logger.Printf("%v\n", recorded)
	}
}

var (
	transmissionTypesWithCallsign map[sbs1.TransmissionType]bool
	transmissionTypesWithAltitude map[sbs1.TransmissionType]bool
	transmissionTypesWithTrack    map[sbs1.TransmissionType]bool
	transmissionTypesWithCoords   map[sbs1.TransmissionType]bool
)

func initTransmissionTypes() {
	transmissionTypesWithCallsign = make(map[sbs1.TransmissionType]bool)
	transmissionTypesWithCallsign[sbs1.TransmissionTypeESIdentAndCategory] = true

	transmissionTypesWithAltitude = make(map[sbs1.TransmissionType]bool)
	transmissionTypesWithAltitude[sbs1.TransmissionTypeESSurfacePos] = true
	transmissionTypesWithAltitude[sbs1.TransmissionTypeESAirbornePos] = true
	transmissionTypesWithAltitude[sbs1.TransmissionTypeSurveillanceAlt] = true
	transmissionTypesWithAltitude[sbs1.TransmissionTypeSurveillanceId] = true
	transmissionTypesWithAltitude[sbs1.TransmissionTypeAirToAir] = true

	transmissionTypesWithTrack = make(map[sbs1.TransmissionType]bool)
	transmissionTypesWithTrack[sbs1.TransmissionTypeESSurfacePos] = true
	transmissionTypesWithTrack[sbs1.TransmissionTypeESAirborneVel] = true

	transmissionTypesWithCoords = make(map[sbs1.TransmissionType]bool)
	transmissionTypesWithCoords[sbs1.TransmissionTypeESSurfacePos] = true
	transmissionTypesWithCoords[sbs1.TransmissionTypeESAirbornePos] = true
}

var (
	sbsHost       string
	submitRpcHost string
	submitRpcPort int
	useGrpc       bool
	tlsCert       string
	tlsKey        string
	tlsServerCert string
)

func initParsingFlags() {
	flag.StringVar(&sbsHost, "sbshost", "192.168.7.153", "Host where the SBS1 server is located")
	flag.StringVar(&submitRpcHost, "grpchost", "192.168.7.153", "Host where the gRPC server is located")
	flag.IntVar(&submitRpcPort, "grpcport", 50051, "Port of the gRPC server")
	flag.BoolVar(&useGrpc, "usegrpc", false, "Whether to use the gRPC server")
	flag.StringVar(&tlsCert, "tls-cert", "", "Our certificate for the gRPC server; setting this turns on TLS")
	flag.StringVar(&tlsKey, "tls-key", "", "Key for -tls-cert")
	flag.StringVar(&tlsServerCert, "tls-server-cert", "", "Certificate of the gRPC server")

	flag.Parse()
}

func main() {
	initParsingFlags()

	initLogging()

	north := defineNorth()
	south := defineSouth()
	initTransmissionTypes()

	processSBS1(north, south)
}
