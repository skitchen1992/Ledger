package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	ledgerv1 "github.com/skitchen1992/Ledger/gateway/ledger/v1"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestReportSummaryPassesIntervalAndReturnsTotalAndBudgets(t *testing.T) {
	fake := &fakeLedger{respond: func(context.Context, string, proto.Message) (proto.Message, error) {
		return &ledgerv1.ReportSummaryResponse{From: "2026-11-01", To: "2026-11-10", Total: 789.3, Categories: []*ledgerv1.CategoryReport{
			{Category: "еда", Amount: 0.3, Limit: proto.Float64(0.4), BudgetPercent: proto.Float64(75)},
			{Category: "книги", Limit: proto.Float64(100), BudgetPercent: proto.Float64(0)},
			{Category: "транспорт", Amount: 789},
		}}, nil
	}}
	response := request(t, newGateway(t, fake), http.MethodGet, "/api/reports/summary?from=2026-11-01&to=2026-11-10", "", http.StatusOK)
	// Limit and budget_percent are omitted for a category without a budget; 0 stays.
	want := `{"from":"2026-11-01","to":"2026-11-10","total":789.3,"categories":[` +
		`{"category":"еда","amount":0.3,"limit":0.4,"budget_percent":75},` +
		`{"category":"книги","amount":0,"limit":100,"budget_percent":0},` +
		`{"category":"транспорт","amount":789}]}` + "\n"
	if got := response.Body.String(); got != want {
		t.Errorf("summary = %s, want %s", got, want)
	}
	call := onlyCall(t, fake, "GetReportSummary")
	if want := (&ledgerv1.ReportSummaryRequest{From: "2026-11-01", To: "2026-11-10"}); !proto.Equal(call.request, want) {
		t.Errorf("GetReportSummary request = %v, want %v", call.request, want)
	}
}

func TestReportSummaryWithoutCategoriesHasEmptyArray(t *testing.T) {
	fake := &fakeLedger{respond: func(context.Context, string, proto.Message) (proto.Message, error) {
		return &ledgerv1.ReportSummaryResponse{From: "2026-11-01", To: "2026-11-10"}, nil
	}}
	response := request(t, newGateway(t, fake), http.MethodGet, "/api/reports/summary?from=2026-11-01&to=2026-11-10", "", http.StatusOK)
	want := `{"from":"2026-11-01","to":"2026-11-10","total":0,"categories":[]}` + "\n"
	if got := response.Body.String(); got != want {
		t.Fatalf("empty summary = %q, want %q", got, want)
	}
}

func TestExportTransactionsCSVReturnsLedgerFile(t *testing.T) {
	content := "id,date,category,amount,description\n1,2026-11-01,еда,450,\"ланч, кафе\"\n"
	fake := &fakeLedger{respond: func(context.Context, string, proto.Message) (proto.Message, error) {
		return &ledgerv1.CSVFile{Content: []byte(content)}, nil
	}}
	response := httptest.NewRecorder()
	newGateway(t, fake).ServeHTTP(response, authorize(t, httptest.NewRequest(http.MethodGet, "/api/transactions/export.csv", nil)))
	if response.Code != http.StatusOK || response.Body.String() != content {
		t.Fatalf("export = %d %q, want 200 and the Ledger CSV", response.Code, response.Body.String())
	}
	for header, want := range map[string]string{
		"Content-Type":        "text/csv; charset=utf-8",
		"Content-Disposition": `attachment; filename="transactions.csv"`,
	} {
		if got := response.Header().Get(header); got != want {
			t.Errorf("%s = %q, want %q", header, got, want)
		}
	}
	onlyCall(t, fake, "ExportTransactionsCSV")
}

func TestExportTransactionsCSVRejectsOtherMethods(t *testing.T) {
	fake := &fakeLedger{}
	handler := newGateway(t, fake)
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		t.Run(method, func(t *testing.T) {
			response := request(t, handler, method, "/api/transactions/export.csv", "", http.StatusMethodNotAllowed)
			if got := response.Header().Get("Allow"); got != http.MethodGet {
				t.Errorf("Allow = %q, want GET", got)
			}
		})
	}
	assertNoCalls(t, fake)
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
			assertNoCalls(t, fake)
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
