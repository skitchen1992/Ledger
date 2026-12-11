// Command auth runs the Auth gRPC server on 0.0.0.0:$AUTH_GRPC_PORT (50052 by
// default): user registration and login with JWT access tokens. `auth
// healthcheck` asks the local server for its gRPC health status; Docker
// Compose uses it as healthcheck.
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

	authv1 "github.com/skitchen1992/Ledger/auth/auth/v1"
	"github.com/skitchen1992/Ledger/auth/internal/db"
	"github.com/skitchen1992/Ledger/auth/internal/grpcapi"
	"github.com/skitchen1992/Ledger/auth/internal/repository/pg"
	"github.com/skitchen1992/Ledger/auth/internal/token"
	"github.com/skitchen1992/Ledger/auth/service"
	"golang.org/x/crypto/bcrypt"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

const (
	defaultGRPCPort        = "50052"
	defaultShutdownTimeout = 5 * time.Second
	defaultTokenLifetime   = 24 * time.Hour
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		if err := healthcheck(ctx); err != nil {
			log.Printf("Auth healthcheck: %v", err)
			os.Exit(1)
		}
		return
	}
	if err := run(ctx); err != nil {
		log.Printf("Auth: %v", err)
		os.Exit(1)
	}
}

// config is read from the environment before any connection is opened.
type config struct {
	port            string
	shutdownTimeout time.Duration
	databaseURL     string
	jwtSecret       []byte
	tokenLifetime   time.Duration
}

func configFromEnv() (config, error) {
	port, err := grpcPortFromEnv()
	if err != nil {
		return config{}, err
	}
	shutdownTimeout, err := durationFromEnv("SHUTDOWN_TIMEOUT", defaultShutdownTimeout, "5s or 500ms")
	if err != nil {
		return config{}, err
	}
	tokenLifetime, err := durationFromEnv("JWT_TTL", defaultTokenLifetime, "24h or 30m")
	if err != nil {
		return config{}, err
	}
	databaseURL := os.Getenv("DATABASE_URL")
	if databaseURL == "" {
		return config{}, errors.New("DATABASE_URL must be set, for example postgres://postgres:postgres@localhost:5432/cashapp?sslmode=disable")
	}
	secret := os.Getenv("JWT_SECRET")
	if len(secret) < token.MinSecretBytes {
		return config{}, fmt.Errorf("JWT_SECRET must be at least %d bytes long; generate one with: openssl rand -hex 32", token.MinSecretBytes)
	}
	return config{
		port: port, shutdownTimeout: shutdownTimeout, databaseURL: databaseURL,
		jwtSecret: []byte(secret), tokenLifetime: tokenLifetime,
	}, nil
}

func run(ctx context.Context) error {
	cfg, err := configFromEnv()
	if err != nil {
		return err
	}
	issuer, err := token.NewIssuer(cfg.jwtSecret, cfg.tokenLifetime)
	if err != nil {
		return err
	}
	pool, err := db.Open(ctx, cfg.databaseURL)
	if err != nil {
		return err
	}
	defer pool.Close()
	log.Print("Auth connected to PostgreSQL")
	authService, err := service.New(pg.NewUsers(pool), issuer, bcrypt.DefaultCost)
	if err != nil {
		return err
	}

	addr := net.JoinHostPort("0.0.0.0", cfg.port)
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen for Auth gRPC requests on %q: %w", addr, err)
	}
	server, healthServer := newServer(authService)
	log.Printf("Auth gRPC server listening on %s, token lifetime %s", addr, cfg.tokenLifetime)
	return serve(ctx, listener, server, healthServer, cfg.shutdownTimeout)
}

// newServer registers AuthService and the standard gRPC health service.
func newServer(authService *service.Service) (*grpc.Server, *health.Server) {
	server := grpc.NewServer(grpc.ChainUnaryInterceptor(grpcapi.LoggingInterceptor))
	authv1.RegisterAuthServiceServer(server, grpcapi.NewServer(authService))
	healthServer := health.NewServer()
	healthpb.RegisterHealthServer(server, healthServer)
	return server, healthServer
}

// serve reports SERVING while the server accepts calls. On ctx cancellation it
// switches health to NOT_SERVING, stops accepting new calls and waits for
// active calls; after shutdownTimeout the remaining calls are canceled.
func serve(ctx context.Context, listener net.Listener, server *grpc.Server, healthServer *health.Server, shutdownTimeout time.Duration) error {
	healthServer.SetServingStatus("", healthpb.HealthCheckResponse_SERVING)
	healthServer.SetServingStatus(authv1.AuthService_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_SERVING)
	finished := make(chan error, 1)
	go func() { finished <- server.Serve(listener) }()
	select {
	case err := <-finished:
		healthServer.Shutdown()
		return fmt.Errorf("serve Auth gRPC requests: %w", err)
	case <-ctx.Done():
	}

	log.Print("Auth gRPC server shutting down: health NOT_SERVING, waiting for active calls")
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
		shutdownErr = fmt.Errorf("shut down Auth gRPC server: active calls did not finish within %s and were canceled", shutdownTimeout)
	}
	if err := <-finished; err != nil {
		return errors.Join(shutdownErr, fmt.Errorf("serve Auth gRPC requests: %w", err))
	}
	if shutdownErr == nil {
		log.Print("Auth gRPC server stopped")
	}
	return shutdownErr
}

// healthcheck succeeds only when the local server reports AuthService SERVING.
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
		Service: authv1.AuthService_ServiceDesc.ServiceName,
	})
	if err != nil {
		return fmt.Errorf("check gRPC health on port %s: %w", port, err)
	}
	if response.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		return fmt.Errorf("AuthService status is %s", response.GetStatus())
	}
	return nil
}

func grpcPortFromEnv() (string, error) {
	port, found := os.LookupEnv("AUTH_GRPC_PORT")
	if !found {
		return defaultGRPCPort, nil
	}
	number, err := strconv.Atoi(port)
	if err != nil || number < 1 || number > 65535 {
		return "", fmt.Errorf("AUTH_GRPC_PORT must be an integer between 1 and 65535")
	}
	return strconv.Itoa(number), nil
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
