package main

import (
	"context"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	authv1 "github.com/skitchen1992/Ledger/auth/auth/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
)

const testSecret = "cmd-auth-test-secret-of-32-bytes"

// setEnv sets the variables for one test; an empty value unsets the variable.
func setEnv(t *testing.T, values map[string]string) {
	t.Helper()
	for name, value := range values {
		t.Setenv(name, value)
		if value == "" {
			if err := os.Unsetenv(name); err != nil {
				t.Fatal(err)
			}
		}
	}
}

func TestConfigFromEnv(t *testing.T) {
	base := map[string]string{
		"AUTH_GRPC_PORT": "", "SHUTDOWN_TIMEOUT": "", "JWT_TTL": "",
		"DATABASE_URL": "postgres://localhost/cashapp", "JWT_SECRET": testSecret,
	}
	t.Run("defaults", func(t *testing.T) {
		setEnv(t, base)
		cfg, err := configFromEnv()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.port != "50052" || cfg.shutdownTimeout != 5*time.Second || cfg.tokenLifetime != 24*time.Hour ||
			cfg.databaseURL != "postgres://localhost/cashapp" || string(cfg.jwtSecret) != testSecret {
			t.Errorf("config = %+v, want the defaults", cfg)
		}
	})
	t.Run("explicit values", func(t *testing.T) {
		setEnv(t, base)
		setEnv(t, map[string]string{"AUTH_GRPC_PORT": "6000", "SHUTDOWN_TIMEOUT": "1s", "JWT_TTL": "30m"})
		cfg, err := configFromEnv()
		if err != nil {
			t.Fatal(err)
		}
		if cfg.port != "6000" || cfg.shutdownTimeout != time.Second || cfg.tokenLifetime != 30*time.Minute {
			t.Errorf("config = %+v, want the explicit values", cfg)
		}
	})
	for _, tc := range []struct{ name, variable, value, want string }{
		{name: "port not a number", variable: "AUTH_GRPC_PORT", value: "auth", want: "AUTH_GRPC_PORT must be an integer between 1 and 65535"},
		{name: "port out of range", variable: "AUTH_GRPC_PORT", value: "70000", want: "AUTH_GRPC_PORT must be an integer between 1 and 65535"},
		{name: "shutdown timeout", variable: "SHUTDOWN_TIMEOUT", value: "0s", want: "SHUTDOWN_TIMEOUT must be a positive duration, for example 5s or 500ms"},
		{name: "token lifetime", variable: "JWT_TTL", value: "day", want: "JWT_TTL must be a positive duration, for example 24h or 30m"},
		{name: "missing DSN", variable: "DATABASE_URL", value: "", want: "DATABASE_URL must be set"},
		{name: "missing secret", variable: "JWT_SECRET", value: "", want: "JWT_SECRET must be at least 32 bytes long"},
		{name: "short secret", variable: "JWT_SECRET", value: testSecret[:31], want: "JWT_SECRET must be at least 32 bytes long"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setEnv(t, base)
			setEnv(t, map[string]string{tc.variable: tc.value})
			if _, err := configFromEnv(); err == nil || !strings.HasPrefix(err.Error(), tc.want) {
				t.Errorf("configFromEnv error = %v, want %q", err, tc.want)
			}
		})
	}
}

func TestRunRejectsConfigurationBeforeConnecting(t *testing.T) {
	// No PostgreSQL is reachable at this DSN: the configuration error comes first.
	setEnv(t, map[string]string{"DATABASE_URL": "postgres://127.0.0.1:1/none", "JWT_SECRET": "short"})
	if err := run(context.Background()); err == nil || !strings.HasPrefix(err.Error(), "JWT_SECRET must be") {
		t.Errorf("run error = %v, want the JWT_SECRET error", err)
	}
}

func TestServeReportsHealthAndStopsGracefully(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server, healthServer := newServer(nil)
	ctx, cancel := context.WithCancel(context.Background())
	finished := make(chan error, 1)
	go func() { finished <- serve(ctx, listener, server, healthServer, time.Second) }()

	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	health := healthpb.NewHealthClient(conn)
	checkCtx, checkCancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer checkCancel()
	response, err := health.Check(checkCtx, &healthpb.HealthCheckRequest{Service: authv1.AuthService_ServiceDesc.ServiceName}, grpc.WaitForReady(true))
	if err != nil || response.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		t.Fatalf("health = %v, %v; want SERVING", response, err)
	}

	// healthcheck uses AUTH_GRPC_PORT on 127.0.0.1, like the Compose healthcheck.
	_, port, _ := net.SplitHostPort(listener.Addr().String())
	t.Setenv("AUTH_GRPC_PORT", port)
	if err := healthcheck(context.Background()); err != nil {
		t.Errorf("healthcheck: %v", err)
	}

	cancel()
	select {
	case err := <-finished:
		if err != nil {
			t.Errorf("serve after cancellation: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not stop after cancellation")
	}
	if err := healthcheck(context.Background()); err == nil {
		t.Error("healthcheck succeeds after the server stopped")
	}
}
