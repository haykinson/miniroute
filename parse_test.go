package main

// serve.go has its own main, so name the files when running this:
//   go test parse.go service.pb.go service_grpc.pb.go logging.go parse_test.go

import (
	"strings"
	"testing"
	"time"

	geo "github.com/kellydunn/golang-geo"
)

type trackPoint struct {
	seconds  float64
	lat, lng float64
	altitude float64
	speed    float64
	track    float64
}

var testStart = time.Date(2026, 12, 25, 15, 0, 0, 0, time.UTC)

// a jet out of Long Beach, climbing through the SFRA altitudes and then crossing the radial's
// area at 11,000 to 13,000 ft
var climbingJet = []trackPoint{
	{0, 33.8250, -118.1597, 825, 153, 315},
	{16, 33.8327, -118.1694, 1350, 178, 313},
	{32, 33.8442, -118.1837, 1775, 214, 314},
	{48, 33.8522, -118.1987, 2750, 213, 289},
	{64, 33.8552, -118.2174, 3850, 213, 281},
	{80, 33.8586, -118.2358, 4925, 212, 283},
	{107, 33.8647, -118.2653, 6925, 194, 285},
	{137, 33.8712, -118.2969, 8450, 211, 284},
	{153, 33.8757, -118.3162, 8750, 239, 290},
	{173, 33.8908, -118.3361, 9625, 251, 321},
	{206, 33.9217, -118.3684, 10750, 288, 318},
	{236, 33.9528, -118.4012, 12425, 296, 319},
	{266, 33.9832, -118.4331, 14075, 303, 319},
	{296, 34.0163, -118.4683, 15625, 316, 319},
}

// alongRadial makes a flight along the SFRA radial, offset to the side by some nm
func alongRadial(from, to, offset, altitude, speed float64) []trackPoint {
	a, b := pointOnRadial(from, offset), pointOnRadial(to, offset)
	track, distance := 147.0, to-from
	if to < from {
		track, distance = 327, from-to
	}
	a.altitude, a.speed, a.track = altitude, speed, track
	b.altitude, b.speed, b.track = altitude, speed, track
	b.seconds = distance / speed * 3600
	return []trackPoint{a, b}
}

func pointOnRadial(along, cross float64) trackPoint {
	// radialPosition is linear, so solve it from two unit steps
	a0, c0 := radialPosition(smoLat, smoLng)
	aLat, cLat := radialPosition(smoLat+1, smoLng)
	aLng, cLng := radialPosition(smoLat, smoLng+1)
	aLat, cLat, aLng, cLng = aLat-a0, cLat-c0, aLng-a0, cLng-c0
	det := aLat*cLng - aLng*cLat
	return trackPoint{
		lat: smoLat + (along*cLng-aLng*cross)/det,
		lng: smoLng + (aLat*cross-along*cLat)/det,
	}
}

func newTestDetector(correction int, known bool) *detector {
	return &detector{
		flights:            make(map[string]*flightInfo),
		expiry:             20 * time.Minute,
		pressureCorrection: func(time.Time) (int, bool) { return correction, known },
	}
}

// fly sends one position per second, interpolated between the points
func fly(d *detector, start time.Time, points []trackPoint) (found []detection) {
	north, south := defineNorth(), defineSouth()
	send := func(c keyedCapture, now time.Time) {
		detections, _ := d.handle(c, now)
		found = append(found, detections...)
	}
	for i := 0; i+1 < len(points); i++ {
		a, b := points[i], points[i+1]
		for t := a.seconds; t < b.seconds; t++ {
			f := (t - a.seconds) / (b.seconds - a.seconds)
			mix := func(x, y float64) float64 { return x + (y-x)*f }
			now := start.Add(time.Duration(t * float64(time.Second)))
			lat, lng := mix(a.lat, b.lat), mix(a.lng, b.lng)
			location := locationUnknown
			if north.Inside(geo.NewPoint(lat, lng)) {
				location = locationNorth
			} else if south.Inside(geo.NewPoint(lat, lng)) {
				location = locationSouth
			}
			send(capturedRegistration{HexId: "A", Callsign: "TEST"}, now)
			send(capturedTrack{HexId: "A", Track: a.track, Speed: int(mix(a.speed, b.speed))}, now)
			send(capturedAltitude{HexId: "A", Altitude: int(mix(a.altitude, b.altitude))}, now)
			send(capturedLocation{HexId: "A", Location: location, Lat: lat, Lng: lng}, now)
		}
	}
	return found
}

func TestClimbingJetIsNotDetected(t *testing.T) {
	for _, known := range []bool{true, false} {
		if found := fly(newTestDetector(200, known), testStart, climbingJet); len(found) != 0 {
			t.Errorf("correction known=%v: got %+v", known, found)
		}
	}
}

