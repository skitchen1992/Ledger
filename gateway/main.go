package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/skitchen1992/Ledger/gateway/internal/api"
	ledgerv1 "github.com/skitchen1992/Ledger/gateway/ledger/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

const (
	defaultLedgerAddr      = "localhost:50051"
	defaultShutdownTimeout = 5 * time.Second
	ledgerCheckTimeout     = 3 * time.Second
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx); err != nil {
		log.Printf("Gateway: %v", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	timeout, err := durationFromEnv("REQUEST_TIMEOUT", api.DefaultRequestTimeout, "2s or 50ms")
	if err != nil {
		return err
	}
	shutdownTimeout, err := durationFromEnv("SHUTDOWN_TIMEOUT", defaultShutdownTimeout, "5s or 500ms")
	if err != nil {
		return err
	}
	ledgerAddr := os.Getenv("LEDGER_ADDR")
	if ledgerAddr == "" {
		ledgerAddr = defaultLedgerAddr
	}
	// The connection is established lazily and re-established after failures,
	// so Gateway starts even if Ledger is not up yet; /ready reports it.
	conn, err := grpc.NewClient(ledgerAddr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return fmt.Errorf("create Ledger gRPC client for LEDGER_ADDR=%q: %w", ledgerAddr, err)
	}
	defer conn.Close()
	checkLedger(ctx, conn, ledgerAddr)

	addr := os.Getenv("GATEWAY_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen for Gateway HTTP requests: %w", err)
	}
	log.Printf("Gateway HTTP listening on %s", listener.Addr())
	handler, err := api.NewHandlerWithTimeout(conn, timeout)
	if err != nil {
		listener.Close()
		return err
	}
	return serve(ctx, listener, handler, shutdownTimeout)
}

// checkLedger logs whether Ledger answers its gRPC health check at startup.
func checkLedger(ctx context.Context, conn grpc.ClientConnInterface, ledgerAddr string) {
	ctx, cancel := context.WithTimeout(ctx, ledgerCheckTimeout)
	defer cancel()
	response, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{
		Service: ledgerv1.LedgerService_ServiceDesc.ServiceName,
	})
	if err == nil && response.GetStatus() == healthpb.HealthCheckResponse_SERVING {
		log.Printf("Gateway connected to Ledger gRPC at LEDGER_ADDR=%s", ledgerAddr)
		return
	}
	if err == nil {
		err = fmt.Errorf("LedgerService status is %s", response.GetStatus())
	}
	log.Printf("Ledger gRPC at LEDGER_ADDR=%s is not ready yet: %v; GET /ready returns 503 until it is", ledgerAddr, err)
}

func durationFromEnv(name string, fallback time.Duration, example string) (time.Duration, error) {
	value, found := os.LookupEnv(name)
	if !found {
		return fallback, nil
	}
	duration, err := time.ParseDuration(value)
	if err != nil || duration <= 0 {
		return 0, fmt.Errorf("%s must be a positive duration, for example %s", name, example)
	}
	return duration, nil
}

// serve stops accepting connections on ctx cancellation and waits up to
// shutdownTimeout for active requests before closing them.
func serve(ctx context.Context, listener net.Listener, handler http.Handler, shutdownTimeout time.Duration) error {
	defer listener.Close()
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
	}
	finished := make(chan error, 1)
	go func() { finished <- server.Serve(listener) }()
	select {
	case err := <-finished:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("serve Gateway HTTP requests: %w", err)
	case <-ctx.Done():
		log.Print("Gateway shutting down: waiting for active HTTP requests")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			server.Close()
			return fmt.Errorf("shut down Gateway HTTP server: %w", err)
		}
		if err := <-finished; !errors.Is(err, http.ErrServerClosed) {
			return fmt.Errorf("serve Gateway HTTP requests: %w", err)
		}
		log.Print("Gateway HTTP server stopped")
		return nil
	}
}
