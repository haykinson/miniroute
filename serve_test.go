package main

// parse.go has its own main, so name the files when running this:
//   go test serve.go service.pb.go service_grpc.pb.go logging.go serve_test.go

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestDecodeRecentFlights(t *testing.T) {
	initLogging()
	now := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	record := func(callsign string, age time.Duration) string {
		bytes, err := proto.Marshal(&RecordDetectedFlightRequest{
			Callsign: callsign, Timestamp: timestamppb.New(now.Add(-age))})
		if err != nil {
			t.Fatal(err)
		}
		return string(bytes)
	}

	got := decodeRecentFlights([]string{
		record("NEW", time.Minute),
		"\xff not a flight",
		record("EDGE", 23*time.Hour),
		record("OLD", 25*time.Hour),
	}, now.Add(-24*time.Hour))

	if len(got) != 2 || got[0].Callsign != "NEW" || got[1].Callsign != "EDGE" {
		t.Errorf("got %v, want NEW and EDGE", got)
	}
}

func TestDescribeWindow(t *testing.T) {
	for window, want := range map[time.Duration]string{
		24 * time.Hour:     "24 hours",
		7 * 24 * time.Hour: "7 days",
		90 * time.Minute:   "1h30m0s",
	} {
		if got := describeWindow(window); got != want {
			t.Errorf("%v: got %q, want %q", window, got, want)
		}
	}
}

func TestOnlyOurClientGetsIn(t *testing.T) {
	initLogging()
	ours, other := t.TempDir(), t.TempDir()
	for _, dir := range []string{ours, other} {
		if out, err := exec.Command("sh", "gencerts.sh", "localhost", dir).CombinedOutput(); err != nil {
			t.Fatalf("%v: %s", err, out)
		}
	}

	config, err := serverTLSConfig(filepath.Join(ours, "server.crt"), filepath.Join(ours, "server.key"), filepath.Join(ours, "client.crt"))
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "localhost:0")
	if err != nil {
		t.Fatal(err)
	}
	service := &flightServiceServer{}
	server := grpc.NewServer(grpc.Creds(credentials.NewTLS(config)))
	RegisterFlightServiceServer(server, service)
	go server.Serve(listener)
	defer server.Stop()

	clientCreds := func(clientDir, name, trustDir string) credentials.TransportCredentials {
		pem, err := os.ReadFile(filepath.Join(trustDir, "server.crt"))
		if err != nil {
			t.Fatal(err)
		}
		config := &tls.Config{RootCAs: x509.NewCertPool(), ServerName: "localhost"}
		config.RootCAs.AppendCertsFromPEM(pem)
		if clientDir != "" {
			cert, err := tls.LoadX509KeyPair(filepath.Join(clientDir, name+".crt"), filepath.Join(clientDir, name+".key"))
			if err != nil {
				t.Fatal(err)
			}
			// send it even if the server says it wants another one
			config.GetClientCertificate = func(*tls.CertificateRequestInfo) (*tls.Certificate, error) { return &cert, nil }
		}
		return credentials.NewTLS(config)
	}

	for _, test := range []struct {
		name  string
		creds credentials.TransportCredentials
		want  bool
	}{
		{"our certificate", clientCreds(ours, "client", ours), true},
		{"no certificate", clientCreds("", "", ours), false},
		{"someone else's certificate", clientCreds(other, "client", ours), false},
		{"the server's own certificate", clientCreds(ours, "server", ours), false},
		{"no TLS", insecure.NewCredentials(), false},
		{"client expects another server", clientCreds(ours, "client", other), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(test.creds))
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			_, err = NewFlightServiceClient(conn).Heartbeat(ctx, &HeartbeatRequest{MessageCount: 1})
			if (err == nil) != test.want {
				t.Errorf("got error %v, want success=%v", err, test.want)
			}
		})
	}
	if service.messageCount != 1 {
		t.Errorf("%v heartbeats got through, want 1", service.messageCount)
	}
}
