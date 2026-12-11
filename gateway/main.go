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

	authv1 "github.com/skitchen1992/Ledger/gateway/auth/v1"
	"github.com/skitchen1992/Ledger/gateway/internal/api"
	ledgerv1 "github.com/skitchen1992/Ledger/gateway/ledger/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

const (
	defaultLedgerAddr      = "localhost:50051"
	defaultAuthAddr        = "localhost:50052"
	defaultShutdownTimeout = 5 * time.Second
	serviceCheckTimeout    = 3 * time.Second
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
	jwtSecret, err := jwtSecretFromEnv()
	if err != nil {
		return err
	}
	ledger, err := newServiceClient(ctx, "Ledger", "LEDGER_ADDR", defaultLedgerAddr, ledgerv1.LedgerService_ServiceDesc.ServiceName)
	if err != nil {
		return err
	}
	defer ledger.Close()
	auth, err := newServiceClient(ctx, "Auth", "AUTH_ADDR", defaultAuthAddr, authv1.AuthService_ServiceDesc.ServiceName)
	if err != nil {
		return err
	}
	defer auth.Close()

	addr := os.Getenv("GATEWAY_ADDR")
	if addr == "" {
		addr = ":8080"
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen for Gateway HTTP requests: %w", err)
	}
	log.Printf("Gateway HTTP listening on %s", listener.Addr())
	handler, err := api.NewHandler(api.Config{
		Ledger: ledger, Auth: auth, JWTSecret: jwtSecret, RequestTimeout: timeout,
	})
	if err != nil {
		listener.Close()
		return err
	}
	return serve(ctx, listener, handler, shutdownTimeout)
}

// newServiceClient creates the gRPC client of a service whose address is in
// env (fallback if unset) and logs whether the service is healthy. The
// connection is established lazily and re-established after failures, so
// Gateway starts even if the service is not up yet; /ready reports it.
func newServiceClient(ctx context.Context, name, env, fallback, service string) (*grpc.ClientConn, error) {
	addr := os.Getenv(env)
	if addr == "" {
		addr = fallback
	}
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return nil, fmt.Errorf("create %s gRPC client for %s=%q: %w", name, env, addr, err)
	}
	checkService(ctx, conn, name, env, addr, service)
	return conn, nil
}

// checkService logs whether a service answers its gRPC health check at startup.
func checkService(ctx context.Context, conn grpc.ClientConnInterface, name, env, addr, service string) {
	ctx, cancel := context.WithTimeout(ctx, serviceCheckTimeout)
	defer cancel()
	response, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{Service: service})
	if err == nil && response.GetStatus() == healthpb.HealthCheckResponse_SERVING {
		log.Printf("Gateway connected to %s gRPC at %s=%s", name, env, addr)
		return
	}
	if err == nil {
		err = fmt.Errorf("%s status is %s", service, response.GetStatus())
	}
	log.Printf("%s gRPC at %s=%s is not ready yet: %v; GET /ready returns 503 until it is", name, env, addr, err)
}

// jwtSecretFromEnv reads the HS256 secret shared with Auth; it is required.
func jwtSecretFromEnv() ([]byte, error) {
	secret := os.Getenv("JWT_SECRET")
	if len(secret) < api.MinJWTSecretBytes {
		return nil, fmt.Errorf("JWT_SECRET must be at least %d bytes long; generate one with: openssl rand -hex 32", api.MinJWTSecretBytes)
	}
	return []byte(secret), nil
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
