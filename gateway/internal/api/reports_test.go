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

func TestReportSummaryPassesIntervalAndReturnsTotals(t *testing.T) {
	fake := &fakeLedger{respond: func(context.Context, string, proto.Message) (proto.Message, error) {
		return &ledgerv1.ReportSummaryResponse{Totals: map[string]float64{"еда": 0.3, "транспорт": 789}}, nil
	}}
	response := request(t, newGateway(t, fake), http.MethodGet, "/api/reports/summary?from=2026-11-01&to=2026-11-10", "", http.StatusOK)
	if got, want := decodeResponse[map[string]float64](t, response), (map[string]float64{"еда": 0.3, "транспорт": 789}); !reflect.DeepEqual(got, want) {
		t.Errorf("summary = %v, want %v", got, want)
	}
	call := onlyCall(t, fake, "GetReportSummary")
	if want := (&ledgerv1.ReportSummaryRequest{From: "2026-11-01", To: "2026-11-10"}); !proto.Equal(call.request, want) {
		t.Errorf("GetReportSummary request = %v, want %v", call.request, want)
	}
}

func TestReportSummaryWithoutExpensesIsEmptyObject(t *testing.T) {
	response := request(t, newTestHandler(t), http.MethodGet, "/api/reports/summary?from=2026-11-01&to=2026-11-10", "", http.StatusOK)
	if got := response.Body.String(); got != "{}\n" {
		t.Fatalf("empty summary = %q, want {}", got)
	}
}

func TestReportSummaryValidatesDatesAndMethods(t *testing.T) {
	for _, tc := range []struct {
		name, query, wantError string
	}{
		{name: "missing both", wantError: "from must be a valid YYYY-MM-DD date"},
		{name: "missing from", query: "to=2026-11-10", wantError: "from must be a valid YYYY-MM-DD date"},
		{name: "missing to", query: "from=2026-11-01", wantError: "to must be a valid YYYY-MM-DD date"},
		{name: "impossible from", query: "from=2026-02-30&to=2026-11-10", wantError: "from must be a valid YYYY-MM-DD date"},
		{name: "invalid to", query: "from=2026-11-01&to=tomorrow", wantError: "to must be a valid YYYY-MM-DD date"},
		{name: "year zero", query: "from=0000-01-01&to=2026-11-10", wantError: "from must be a valid YYYY-MM-DD date"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeLedger{}
			response := request(t, newGateway(t, fake), http.MethodGet, "/api/reports/summary?"+tc.query, "", http.StatusBadRequest)
			assertJSONError(t, response, tc.wantError)
			assertNoLedgerCalls(t, fake)
		})
	}
	t.Run("reverse interval checked by Ledger", func(t *testing.T) {
		fake := &fakeLedger{respond: func(context.Context, string, proto.Message) (proto.Message, error) {
			return nil, status.Error(codes.InvalidArgument, "invalid input: from must not be after to")
		}}
		response := request(t, newGateway(t, fake), http.MethodGet, "/api/reports/summary?from=2026-11-10&to=2026-11-01", "", http.StatusBadRequest)
		assertJSONError(t, response, "invalid input: from must not be after to")
	})
	handler := newTestHandler(t)
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead, http.MethodOptions} {
		t.Run(method, func(t *testing.T) {
			response := request(t, handler, method, "/api/reports/summary", "", http.StatusMethodNotAllowed)
			assertJSONError(t, response, "method not allowed")
			if got := response.Header().Get("Allow"); got != http.MethodGet {
				t.Errorf("Allow = %q, want GET", got)
			}
		})
	}
}
