package main

import (
	"context"
	"errors"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	ledgerv1 "github.com/skitchen1992/Ledger/ledger/ledger/v1"
	"github.com/skitchen1992/Ledger/ledger/service"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/protobuf/types/known/emptypb"
)

func TestRunRejectsInvalidDatabaseConfiguration(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://%not-a-valid-url")
	err := run(context.Background())
	if err == nil || !strings.Contains(err.Error(), "PostgreSQL") {
		t.Fatalf("run() error = %v, want an explanatory PostgreSQL error", err)
	}
}

func TestRunPreservesStartupCancellation(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://postgres:postgres@localhost:5432/cashapp?sslmode=disable")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := run(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("run() error = %v, want startup cancellation", err)
	}
}

func TestRunRejectsInvalidConfigurationBeforeConnecting(t *testing.T) {
	t.Setenv("DATABASE_URL", "postgres://%not-a-valid-url")
	for _, tc := range []struct{ name, value, want string }{
		{name: "LEDGER_GRPC_PORT", value: "grpc", want: "LEDGER_GRPC_PORT must be an integer between 1 and 65535"},
		{name: "SHUTDOWN_TIMEOUT", value: "0s", want: "SHUTDOWN_TIMEOUT must be a positive duration, for example 5s or 500ms"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(tc.name, tc.value)
			if err := run(context.Background()); err == nil || err.Error() != tc.want {
				t.Errorf("run() error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestGRPCPortConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		unset       bool
		want        string
		wantError   bool
	}{
		{name: "default", unset: true, want: "50051"},
		{name: "custom", value: "6000", want: "6000"},
		{name: "highest", value: "65535", want: "65535"},
		{name: "zero", value: "0", wantError: true},
		{name: "too large", value: "65536", wantError: true},
		{name: "address instead of port", value: ":50051", wantError: true},
		{name: "empty", value: "", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setOrUnsetEnv(t, "LEDGER_GRPC_PORT", tc.value, tc.unset)
			got, err := grpcPortFromEnv()
			if (err != nil) != tc.wantError || got != tc.want {
				t.Errorf("port = %q, err = %v; want %q, error=%t", got, err, tc.want, tc.wantError)
			}
		})
	}
}

func TestShutdownTimeoutConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, value string
		unset       bool
		want        time.Duration
		wantError   bool
	}{
		{name: "default", unset: true, want: 5 * time.Second},
		{name: "custom", value: "250ms", want: 250 * time.Millisecond},
		{name: "zero", value: "0s", wantError: true},
		{name: "negative", value: "-1s", wantError: true},
		{name: "no unit", value: "5", wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setOrUnsetEnv(t, "SHUTDOWN_TIMEOUT", tc.value, tc.unset)
			got, err := shutdownTimeoutFromEnv()
			if (err != nil) != tc.wantError || got != tc.want {
				t.Errorf("timeout = %s, err = %v; want %s, error=%t", got, err, tc.want, tc.wantError)
			}
		})
	}
}

// blockingService holds ListBudgets until release is closed or the call ends.
type blockingService struct {
	service.ReportingService
	started chan struct{}
	release chan struct{}
}

func (s blockingService) ListBudgets(ctx context.Context) ([]service.Budget, error) {
	close(s.started)
	select {
	case <-s.release:
		return []service.Budget{{Category: "еда", Limit: 10}}, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type runningServer struct {
	finished chan error
	client   ledgerv1.LedgerServiceClient
	service  blockingService
}

func startServer(t *testing.T, ctx context.Context, shutdownTimeout time.Duration) (runningServer, *grpcHealth) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LEDGER_GRPC_PORT", strconv.Itoa(listener.Addr().(*net.TCPAddr).Port))
	fake := blockingService{started: make(chan struct{}), release: make(chan struct{})}
	server, healthServer := newServer(fake)
	finished := make(chan error, 1)
	go func() { finished <- serve(ctx, listener, server, healthServer, shutdownTimeout) }()
	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return runningServer{finished: finished, client: ledgerv1.NewLedgerServiceClient(conn), service: fake}, &grpcHealth{server: healthServer}
}

type grpcHealth struct{ server healthpb.HealthServer }

func (h *grpcHealth) status(t *testing.T) healthpb.HealthCheckResponse_ServingStatus {
	t.Helper()
	response, err := h.server.Check(context.Background(), &healthpb.HealthCheckRequest{Service: ledgerv1.LedgerService_ServiceDesc.ServiceName})
	if err != nil {
		t.Fatal(err)
	}
	return response.GetStatus()
}

func TestServeReportsHealthAndDrainsActiveCallsOnShutdown(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	running, health := startServer(t, ctx, 3*time.Second)
	if err := healthcheck(context.Background()); err != nil {
		t.Fatalf("healthcheck on a running server: %v", err)
	}

	callDone := make(chan error, 1)
	go func() {
		response, err := running.client.ListBudgets(context.Background(), &emptypb.Empty{})
		if err == nil && len(response.GetBudgets()) != 1 {
			err = errors.New("active call did not receive its response")
		}
		callDone <- err
	}()
	select {
	case <-running.service.started:
	case <-time.After(3 * time.Second):
		t.Fatal("gRPC call did not reach the service")
	}
	cancel()
	select {
	case err := <-running.finished:
		t.Fatalf("serve returned before the active call completed: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	if got := health.status(t); got != healthpb.HealthCheckResponse_NOT_SERVING {
		t.Errorf("health during shutdown = %s, want NOT_SERVING", got)
	}
	close(running.service.release)
	if err := <-callDone; err != nil {
		t.Fatalf("active call during graceful shutdown: %v", err)
	}
	select {
	case err := <-running.finished:
		if err != nil {
			t.Fatalf("serve() error = %v, want graceful shutdown", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("server did not stop after the active call finished")
	}
	if err := healthcheck(context.Background()); err == nil {
		t.Error("healthcheck succeeded after the server stopped")
	}
}

func TestServeCancelsCallsAfterShutdownTimeout(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	running, _ := startServer(t, ctx, 50*time.Millisecond)
	callDone := make(chan error, 1)
	go func() {
		_, err := running.client.ListBudgets(context.Background(), &emptypb.Empty{})
		callDone <- err
	}()
	<-running.service.started
	cancel()
	select {
	case err := <-running.finished:
		if err == nil || !strings.Contains(err.Error(), "did not finish within 50ms") {
			t.Fatalf("serve() error = %v, want forced stop after the shutdown timeout", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("server ignored the shutdown timeout")
	}
	if err := <-callDone; err == nil {
		t.Error("call interrupted by the forced stop returned success")
	}
}

func TestHealthcheckFailsWithoutServer(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("LEDGER_GRPC_PORT", strconv.Itoa(listener.Addr().(*net.TCPAddr).Port))
	listener.Close()
	if err := healthcheck(context.Background()); err == nil {
		t.Fatal("healthcheck succeeded without a server")
	}
}

func setOrUnsetEnv(t *testing.T, name, value string, unset bool) {
	t.Helper()
	t.Setenv(name, value)
	if unset {
		if err := os.Unsetenv(name); err != nil {
			t.Fatal(err)
		}
	}
}
