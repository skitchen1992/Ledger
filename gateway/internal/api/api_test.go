package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	ledgerv1 "github.com/skitchen1992/Ledger/gateway/ledger/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type transactionJSON struct {
	ID          int     `json:"id"`
	Amount      float64 `json:"amount"`
	Category    string  `json:"category"`
	Description string  `json:"description"`
	Date        string  `json:"date"`
}

type budgetJSON struct {
	Category string  `json:"category"`
	Limit    float64 `json:"limit"`
}

func TestEmptyCollectionsAreJSONArrays(t *testing.T) {
	handler := newTestHandler(t)
	for _, path := range []string{"/api/transactions", "/api/budgets"} {
		response := request(t, handler, http.MethodGet, path, "", http.StatusOK)
		if got := response.Body.String(); got != "[]\n" {
			t.Errorf("GET %s = %q, want []", path, got)
		}
	}
}

func TestTransactionsTranslateBetweenJSONAndGRPC(t *testing.T) {
	saved := []*ledgerv1.Transaction{
		{Id: 7, Amount: 0.00001, Category: "еда"},
		{Id: 9, Amount: 1000000000000, Category: "книги", Description: "ланч", Date: "произвольная дата"},
	}
	fake := &fakeLedger{respond: func(_ context.Context, method string, request proto.Message) (proto.Message, error) {
		if method == "ListTransactions" {
			return &ledgerv1.ListTransactionsResponse{Transactions: saved}, nil
		}
		created := request.(*ledgerv1.CreateTransactionRequest)
		return &ledgerv1.Transaction{Id: 9, Amount: created.GetAmount(), Category: created.GetCategory(),
			Description: created.GetDescription(), Date: created.GetDate()}, nil
	}}
	handler := newGateway(t, fake)

	response := request(t, handler, http.MethodPost, "/api/transactions",
		`{"amount":1000000000000,"category":"книги","description":"ланч","date":"произвольная дата","id":99}`, http.StatusCreated)
	assertTransactionResponse(t, response, transactionJSON{ID: 9, Amount: 1000000000000, Category: "книги", Description: "ланч", Date: "произвольная дата"})
	call := onlyCall(t, fake, "AddTransaction")
	want := &ledgerv1.CreateTransactionRequest{Amount: 1000000000000, Category: "книги", Description: "ланч", Date: "произвольная дата"}
	if !proto.Equal(call.request, want) {
		t.Errorf("AddTransaction request = %v, want %v without the client ID", call.request, want)
	}

	response = request(t, handler, http.MethodGet, "/api/transactions?check=1", "", http.StatusOK)
	history := []transactionJSON{
		{ID: 7, Amount: 0.00001, Category: "еда"},
		{ID: 9, Amount: 1000000000000, Category: "книги", Description: "ланч", Date: "произвольная дата"},
	}
	if got := decodeResponse[[]transactionJSON](t, response); !reflect.DeepEqual(got, history) {
		t.Errorf("history = %+v, want Ledger order and unchanged values %+v", got, history)
	}
}

func TestBudgetsTranslateBetweenJSONAndGRPC(t *testing.T) {
	fake := &fakeLedger{respond: func(_ context.Context, method string, request proto.Message) (proto.Message, error) {
		if method == "ListBudgets" {
			return &ledgerv1.ListBudgetsResponse{Budgets: []*ledgerv1.Budget{{Category: "еда", Limit: 0.3}, {Category: "транспорт", Limit: 20}}}, nil
		}
		created := request.(*ledgerv1.CreateBudgetRequest)
		return &ledgerv1.Budget{Category: created.GetCategory(), Limit: created.GetLimit()}, nil
	}}
	handler := newGateway(t, fake)
	response := request(t, handler, http.MethodPost, "/api/budgets", `{"category":"еда","limit":0.3}`, http.StatusCreated)
	if got, want := decodeResponse[budgetJSON](t, response), (budgetJSON{Category: "еда", Limit: 0.3}); got != want {
		t.Errorf("created budget = %+v, want %+v", got, want)
	}
	if call := onlyCall(t, fake, "SetBudget"); !proto.Equal(call.request, &ledgerv1.CreateBudgetRequest{Category: "еда", Limit: 0.3}) {
		t.Errorf("SetBudget request = %v", call.request)
	}
	response = request(t, handler, http.MethodGet, "/api/budgets", "", http.StatusOK)
	want := []budgetJSON{{Category: "еда", Limit: 0.3}, {Category: "транспорт", Limit: 20}}
	if got := decodeResponse[[]budgetJSON](t, response); !reflect.DeepEqual(got, want) {
		t.Errorf("budgets = %+v, want %+v", got, want)
	}
}

