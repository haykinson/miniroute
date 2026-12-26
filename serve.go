package main

import (
	context "context"
	"crypto/tls"
	"crypto/x509"
	"flag"
	"fmt"
	"github.com/go-redis/redis/v7"
	"github.com/golang/protobuf/ptypes"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"html/template"
	"log"
	"net"
	"net/http"
	"os"
	"time"
)

const (
	keyMiniroute = "miniroute"
	keySFRA = "sfra"
	keyUnknown = "k"
)

type flightServiceServer struct {
	UnimplementedFlightServiceServer

	redisClient   *redis.Client
	lastHeartbeat time.Time
	messageCount  uint64
}

func contains(haystack []string, needle string) bool {
	for _, item := range haystack {
		if item == needle {
			return true
		}
	}

	return false
}

func (f *flightServiceServer) Heartbeat(ctx context.Context, in *HeartbeatRequest) (*HeartbeatResponse, error) {
	ts, err := ptypes.Timestamp(in.Timestamp)
	if err == nil {
		f.lastHeartbeat = ts
	}
	f.messageCount += in.MessageCount
	return &HeartbeatResponse{}, nil
}

func (f *flightServiceServer) RecordDetectedFlight(ctx context.Context, in *RecordDetectedFlightRequest) (*RecordDetectedFlightResponse, error) {
	bytes, _ := proto.Marshal(in)

	var key string
	window := sfraWindow
	if in.Corridor == RecordDetectedFlightRequest_CORRIDOR_MINIROUTE {
		key = keyMiniroute
		window = minirouteWindow
	} else if in.Corridor == RecordDetectedFlightRequest_CORRIDOR_SFRA {
		key = keySFRA
	} else {
		key = keyUnknown
	}

	// Older flights are left out when the list is shown. The newest flight sets when the
	// whole list can go.
	pipe := f.redisClient.TxPipeline()
	pipe.LPush(key, bytes)
	pipe.LTrim(key, 0, int64(numToList)-1)
	pipe.Expire(key, window)
	if _, err := pipe.Exec(); err != nil {
		logger.Printf("Error while storing flight: %v\n", err)
	}

	logger.Println(in)

	return &RecordDetectedFlightResponse{}, nil
}

// serverTLSConfig only lets in clients that have the key for the certificate in clientCertFile.
func serverTLSConfig(certFile, keyFile, clientCertFile string) (*tls.Config, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, err
	}
	pem, err := os.ReadFile(clientCertFile)
	if err != nil {
		return nil, err
	}
	clients := x509.NewCertPool()
	if !clients.AppendCertsFromPEM(pem) {
		return nil, fmt.Errorf("no certificate in %v", clientCertFile)
	}
	return &tls.Config{
		Certificates: []tls.Certificate{cert},
		ClientAuth:   tls.RequireAndVerifyClientCert,
		ClientCAs:    clients,
		MinVersion:   tls.VersionTLS13,
	}, nil
}

