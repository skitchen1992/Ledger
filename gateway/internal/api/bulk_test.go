package api

import (
	"context"
	"net/http"
	"reflect"
	"testing"

	ledgerv1 "github.com/skitchen1992/Ledger/gateway/ledger/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type bulkErrorJSON struct {
	Index int    `json:"index"`
	Error string `json:"error"`
}

type bulkJSON struct {
	Accepted int64           `json:"accepted"`
	Rejected int64           `json:"rejected"`
	Errors   []bulkErrorJSON `json:"errors"`
}

func TestBulkImportSendsArrayAndTranslatesSummary(t *testing.T) {
	fake := &fakeLedger{respond: func(context.Context, string, proto.Message) (proto.Message, error) {
		return &ledgerv1.ImportTransactionsResponse{Accepted: 3, Rejected: 4, Errors: []*ledgerv1.ImportError{
			{Index: 1, Code: uint32(codes.InvalidArgument), Message: "transaction amount must be a positive finite number"},
			{Index: 2, Code: uint32(codes.FailedPrecondition), Message: "budget exceeded"},
			{Index: 3, Code: uint32(codes.Internal), Message: "internal server error"},
			{Index: 5, Code: uint32(codes.InvalidArgument), Message: "transaction category must not be empty"},
		}}, nil
	}}
	body := `[
		{"amount":4,"category":"еда","description":"ланч","date":"2026-11-01","id":99},
		{"amount":0,"category":"еда"},
		{"amount":7,"category":"еда"},
		{"amount":1,"category":"еда"},
		{"amount":6,"category":"еда","date":"любая дата"},
		null,
		{"amount":0.00001,"category":"книги"}
	]`
	response := request(t, newGateway(t, fake), http.MethodPost, "/api/transactions/bulk?workers=1", body, http.StatusOK)
	want := bulkJSON{Accepted: 3, Rejected: 4, Errors: []bulkErrorJSON{
		{Index: 1, Error: "transaction amount must be a positive finite number"},
		{Index: 2, Error: "budget exceeded"},
		{Index: 3, Error: "internal server error"},
		{Index: 5, Error: "transaction category must not be empty"},
	}}
	if got := decodeResponse[bulkJSON](t, response); !reflect.DeepEqual(got, want) {
		t.Fatalf("summary = %+v, want %+v", got, want)
	}
	sent := &ledgerv1.ImportTransactionsRequest{Workers: proto.Int64(1), Transactions: []*ledgerv1.CreateTransactionRequest{
		{Amount: 4, Category: "еда", Description: "ланч", Date: "2026-11-01"},
		{Category: "еда"},
		{Amount: 7, Category: "еда"},
		{Amount: 1, Category: "еда"},
		{Amount: 6, Category: "еда", Date: "любая дата"},
		{},
		{Amount: 0.00001, Category: "книги"},
	}}
	if call := onlyCall(t, fake, "ImportTransactions"); !proto.Equal(call.request, sent) {
		t.Errorf("ImportTransactions request = %v, want %v", call.request, sent)
	}
}

func TestBulkImportEmptyArrayReturnsEmptyErrors(t *testing.T) {
	fake := &fakeLedger{}
	response := request(t, newGateway(t, fake), http.MethodPost, "/api/transactions/bulk?workers=32", `[]`, http.StatusOK)
	if got := response.Body.String(); got != `{"accepted":0,"rejected":0,"errors":[]}`+"\n" {
		t.Fatalf("empty import body = %q", got)
	}
	if call := onlyCall(t, fake, "ImportTransactions"); call.request.(*ledgerv1.ImportTransactionsRequest).GetWorkers() != 32 {
		t.Errorf("workers sent = %v, want 32", call.request)
	}
}

// Gateway parses `workers` as an integer; Ledger checks the range and the default.
func TestBulkImportWorkersParameter(t *testing.T) {
	const rangeError = "invalid input: workers must be between 1 and 32"
	for _, tc := range []struct {
		name, query string
		workers     *int64
	}{
		{name: "default", query: ""},
		{name: "explicit", query: "?workers=8", workers: proto.Int64(8)},
		{name: "zero", query: "?workers=0", workers: proto.Int64(0)},
		{name: "negative", query: "?workers=-2", workers: proto.Int64(-2)},
		{name: "too many", query: "?workers=33", workers: proto.Int64(33)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeLedger{respond: func(_ context.Context, _ string, request proto.Message) (proto.Message, error) {
				if workers := request.(*ledgerv1.ImportTransactionsRequest).Workers; workers != nil && (*workers < 1 || *workers > 32) {
					return nil, status.Error(codes.InvalidArgument, rangeError)
				}
				return nil, nil
			}}
			handler := newGateway(t, fake)
			wantStatus := http.StatusOK
			if tc.workers != nil && (*tc.workers < 1 || *tc.workers > 32) {
				wantStatus = http.StatusBadRequest
			}
			response := request(t, handler, http.MethodPost, "/api/transactions/bulk"+tc.query, `[{"amount":1,"category":"еда"}]`, wantStatus)
			if wantStatus == http.StatusBadRequest {
				assertJSONError(t, response, rangeError)
			}
			got := onlyCall(t, fake, "ImportTransactions").request.(*ledgerv1.ImportTransactionsRequest).Workers
			if (got == nil) != (tc.workers == nil) || (got != nil && *got != *tc.workers) {
				t.Errorf("workers sent = %v, want %v", got, tc.workers)
			}
		})
	}
}

func TestBulkImportRejectsInvalidRequestsBeforeCallingLedger(t *testing.T) {
	valid := `[{"amount":1,"category":"еда"}]`
	for _, tc := range []struct {
		name, query, body, wantError string
	}{
		{name: "empty body", body: ""},
		{name: "invalid JSON", body: `[{"amount":1,"category":"еда"}`},
		{name: "object root", body: `{"amount":1,"category":"еда"}`},
		{name: "null root", body: `null`, wantError: "invalid JSON: request body must be an array of transactions"},
		{name: "wrong element type", body: `[{"amount":1,"category":"еда"},{"amount":"2","category":"еда"}]`},
		{name: "scalar element", body: `[{"amount":1,"category":"еда"},5]`},
		{name: "second document", body: valid + ` []`},
		{name: "not a number", query: "workers=four", body: valid, wantError: "workers must be an integer between 1 and 32"},
		{name: "empty workers", query: "workers=", body: valid, wantError: "workers must be an integer between 1 and 32"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeLedger{}
			response := request(t, newGateway(t, fake), http.MethodPost, "/api/transactions/bulk?"+tc.query, tc.body, http.StatusBadRequest)
			assertJSONError(t, response, tc.wantError)
			assertNoLedgerCalls(t, fake)
		})
	}
}

func TestBulkImportRoutingAndMethods(t *testing.T) {
	handler := newTestHandler(t)
	for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead, http.MethodOptions} {
		t.Run(method, func(t *testing.T) {
			response := request(t, handler, method, "/api/transactions/bulk", "", http.StatusMethodNotAllowed)
			assertJSONError(t, response, "method not allowed")
			if got := response.Header().Get("Allow"); got != http.MethodPost {
				t.Errorf("Allow = %q, want POST", got)
			}
		})
	}
	assertJSONError(t, request(t, handler, http.MethodPost, "/api/transactions/bulk/", "[]", http.StatusNotFound), "not found")
}