// Every Ledger call translates gRPC codes the same way: InvalidArgument → 400,
// FailedPrecondition/Aborted → 409, DeadlineExceeded/Canceled → 504, others → 500.
func TestLedgerStatusesMapToHTTP(t *testing.T) {
	output := captureLog(t)
	endpoints := []struct{ method, path, body string }{
		{http.MethodPost, "/api/transactions", `{"amount":1,"category":"еда"}`},
		{http.MethodGet, "/api/transactions", ""},
		{http.MethodPost, "/api/budgets", `{"category":"еда","limit":10}`},
		{http.MethodGet, "/api/budgets", ""},
		{http.MethodGet, "/api/reports/summary?from=2026-11-01&to=2026-11-30", ""},
		{http.MethodPost, "/api/transactions/bulk", `[{"amount":1,"category":"еда"}]`},
		{http.MethodGet, "/api/transactions/export.csv", ""},
	}
	for _, tc := range []struct {
		name    string
		err     error
		status  int
		message string
	}{
		{name: "InvalidArgument", err: status.Error(codes.InvalidArgument, "transaction amount must be a positive finite number"),
			status: http.StatusBadRequest, message: "transaction amount must be a positive finite number"},
		{name: "FailedPrecondition", err: status.Error(codes.FailedPrecondition, "budget exceeded"), status: http.StatusConflict, message: "budget exceeded"},
		{name: "Aborted", err: status.Error(codes.Aborted, "budget exceeded"), status: http.StatusConflict, message: "budget exceeded"},
		{name: "DeadlineExceeded", err: status.Error(codes.DeadlineExceeded, "context deadline exceeded"), status: http.StatusGatewayTimeout, message: timeoutMessage},
		{name: "Canceled", err: status.Error(codes.Canceled, "context canceled"), status: http.StatusGatewayTimeout, message: timeoutMessage},
		{name: "Internal", err: status.Error(codes.Internal, "internal server error"), status: http.StatusInternalServerError, message: "internal server error"},
		{name: "Unavailable", err: status.Error(codes.Unavailable, "dial ledger: password=secret"), status: http.StatusInternalServerError, message: "internal server error"},
		{name: "Unknown", err: errors.New("unexpected failure"), status: http.StatusInternalServerError, message: "internal server error"},
	} {
		fake := &fakeLedger{respond: func(context.Context, string, proto.Message) (proto.Message, error) { return nil, tc.err }}
		handler := newGateway(t, fake)
		for _, endpoint := range endpoints {
			t.Run(tc.name+" "+endpoint.method+" "+endpoint.path, func(t *testing.T) {
				output.Reset()
				response := request(t, handler, endpoint.method, endpoint.path, endpoint.body, tc.status)
				assertJSONError(t, response, tc.message)
				if tc.status == http.StatusGatewayTimeout && response.Header().Get("Connection") != "close" {
					t.Errorf("Connection = %q, want close for timeout response", response.Header().Get("Connection"))
				}
				if tc.status == http.StatusInternalServerError && !strings.Contains(output.String(), tc.err.Error()) {
					t.Errorf("log = %q, want the hidden Ledger error", output.String())
				}
			})
		}
	}
}

func TestInvalidJSONIsRejectedBeforeCallingLedger(t *testing.T) {
	for _, path := range []string{"/api/transactions", "/api/budgets"} {
		for _, tc := range []struct{ name, body string }{
			{name: "empty body", body: ""},
			{name: "invalid JSON", body: `{!`},
			{name: "truncated", body: `{"amount":10,"category":"еда"`},
			{name: "array root", body: `[{"amount":10,"category":"еда"}]`},
			{name: "string number", body: `{"amount":"10","limit":"10","category":"еда"}`},
			{name: "nonfinite number", body: `{"amount":1e999,"limit":1e999,"category":"еда"}`},
			{name: "wrong string type", body: `{"amount":10,"limit":10,"category":5}`},
			{name: "second document", body: `{"amount":10,"category":"еда"} {}`},
			{name: "trailing null", body: `{"amount":10,"category":"еда"} null`},
			{name: "trailing garbage", body: `{"amount":10,"category":"еда"} !`},
		} {
			t.Run(path+" "+tc.name, func(t *testing.T) {
				fake := &fakeLedger{}
				response := request(t, newGateway(t, fake), http.MethodPost, path, tc.body, http.StatusBadRequest)
				if got := decodeResponse[map[string]string](t, response)["error"]; !strings.HasPrefix(got, "invalid JSON: ") {
					t.Errorf("error = %q, want invalid JSON description", got)
				}
				assertNoCalls(t, fake)
			})
		}
	}
}

