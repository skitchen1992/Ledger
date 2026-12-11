package api

import (
	"context"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	authv1 "github.com/skitchen1992/Ledger/gateway/auth/v1"
	ledgerv1 "github.com/skitchen1992/Ledger/gateway/ledger/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/test/bufconn"
)

func TestReadyReflectsLedgerHealth(t *testing.T) {
	output := captureLog(t)
	ledger := startLedger(t, &fakeLedger{})
	handler := newHandler(t, ledger.conn, startAuth(t, &fakeAuth{}).conn, DefaultRequestTimeout)

	response := request(t, handler, http.MethodGet, "/ready", "", http.StatusOK)
	if got := response.Body.String(); got != `{"status":"ready"}`+"\n" {
		t.Errorf("ready body = %q", got)
	}

	ledger.health.SetServingStatus(ledgerv1.LedgerService_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_NOT_SERVING)
	response = request(t, handler, http.MethodGet, "/ready", "", http.StatusServiceUnavailable)
	assertJSONError(t, response, "ledger is not ready")
	if got := output.String(); !strings.Contains(got, "NOT_SERVING") {
		t.Errorf("log = %q, want the Ledger health status", got)
	}

	// Ledger stopped: the health call fails and Gateway stays alive but not ready.
	ledger.server.Stop()
	response = request(t, handler, http.MethodGet, "/ready", "", http.StatusServiceUnavailable)
	assertJSONError(t, response, "ledger is not ready")
	request(t, handler, http.MethodGet, "/ping", "", http.StatusOK)
}

func TestReadyReflectsAuthHealth(t *testing.T) {
	output := captureLog(t)
	auth := startAuth(t, &fakeAuth{})
	handler := newHandler(t, startLedger(t, &fakeLedger{}).conn, auth.conn, DefaultRequestTimeout)
	request(t, handler, http.MethodGet, "/ready", "", http.StatusOK)

	auth.health.SetServingStatus(authv1.AuthService_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_NOT_SERVING)
	response := request(t, handler, http.MethodGet, "/ready", "", http.StatusServiceUnavailable)
	assertJSONError(t, response, "auth is not ready")
	if got := output.String(); !strings.Contains(got, "Auth is not ready") || !strings.Contains(got, "NOT_SERVING") {
		t.Errorf("log = %q, want the Auth health status", got)
	}

	// Auth stopped: logins are impossible, so Gateway is not ready; /ping still answers.
	auth.server.Stop()
	response = request(t, handler, http.MethodGet, "/ready", "", http.StatusServiceUnavailable)
	assertJSONError(t, response, "auth is not ready")
	request(t, handler, http.MethodGet, "/ping", "", http.StatusOK)
}

// blockedHealth answers only when the call ends, like an unreachable Ledger
// while the connection is still being established.
type blockedHealth struct {
	healthpb.UnimplementedHealthServer
}

func (blockedHealth) Check(ctx context.Context, _ *healthpb.HealthCheckRequest) (*healthpb.HealthCheckResponse, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestReadyUsesItsOwnTimeoutAndReturns503(t *testing.T) {
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	healthpb.RegisterHealthServer(server, blockedHealth{})
	go server.Serve(listener)
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:///ledger",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	// Both Ledger and Auth hang: the checks run concurrently under one timeout,
	// so the answer takes one readyCheckTimeout, not two.
	handler := newHandler(t, conn, conn, 3*readyCheckTimeout)
	started := time.Now()
	response := request(t, handler, http.MethodGet, "/ready", "", http.StatusServiceUnavailable)
	assertJSONError(t, response, "ledger is not ready")
	if elapsed := time.Since(started); elapsed < readyCheckTimeout || elapsed > readyCheckTimeout*3/2 {
		t.Errorf("GET /ready took %s, want about %s", elapsed, readyCheckTimeout)
	}
}

func TestReadyRejectsOtherMethods(t *testing.T) {
	handler := newTestHandler(t)
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodHead} {
		t.Run(method, func(t *testing.T) {
			response := request(t, handler, method, "/ready", "", http.StatusMethodNotAllowed)
			if got := response.Header().Get("Allow"); got != http.MethodGet {
				t.Errorf("Allow = %q, want GET", got)
			}
		})
	}
}