// checkPassword is the check for clients that don't use TLS yet. The password is public, so it
// doesn't protect anything.
func checkPassword(ctx context.Context, req interface{}, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (interface{}, error) {
	headers, ok := metadata.FromIncomingContext(ctx)
	if !ok || !contains(headers["auth"], "password") {
		return nil, status.Error(codes.PermissionDenied, "Permission denied")
	}
	return handler(ctx, req)
}

func initGrpc(flightService *flightServiceServer) {
	lis, err := net.Listen("tcp4", fmt.Sprintf("0.0.0.0:%v", grpcListen))
	if err != nil {
		log.Fatalf("failed to listen: %v", err)
	}

	var options []grpc.ServerOption
	if tlsCert != "" || tlsKey != "" || tlsClientCert != "" {
		config, err := serverTLSConfig(tlsCert, tlsKey, tlsClientCert)
		if err != nil {
			log.Fatalf("failed to set up TLS: %v", err)
		}
		options = append(options, grpc.Creds(credentials.NewTLS(config)))
	} else {
		logger.Println("WARNING: gRPC is running without TLS, so anyone can post to it")
		options = append(options, grpc.UnaryInterceptor(checkPassword))
	}

	grpcServer := grpc.NewServer(options...)
	RegisterFlightServiceServer(grpcServer, flightService)
	reflection.Register(grpcServer)
	grpcServer.Serve(lis)
}

type DataForTemplate struct {
	Title         string
	MessageCount  uint64
	LastHeartbeat time.Time
	FlightsMiniroute       []*RecordDetectedFlightRequest
	FlightsSFRA       []*RecordDetectedFlightRequest
	WindowMiniroute string
	WindowSFRA      string
}

// describeWindow formats a duration for the page, like "7 days" or "24 hours"
func describeWindow(window time.Duration) string {
	const day = 24 * time.Hour
	if window > day && window%day == 0 {
		return fmt.Sprintf("%d days", window/day)
	}
	if window >= 2*time.Hour && window%time.Hour == 0 {
		return fmt.Sprintf("%d hours", window/time.Hour)
	}
	return window.String()
}

func (f *flightServiceServer) handleWebRequest(w http.ResponseWriter, r *http.Request) {
	now := time.Now()

	flightsMiniroute, err := f.recentFlights(keyMiniroute, minirouteWindow, now)
	if err != nil {
		http.Error(w, "Error", http.StatusInternalServerError)
		logger.Printf("Error while reading miniroute: %v\n", err)
		return
	}

	flightsSFRA, err := f.recentFlights(keySFRA, sfraWindow, now)
	if err != nil {
		http.Error(w, "Error", http.StatusInternalServerError)
		logger.Printf("Error while reading sfra: %v\n", err)
		return
	}

	logger.Printf("flights: miniroute: %v, sfra: %v\n", len(flightsMiniroute), len(flightsSFRA))

	t, _ := template.
		New("template.html").
		Funcs(template.FuncMap{"timestampConverter": ptypes.TimestampString}).
		ParseFiles("template.html")

	err = t.Execute(w, DataForTemplate{
		Title:            "foo",
		FlightsMiniroute: flightsMiniroute,
		FlightsSFRA:      flightsSFRA,
		WindowMiniroute:  describeWindow(minirouteWindow),
		WindowSFRA:       describeWindow(sfraWindow),
		LastHeartbeat:    f.lastHeartbeat,
		MessageCount:     f.messageCount,
	})
	if err != nil {
		logger.Println(err)
	}
}

func (f *flightServiceServer) recentFlights(key string, window time.Duration, now time.Time) ([]*RecordDetectedFlightRequest, error) {
	records, err := f.redisClient.LRange(key, 0, int64(numToList)-1).Result()
	if err != nil {
		return nil, err
	}
	return decodeRecentFlights(records, now.Add(-window)), nil
}

// decodeRecentFlights returns the stored flights that were seen after the cutoff
func decodeRecentFlights(records []string, cutoff time.Time) []*RecordDetectedFlightRequest {
	flights := make([]*RecordDetectedFlightRequest, 0, len(records))
	for _, record := range records {
		flight := &RecordDetectedFlightRequest{}
		if err := proto.Unmarshal([]byte(record), flight); err != nil {
			logger.Printf("Skipping a stored flight that can't be read: %v\n", err)
			continue
		}
		if flight.Timestamp.IsValid() && flight.Timestamp.AsTime().After(cutoff) {
			flights = append(flights, flight)
		}
	}
	return flights
}

func newService() flightServiceServer {
	client := redis.NewClient(&redis.Options{
		Addr:     "localhost:6379",
		Password: "", // no password set
		DB:       0,  // use default DB
	})

	return flightServiceServer{
		redisClient: client,
	}
}

var (
	grpcListen      int
	webListen       int
	numToList       int
	sfraWindow      time.Duration
	minirouteWindow time.Duration
	tlsCert         string
	tlsKey          string
	tlsClientCert   string
)

func initServingFlags() {
	flag.IntVar(&webListen, "web", 8080, "Listen http on a given port")
	flag.IntVar(&grpcListen, "grpc", 50051, "Listen grpc on a given port")
	flag.IntVar(&numToList, "num", 500, "Most flights to keep and list for each corridor")
	flag.DurationVar(&sfraWindow, "sfra-window", 24*time.Hour, "How far back to list SFRA flights")
	flag.DurationVar(&minirouteWindow, "miniroute-window", 7*24*time.Hour, "How far back to list miniroute flights")
	flag.StringVar(&tlsCert, "tls-cert", "", "This server's certificate for gRPC; setting this turns on TLS")
	flag.StringVar(&tlsKey, "tls-key", "", "Key for -tls-cert")
	flag.StringVar(&tlsClientCert, "tls-client-cert", "", "Certificate of the only client allowed to use gRPC")
	flag.Parse()

	if numToList < 1 {
		log.Fatal("-num must be at least 1")
	}
}

func main() {
	initServingFlags()

	initLogging()

	flightService := newService()

	go initGrpc(&flightService)

	http.HandleFunc("/", flightService.handleWebRequest)
	log.Fatal(http.ListenAndServe(fmt.Sprintf(":%v", webListen), nil))
}
