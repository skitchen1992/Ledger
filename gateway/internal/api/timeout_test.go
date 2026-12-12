package api

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"google.golang.org/protobuf/proto"
)

// waitingLedger answers only when the call context ends, like a blocked query.
type waitingLedger struct {
	fakeLedger
	started chan struct{}
	active  atomic.Int32
}

func newWaitingLedger() *waitingLedger {
	ledger := &waitingLedger{started: make(chan struct{}, 1)}
	ledger.respond = func(ctx context.Context, _ string, _ proto.Message) (proto.Message, error) {
		ledger.active.Add(1)
		defer ledger.active.Add(-1)
		select {
		case ledger.started <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return ledger
}

// waitIdle waits until server handlers notice the propagated cancellation.
func (l *waitingLedger) waitIdle(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for l.active.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("%d Ledger calls still running after the response", l.active.Load())
		}
		time.Sleep(time.Millisecond)
	}
}

func TestAllAPIOperationsPropagateRequestTimeoutToLedger(t *testing.T) {
	const timeout = 50 * time.Millisecond
	for _, tc := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/budgets", ""},
		{http.MethodGet, "/api/transactions", ""},
		{http.MethodPost, "/api/budgets", `{"category":"еда","limit":100}`},
		{http.MethodPost, "/api/transactions", `{"category":"еда","amount":1}`},
		{http.MethodPost, "/api/transactions/bulk?workers=2", `[{"category":"еда","amount":1},{"category":"книги","amount":1}]`},
		{http.MethodGet, "/api/reports/summary?from=2026-11-01&to=2026-11-10", ""},
		{http.MethodGet, "/api/transactions/export.csv", ""},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			ledger := newWaitingLedger()
			handler := newHandler(t, startLedger(t, &ledger.fakeLedger).conn, nil, timeout)
			started := time.Now()
			response := request(t, handler, tc.method, tc.path, tc.body, http.StatusGatewayTimeout)
			assertJSONError(t, response, timeoutMessage)
			if elapsed := time.Since(started); elapsed > time.Second {
				t.Errorf("request took %s, want about %s", elapsed, timeout)
			}
			calls := ledger.recorded()
			if len(calls) != 1 {
				t.Fatalf("Ledger calls = %v, want one", callMethods(calls))
			}
			if call := calls[0]; !call.hasDeadline || call.deadline.Sub(call.received) > timeout {
				t.Errorf("Ledger call deadline = %v (set=%t), want at most %s after the call", call.deadline.Sub(call.received), call.hasDeadline, timeout)
			}
			ledger.waitIdle(t)
		})
	}
}

func TestRequestUsesEarlierParentDeadlineAndCancellation(t *testing.T) {
	for _, mode := range []string{"deadline", "cancel"} {
		t.Run(mode, func(t *testing.T) {
			ledger := newWaitingLedger()
			handler := newHandler(t, startLedger(t, &ledger.fakeLedger).conn, nil, DefaultRequestTimeout)
			var ctx context.Context
			var cancel context.CancelFunc
			if mode == "deadline" {
				ctx, cancel = context.WithTimeout(context.Background(), 20*time.Millisecond)
			} else {
				ctx, cancel = context.WithCancel(context.Background())
			}
			defer cancel()
			response := httptest.NewRecorder()
			req := authorize(t, httptest.NewRequest(http.MethodGet, "/api/transactions", nil).WithContext(ctx))
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				handler.ServeHTTP(response, req)
			}()
			select {
			case <-ledger.started:
			case <-time.After(time.Second):
				t.Fatal("Ledger call did not start")
			}
			if mode == "cancel" {
				cancel()
			}
			select {
			case <-finished:
			case <-time.After(time.Second):
				t.Fatal("request ignored the parent context")
			}
			if response.Code != http.StatusGatewayTimeout {
				t.Errorf("status = %d, want 504: %s", response.Code, response.Body.String())
			}
			assertJSONError(t, response, timeoutMessage)
			ledger.waitIdle(t)
		})
	}
}

func TestMiddlewareDiscardsPartialResponseAndWaitsForHandler(t *testing.T) {
	finished := false
	handler := timeoutMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Partial", "must disappear")
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"partial":true}`))
		<-r.Context().Done()
		finished = true
	}), time.Millisecond)
	response := request(t, handler, http.MethodGet, "/api/test", "", http.StatusGatewayTimeout)
	assertJSONError(t, response, timeoutMessage)
	if !finished {
		t.Error("handler remains active after the timeout response")
	}
	if got := response.Header().Get("X-Partial"); got != "" {
		t.Errorf("partial header survived timeout: %q", got)
	}
}

func TestSlowRequestBodyTimesOutWithoutCallingLedger(t *testing.T) {
	fake := &fakeLedger{}
	handler := newHandler(t, startLedger(t, fake).conn, nil, 20*time.Millisecond)
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	connection, err := net.DialTimeout("tcp", strings.TrimPrefix(server.URL, "http://"), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close()
	if err := connection.SetDeadline(time.Now().Add(2 * time.Second)); err != nil {
		t.Fatal(err)
	}
	token := signToken(t, jwt.SigningMethodHS256, testJWTSecret, testClaims())
	_, err = io.WriteString(connection, "POST /api/transactions HTTP/1.1\r\nHost: localhost\r\nAuthorization: Bearer "+token+
		"\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"category\":\"еда\",")
	if err != nil {
		t.Fatal(err)
	}
	response, err := http.ReadResponse(bufio.NewReader(connection), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	if response.StatusCode != http.StatusGatewayTimeout || string(body) != `{"error":"request timed out or canceled"}`+"\n" {
		t.Errorf("slow body response = %d %s, want 504 timeout JSON", response.StatusCode, body)
	}
	assertNoCalls(t, fake)
}

func TestTimeoutConstructorRejectsNonPositiveDurations(t *testing.T) {
	for _, timeout := range []time.Duration{0, -time.Second} {
		if handler, err := NewHandler(Config{JWTSecret: testJWTSecret, RequestTimeout: timeout}); err == nil || handler != nil {
			t.Errorf("timeout %s created handler=%v, err=%v", timeout, handler, err)
		}
	}
}

func TestSuccessfulRequestDeadlineDoesNotAffectReusedConnection(t *testing.T) {
	const timeout = 100 * time.Millisecond
	server := httptest.NewServer(newHandler(t, nil, nil, timeout))
	t.Cleanup(server.Close)
	transport := &http.Transport{MaxConnsPerHost: 1}
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second}
	for attempt := 0; attempt < 2; attempt++ {
		reused := false
		request, err := http.NewRequest(http.MethodGet, server.URL+"/ping", nil)
		if err != nil {
			t.Fatal(err)
		}
		request = request.WithContext(httptrace.WithClientTrace(request.Context(), &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) { reused = info.Reused },
		}))
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		body, readErr := io.ReadAll(response.Body)
		response.Body.Close()
		if readErr != nil || response.StatusCode != http.StatusOK || string(body) != "\"pong\"\n" {
			t.Fatalf("request %d: status=%d body=%q err=%v", attempt, response.StatusCode, body, readErr)
		}
		if attempt == 1 && !reused {
			t.Fatal("second request did not exercise the existing connection")
		}
		if attempt == 0 {
			<-time.After(timeout + 50*time.Millisecond)
		}
	}
}