func TestRoutingErrorsUseJSON(t *testing.T) {
	handler := newTestHandler(t)
	for _, path := range []string{"/", "/api", "/api/unknown", "/api/transactions/", "/api/budgets/extra", "/ready/"} {
		t.Run(path, func(t *testing.T) {
			assertJSONError(t, request(t, handler, http.MethodGet, path, "", http.StatusNotFound), "not found")
		})
	}
	for _, path := range []string{"/api/transactions", "/api/budgets"} {
		for _, method := range []string{http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead, http.MethodOptions} {
			t.Run(method+" "+path, func(t *testing.T) {
				response := request(t, handler, method, path, "", http.StatusMethodNotAllowed)
				assertJSONError(t, response, "method not allowed")
				if allow := response.Header().Get("Allow"); allow != "GET, POST" {
					t.Errorf("Allow = %q, want GET, POST", allow)
				}
			})
		}
	}
}

func TestUnexpectedBodyReadFailureReturns500WithoutCallingLedger(t *testing.T) {
	for _, tc := range []struct{ name, path, body string }{
		{name: "transaction before JSON", path: "/api/transactions"},
		{name: "transaction after JSON", path: "/api/transactions", body: `{"category":"еда","amount":1}`},
		{name: "budget before JSON", path: "/api/budgets"},
		{name: "budget after JSON", path: "/api/budgets", body: `{"category":"еда","limit":100}`},
		{name: "bulk after JSON", path: "/api/transactions/bulk", body: `[{"category":"еда","amount":1}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeLedger{}
			response := httptest.NewRecorder()
			reader := io.MultiReader(strings.NewReader(tc.body), brokenBodyReader{})
			newGateway(t, fake).ServeHTTP(response, authorize(t, httptest.NewRequest(http.MethodPost, tc.path, reader)))
			if response.Code != http.StatusInternalServerError {
				t.Fatalf("status = %d, want 500: %s", response.Code, response.Body.String())
			}
			assertContentType(t, response)
			assertJSONError(t, response, "internal server error")
			assertNoCalls(t, fake)
		})
	}
}

func TestConcurrentRequestsShareTheLedgerConnection(t *testing.T) {
	var nextID atomic.Int64
	fake := &fakeLedger{respond: func(_ context.Context, _ string, request proto.Message) (proto.Message, error) {
		created := request.(*ledgerv1.CreateTransactionRequest)
		return &ledgerv1.Transaction{Id: nextID.Add(1), Amount: created.GetAmount(), Category: created.GetCategory()}, nil
	}}
	handler := newGateway(t, fake)
	var (
		mu      sync.Mutex
		ids     = make(map[int]bool)
		workers sync.WaitGroup
	)
	for i := 0; i < 50; i++ {
		workers.Add(1)
		req := authorize(t, httptest.NewRequest(http.MethodPost, "/api/transactions", strings.NewReader(`{"amount":1,"category":"еда"}`)))
		go func() {
			defer workers.Done()
			response := httptest.NewRecorder()
			handler.ServeHTTP(response, req)
			var tx transactionJSON
			if response.Code != http.StatusCreated || json.Unmarshal(response.Body.Bytes(), &tx) != nil {
				t.Errorf("concurrent POST = %d %s", response.Code, response.Body.String())
				return
			}
			mu.Lock()
			defer mu.Unlock()
			if ids[tx.ID] {
				t.Errorf("two responses carry the same ID %d", tx.ID)
			}
			ids[tx.ID] = true
		}()
	}
	workers.Wait()
	if len(ids) != 50 || len(fake.recorded()) != 50 {
		t.Errorf("responses = %d, Ledger calls = %d; want 50 each", len(ids), len(fake.recorded()))
	}
}

func TestEveryRequestLogsMethodPathAndDuration(t *testing.T) {
	output := captureLog(t)
	handler := newTestHandler(t)
	durationPattern := regexp.MustCompile(`\b[0-9]+(?:\.[0-9]+)?(?:ns|µs|us|ms|s|m|h)\b`)
	for _, tc := range []struct {
		method string
		path   string
		status int
	}{
		{method: http.MethodGet, path: "/api/transactions", status: http.StatusOK},
		{method: http.MethodGet, path: "/api/budgets", status: http.StatusOK},
		{method: http.MethodPost, path: "/api/transactions", status: http.StatusBadRequest},
		{method: http.MethodDelete, path: "/api/budgets", status: http.StatusMethodNotAllowed},
		{method: http.MethodGet, path: "/unknown", status: http.StatusNotFound},
	} {
		output.Reset()
		request(t, handler, tc.method, tc.path, "", tc.status)
		line := output.String()
		if !strings.Contains(line, "method="+tc.method) || !strings.Contains(line, "path="+tc.path) {
			t.Errorf("request log = %q, want method %s and path %s", line, tc.method, tc.path)
		}
		if duration, err := time.ParseDuration(durationPattern.FindString(line)); err != nil || duration < 0 {
			t.Errorf("request log = %q, want nonnegative duration", line)
		}
	}
}

func TestResponseWriteFailureIsLoggedWithoutRetry(t *testing.T) {
	output := captureLog(t)
	response := &brokenResponseWriter{header: make(http.Header)}
	newTestHandler(t).ServeHTTP(response, authorize(t, httptest.NewRequest(http.MethodGet, "/api/transactions", nil)))
	if response.writes != 1 || response.headers != 1 {
		t.Errorf("body writes = %d, header writes = %d; want one each", response.writes, response.headers)
	}
	if got := output.String(); !strings.Contains(got, "connection lost") {
		t.Errorf("log = %q, want the response write failure", got)
	}
}

func request(t *testing.T, handler http.Handler, method, path, body string, status int) *httptest.ResponseRecorder {
	t.Helper()
	response := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	// Public endpoints ignore the token; protected ones need it to reach Ledger.
	handler.ServeHTTP(response, authorize(t, req))
	if response.Code != status {
		t.Fatalf("%s %s status = %d, want %d: %s", method, path, response.Code, status, response.Body.String())
	}
	assertContentType(t, response)
	return response
}

func assertContentType(t *testing.T, response *httptest.ResponseRecorder) {
	t.Helper()
	if got := response.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Errorf("Content-Type = %q, want application/json; charset=utf-8", got)
	}
}

func decodeResponse[T any](t *testing.T, response *httptest.ResponseRecorder) T {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(response.Body.Bytes()))
	decoder.DisallowUnknownFields()
	var value T
	if err := decoder.Decode(&value); err != nil {
		t.Fatalf("decode response %q: %v", response.Body.String(), err)
	}
	var trailing json.RawMessage
	if err := decoder.Decode(&trailing); err != io.EOF {
		t.Fatalf("response contains trailing data: %q, error %v", response.Body.String(), err)
	}
	return value
}

func assertTransactionResponse(t *testing.T, response *httptest.ResponseRecorder, want transactionJSON) {
	t.Helper()
	if got := decodeResponse[transactionJSON](t, response); got != want {
		t.Errorf("created transaction = %+v, want %+v", got, want)
	}
	fields := decodeResponse[map[string]json.RawMessage](t, response)
	if len(fields) != 5 {
		t.Errorf("transaction JSON fields = %v, want five public fields", fields)
	}
	for _, key := range []string{"id", "amount", "category", "description", "date"} {
		if _, ok := fields[key]; !ok {
			t.Errorf("transaction JSON is missing lowercase field %q", key)
		}
	}
}

func assertJSONError(t *testing.T, response *httptest.ResponseRecorder, message string) {
	t.Helper()
	value := decodeResponse[map[string]string](t, response)
	if len(value) != 1 || value["error"] == "" {
		t.Fatalf("error JSON = %v, want one nonempty error field", value)
	}
	if message != "" && value["error"] != message {
		t.Errorf("error = %q, want %q", value["error"], message)
	}
}

// lockedBuffer collects log output that gRPC and HTTP goroutines may write.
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

func captureLog(t *testing.T) *lockedBuffer {
	t.Helper()
	output := &lockedBuffer{}
	previous := log.Writer()
	log.SetOutput(output)
	t.Cleanup(func() { log.SetOutput(previous) })
	return output
}

type brokenResponseWriter struct {
	header  http.Header
	writes  int
	headers int
}

func (w *brokenResponseWriter) Header() http.Header { return w.header }

func (w *brokenResponseWriter) WriteHeader(int) { w.headers++ }

func (w *brokenResponseWriter) Write([]byte) (int, error) {
	w.writes++
	return 0, errors.New("connection lost")
}

type brokenBodyReader struct{}

func (brokenBodyReader) Read([]byte) (int, error) {
	return 0, errors.New("request source unavailable")
}
