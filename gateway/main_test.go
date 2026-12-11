package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	authv1 "github.com/skitchen1992/Ledger/gateway/auth/v1"
	"github.com/skitchen1992/Ledger/gateway/internal/api"
	ledgerv1 "github.com/skitchen1992/Ledger/gateway/ledger/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

func TestServePingAndShutdown(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	handler := testAPI(t)
	finished := make(chan error, 1)
	go func() { finished <- serve(ctx, listener, handler, time.Second) }()
	client := &http.Client{Timeout: 5 * time.Second}
	response, err := client.Get("http://" + listener.Addr().String() + "/ping")
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusOK || string(body) != "\"pong\"\n" {
		t.Errorf("GET /ping = %d %q, want 200 and JSON pong", response.StatusCode, body)
	}
	cancel()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Gateway did not stop after context cancellation")
	}
	if _, err := listener.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("listener after shutdown: %v, want net.ErrClosed", err)
	}
}

func TestServeDrainsActiveRequestBeforeReturning(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	started, release := make(chan struct{}), make(chan struct{})
	finished := make(chan error, 1)
	go func() {
		finished <- serve(ctx, listener, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(started)
			<-release
			w.Write([]byte("finished"))
		}), 3*time.Second)
	}()
	requestDone := make(chan error, 1)
	go func() {
		response, err := (&http.Client{Timeout: 3 * time.Second}).Get("http://" + listener.Addr().String())
		if err != nil {
			requestDone <- err
			return
		}
		defer response.Body.Close()
		body, err := io.ReadAll(response.Body)
		if err == nil && string(body) != "finished" {
			err = errors.New("active request did not finish its response")
		}
		requestDone <- err
	}()
	<-started
	cancel()
	select {
	case err := <-finished:
		t.Fatalf("serve returned before the active request completed: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	if err := <-requestDone; err != nil {
		t.Fatal(err)
	}
	if err := <-finished; err != nil {
		t.Fatalf("serve() error = %v, want graceful shutdown", err)
	}
}

func TestServeReturnsListenerFailure(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	listener.Close()
	if err := serve(context.Background(), listener, testAPI(t), time.Second); !errors.Is(err, net.ErrClosed) {
		t.Errorf("serve closed listener: %v, want net.ErrClosed", err)
	}
}

func TestDurationConfiguration(t *testing.T) {
	for _, variable := range []struct {
		name     string
		fallback time.Duration
	}{
		{name: "REQUEST_TIMEOUT", fallback: 2 * time.Second},
		{name: "SHUTDOWN_TIMEOUT", fallback: 5 * time.Second},
	} {
		for _, tc := range []struct {
			name, value string
			unset       bool
			want        time.Duration
			wantError   bool
		}{
			{name: "default", unset: true, want: variable.fallback},
			{name: "milliseconds", value: "50ms", want: 50 * time.Millisecond},
			{name: "seconds", value: "3s", want: 3 * time.Second},
			{name: "zero", value: "0s", wantError: true},
			{name: "negative", value: "-1ms", wantError: true},
			{name: "empty", value: "", wantError: true},
			{name: "no unit", value: "50", wantError: true},
			{name: "invalid", value: "invalid", wantError: true},
		} {
			t.Run(variable.name+" "+tc.name, func(t *testing.T) {
				t.Setenv(variable.name, tc.value)
				if tc.unset {
					if err := os.Unsetenv(variable.name); err != nil {
						t.Fatal(err)
					}
				}
				got, err := durationFromEnv(variable.name, variable.fallback, "2s")
				if (err != nil) != tc.wantError || got != tc.want {
					t.Errorf("duration = %s, err = %v; want %s, error=%t", got, err, tc.want, tc.wantError)
				}
			})
		}
	}
}

func TestRunRejectsInvalidConfigurationBeforeConnecting(t *testing.T) {
	for _, tc := range []struct{ name, value, want string }{
		{name: "REQUEST_TIMEOUT", value: "0s", want: "REQUEST_TIMEOUT must be a positive duration, for example 2s or 50ms"},
		{name: "SHUTDOWN_TIMEOUT", value: "soon", want: "SHUTDOWN_TIMEOUT must be a positive duration, for example 5s or 500ms"},
		{name: "JWT_SECRET", value: "", want: jwtSecretError},
		{name: "JWT_SECRET", value: strings.Repeat("s", api.MinJWTSecretBytes-1), want: jwtSecretError},
	} {
		t.Run(tc.name+" "+tc.value, func(t *testing.T) {
			t.Setenv(tc.name, tc.value)
			if err := run(context.Background()); err == nil || err.Error() != tc.want {
				t.Errorf("run() error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestCheckServiceLogsHealthAtStartup(t *testing.T) {
	var output lockedBuffer
	previous := log.Writer()
	log.SetOutput(&output)
	t.Cleanup(func() { log.SetOutput(previous) })

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer()
	healthServer := health.NewServer()
	healthpb.RegisterHealthServer(server, healthServer)
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })

	for _, tc := range []struct{ name, env, addr, service string }{
		{name: "Ledger", env: "LEDGER_ADDR", addr: "ledger:50051", service: ledgerv1.LedgerService_ServiceDesc.ServiceName},
		{name: "Auth", env: "AUTH_ADDR", addr: "auth:50052", service: authv1.AuthService_ServiceDesc.ServiceName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output.Reset()
			healthServer.SetServingStatus(tc.service, healthpb.HealthCheckResponse_SERVING)
			checkService(context.Background(), conn, tc.name, tc.env, tc.addr, tc.service)
			if got, want := output.String(), "Gateway connected to "+tc.name+" gRPC at "+tc.env+"="+tc.addr; !strings.Contains(got, want) {
				t.Errorf("log = %q, want %q", got, want)
			}
			output.Reset()
			healthServer.SetServingStatus(tc.service, healthpb.HealthCheckResponse_NOT_SERVING)
			checkService(context.Background(), conn, tc.name, tc.env, tc.addr, tc.service)
			if got := output.String(); !strings.Contains(got, "is not ready yet") || !strings.Contains(got, "NOT_SERVING") {
				t.Errorf("log = %q, want a not-ready warning", got)
			}
		})
	}
}

const jwtSecretError = "JWT_SECRET must be at least 32 bytes long; generate one with: openssl rand -hex 32"

func TestJWTSecretConfiguration(t *testing.T) {
	secret := strings.Repeat("s", api.MinJWTSecretBytes)
	t.Setenv("JWT_SECRET", secret)
	if got, err := jwtSecretFromEnv(); err != nil || string(got) != secret {
		t.Errorf("JWT secret = %q, err = %v; want the configured value", got, err)
	}
	if err := os.Unsetenv("JWT_SECRET"); err != nil {
		t.Fatal(err)
	}
	if _, err := jwtSecretFromEnv(); err == nil || err.Error() != jwtSecretError {
		t.Errorf("unset JWT_SECRET: err = %v, want %q", err, jwtSecretError)
	}
}

// testAPI returns the API handler without service connections: enough for /ping.
func testAPI(t *testing.T) http.Handler {
	t.Helper()
	handler, err := api.NewHandler(api.Config{
		JWTSecret: []byte(strings.Repeat("s", api.MinJWTSecretBytes)), RequestTimeout: time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	return handler
}

type lockedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

func (b *lockedBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buffer.Reset()
}