func TestSFRA(t *testing.T) {
	bent := func(points []trackPoint, endAltitude float64) []trackPoint {
		// level for three quarters of the way, then climbs or descends
		a, b := points[0], points[1]
		mid := trackPoint{a.seconds + (b.seconds-a.seconds)*0.75, a.lat + (b.lat-a.lat)*0.75,
			a.lng + (b.lng-a.lng)*0.75, a.altitude, a.speed, a.track}
		b.altitude = endAltitude
		return []trackPoint{a, mid, b}
	}

	tests := []struct {
		name       string
		points     []trackPoint
		correction int
		known      bool
		want       int // locationUnknown if it shouldn't be detected
	}{
		{"southeast", alongRadial(1, 7, 0, 3500, 110), 0, true, locationSouth},
		{"northwest", alongRadial(7, 1, 0, 4500, 110), 0, true, locationNorth},
		{"loose VOR tracking", alongRadial(1, 7, 1, 3500, 110), 0, true, locationSouth},
		{"too far off the radial", alongRadial(1, 7, 1.6, 3500, 110), 0, true, locationUnknown},
		{"sloppy altitude", alongRadial(1, 7, 0, 3250, 110), 0, true, locationSouth},
		{"early descent", bent(alongRadial(7, 1, 0, 4500, 110), 3000), 0, true, locationNorth},
		{"high pressure", alongRadial(1, 7, 0, 3150, 110), 350, true, locationSouth},
		{"high pressure, no weather", alongRadial(1, 7, 0, 3150, 110), 0, false, locationSouth},
		{"wrong altitude for southeast", alongRadial(1, 7, 0, 4500, 110), 0, true, locationUnknown},
		{"wrong altitude for northwest", alongRadial(7, 1, 0, 3500, 110), 0, true, locationUnknown},
		{"ATC transition at 4,000 ft", alongRadial(7, 1, 0, 4000, 110), 0, true, locationUnknown},
		{"too fast", alongRadial(1, 7, 0, 3500, 250), 0, true, locationUnknown},
		{"only part of the way", alongRadial(1, 4, 0, 3500, 110), 0, true, locationUnknown},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			d := newTestDetector(test.correction, test.known)
			found := fly(d, testStart, test.points)
			found = append(found, d.finishStalePasses(testStart.Add(time.Hour))...)
			if test.want == locationUnknown {
				if len(found) != 0 {
					t.Errorf("got %+v, want nothing", found)
				}
				return
			}
			if len(found) != 1 || found[0].Direction != test.want ||
				found[0].Corridor != RecordDetectedFlightRequest_CORRIDOR_SFRA {
				t.Errorf("got %+v, want one SFRA flight in direction %v", found, test.want)
			}
		})
	}
}

func TestSFRAReturnTripCounts(t *testing.T) {
	d := newTestDetector(0, true)
	found := fly(d, testStart, alongRadial(1, 7, 0, 3500, 110))
	found = append(found, fly(d, testStart.Add(15*time.Minute), alongRadial(7, 1, 0, 4500, 110))...)
	if len(found) != 2 || found[0].Direction != locationSouth || found[1].Direction != locationNorth {
		t.Errorf("got %+v, want south then north", found)
	}
}

func TestSFRASignalLost(t *testing.T) {
	d := newTestDetector(0, true)
	if found := fly(d, testStart, alongRadial(1, 5, 0, 3500, 110)); len(found) != 0 {
		t.Fatalf("got %+v before the pass ended", found)
	}
	if found := d.finishStalePasses(testStart.Add(10 * time.Minute)); len(found) != 1 {
		t.Errorf("got %+v, want one flight", found)
	}
	if found := d.finishStalePasses(testStart.Add(11 * time.Minute)); len(found) != 0 {
		t.Errorf("counted twice: %+v", found)
	}
}

func TestMiniroute(t *testing.T) {
	level := alongRadial(1, 7, 0, 2500, 110)
	found := fly(newTestDetector(0, true), testStart, level)
	if len(found) != 1 || found[0].Corridor != RecordDetectedFlightRequest_CORRIDOR_MINIROUTE ||
		found[0].Direction != locationSouth {
		t.Errorf("got %+v, want one southbound miniroute flight", found)
	}

	// goes through 2,500 ft well before the corridor, then crosses it much higher
	above := alongRadial(1, 7, 0, 9000, 110)
	above[0].seconds += 60
	above[1].seconds += 60
	first := pointOnRadial(-2, 0)
	first.altitude, first.speed, first.track = 1000, 110, 147
	if found := fly(newTestDetector(0, true), testStart, append([]trackPoint{first}, above...)); len(found) != 0 {
		t.Errorf("got %+v, want nothing", found)
	}
}

func TestAltimeter(t *testing.T) {
	a := &altimeter{}
	if _, ok := a.correction(testStart); ok {
		t.Error("correction known before any report")
	}
	if err := a.update(strings.NewReader(`[{"icaoId":"KLAX","obsTime":1798246380,"altim":1020.1}]`)); err != nil {
		t.Fatal(err)
	}
	observed := time.Unix(1798246380, 0)
	if got, ok := a.correction(observed.Add(time.Hour)); !ok || got < 195 || got > 210 {
		t.Errorf("got %v %v, want about 203 ft", got, ok)
	}
	for _, bad := range []string{`[]`, `[{"obsTime":1798250000}]`, `oops`} {
		if err := a.update(strings.NewReader(bad)); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if _, ok := a.correction(observed.Add(2 * time.Hour)); !ok {
		t.Error("a bad report replaced a good one")
	}
	if _, ok := a.correction(observed.Add(4 * time.Hour)); ok {
		t.Error("old report still used")
	}
}
