// Command ledger runs the Ledger gRPC server used by Gateway on
// 0.0.0.0:$LEDGER_GRPC_PORT (50051 by default). `ledger healthcheck` asks the
// local server for its gRPC health status; Docker Compose uses it as healthcheck.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/skitchen1992/Ledger/ledger/app"
	"github.com/skitchen1992/Ledger/ledger/internal/grpcapi"
	ledgerv1 "github.com/skitchen1992/Ledger/ledger/ledger/v1"
	"github.com/skitchen1992/Ledger/ledger/service"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

const (
	defaultGRPCPort        = "50051"
	defaultShutdownTimeout = 5 * time.Second
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		if err := healthcheck(ctx); err != nil {
			log.Printf("Ledger healthcheck: %v", err)
			os.Exit(1)
		}
		return
	}
	if err := run(ctx); err != nil {
		log.Printf("Ledger: %v", err)
		os.Exit(1)
	}
}

func run(ctx context.Context) error {
	port, err := grpcPortFromEnv()
	if err != nil {
		return err
	}
	shutdownTimeout, err := shutdownTimeoutFromEnv()
	if err != nil {
		return err
	}
	ledgerService, closeFn, err := app.New(ctx)
	if err != nil {
		return err
	}
	defer closeFn()

	addr := net.JoinHostPort("0.0.0.0", port)
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen for Ledger gRPC requests on %q: %w", addr, err)
	}
	server, healthServer := newServer(ledgerService)
	log.Printf("Ledger gRPC server listening on %s", addr)
	return serve(ctx, listener, server, healthServer, shutdownTimeout)
}

// newServer registers LedgerService and the standard gRPC health service.
func newServer(ledgerService service.ReportingService) (*grpc.Server, *health.Server) {
	server := grpc.NewServer(grpc.ChainUnaryInterceptor(grpcapi.LoggingInterceptor))
	ledgerv1.RegisterLedgerServiceServer(server, grpcapi.NewServer(ledgerService))
	healthServer := health.NewServer()
	healthpb.RegisterHealthServer(server, healthServer)
	return server, healthServer
}

// serve reports SERVING while the server accepts calls. On ctx cancellation it
// switches health to NOT_SERVING, stops accepting new calls and waits for
// active calls; after shutdownTimeout the remaining calls are canceled.
func serve(ctx context.Context, listener net.Listener, server *grpc.Server, healthServer *health.Server, shutdownTimeout time.Duration) error {
	healthServer.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	healthServer.SetServingStatus(ledgerv1.LedgerService_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_SERVING)
	finished := make(chan error, 1)
	go func() { finished <- server.Serve(listener) }()
	select {
	case err := <-finished:
		healthServer.Shutdown()
		return fmt.Errorf("serve Ledger gRPC requests: %w", err)
	case <-ctx.Done():
	}

	log.Print("Ledger gRPC server shutting down: health NOT_SERVING, waiting for active calls")
	healthServer.Shutdown()
	stopped := make(chan struct{})
	go func() {
		server.GracefulStop()
		close(stopped)
	}()
	var shutdownErr error
	select {
	case <-stopped:
	case <-time.After(shutdownTimeout):
		server.Stop()
		<-stopped
		shutdownErr = fmt.Errorf("shut down Ledger gRPC server: active calls did not finish within %s and were canceled", shutdownTimeout)
	}
	if err := <-finished; err != nil {
		return errors.Join(shutdownErr, fmt.Errorf("serve Ledger gRPC requests: %w", err))
	}
	if shutdownErr == nil {
		log.Print("Ledger gRPC server stopped")
	}
	return shutdownErr
}

// healthcheck succeeds only when the local server reports LedgerService SERVING.
func healthcheck(ctx context.Context) error {
	port, err := grpcPortFromEnv()
	if err != nil {
		return err
	}
	conn, err := grpc.NewClient(net.JoinHostPort("127.0.0.1", port), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		return fmt.Errorf("create gRPC health client: %w", err)
	}
	defer conn.Close()
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	response, err := healthpb.NewHealthClient(conn).Check(ctx, &healthpb.HealthCheckRequest{
		Service: ledgerv1.LedgerService_ServiceDesc.ServiceName,
	})
	if err != nil {
		return fmt.Errorf("check gRPC health on port %s: %w", port, err)
	}
	if response.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		return fmt.Errorf("LedgerService status is %s", response.GetStatus())
	}
	return nil
}

func grpcPortFromEnv() (string, error) {
	port, found := os.LookupEnv("LEDGER_GRPC_PORT")
	if !found {
		return defaultGRPCPort, nil
	}
	number, err := strconv.Atoi(port)
	if err != nil || number < 1 || number > 65535 {
		return "", fmt.Errorf("LEDGER_GRPC_PORT must be an integer between 1 and 65535")
	}
	return strconv.Itoa(number), nil
}

func shutdownTimeoutFromEnv() (time.Duration, error) {
	value, found := os.LookupEnv("SHUTDOWN_TIMEOUT")
	if !found {
		return defaultShutdownTimeout, nil
	}
	timeout, err := time.ParseDuration(value)
	if err != nil || timeout <= 0 {
		return 0, fmt.Errorf("SHUTDOWN_TIMEOUT must be a positive duration, for example 5s or 500ms")
	}
	return timeout, nil
}
