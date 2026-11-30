package api

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"

	ledgerv1 "github.com/skitchen1992/Ledger/gateway/ledger/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

const (
	// maxImportWorkers is only used in the error text for a non-integer `workers`;
	// Ledger validates the range 1…32 and chooses the default pool size.
	maxImportWorkers = 32
	// readyCheckTimeout limits the Ledger health check of GET /ready.
	readyCheckTimeout = time.Second
)

type handler struct {
	ledger ledgerv1.LedgerServiceClient
	health healthpb.HealthClient
}

// NewHandler создаёт HTTP-маршруты над gRPC-соединением с Ledger.
func NewHandler(ledger grpc.ClientConnInterface) http.Handler {
	return loggingMiddleware(timeoutMiddleware(newRoutes(ledger), DefaultRequestTimeout))
}

// NewHandlerWithTimeout задаёт положительный таймаут для всех маршрутов.
// Контекст с этим дедлайном передаётся в каждый gRPC-вызов Ledger.
func NewHandlerWithTimeout(ledger grpc.ClientConnInterface, timeout time.Duration) (http.Handler, error) {
	if timeout <= 0 {
		return nil, fmt.Errorf("request timeout must be positive")
	}
	return loggingMiddleware(timeoutMiddleware(newRoutes(ledger), timeout)), nil
}

func newRoutes(ledger grpc.ClientConnInterface) *handler {
	return &handler{ledger: ledgerv1.NewLedgerServiceClient(ledger), health: healthpb.NewHealthClient(ledger)}
}

func (h *handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/ping":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, r, "GET")
			return
		}
		writeJSON(w, r, http.StatusOK, "pong")
	case "/ready":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, r, "GET")
			return
		}
		h.ready(w, r)
	case "/api/transactions":
		switch r.Method {
		case http.MethodGet:
			h.listTransactions(w, r)
		case http.MethodPost:
			h.createTransaction(w, r)
		default:
			methodNotAllowed(w, r, "GET, POST")
		}
	case "/api/transactions/bulk":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, r, "POST")
			return
		}
		h.importTransactions(w, r)
	case "/api/budgets":
		switch r.Method {
		case http.MethodGet:
			h.listBudgets(w, r)
		case http.MethodPost:
			h.createBudget(w, r)
		default:
			methodNotAllowed(w, r, "GET, POST")
		}
	case "/api/reports/summary":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, r, "GET")
			return
		}
		h.reportSummary(w, r)
	default:
		writeError(w, r, http.StatusNotFound, "not found")
	}
}

// ready reports whether Ledger answers the gRPC health check with SERVING.
// /ping stays a liveness check that does not depend on Ledger. The check has
// its own short timeout so that an unreachable Ledger gives 503, not 504.
func (h *handler) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), readyCheckTimeout)
	defer cancel()
	response, err := h.health.Check(ctx, &healthpb.HealthCheckRequest{
		Service: ledgerv1.LedgerService_ServiceDesc.ServiceName,
	})
	if err == nil && response.GetStatus() == healthpb.HealthCheckResponse_SERVING {
		writeJSON(w, r, http.StatusOK, readyResponse{Status: "ready"})
		return
	}
	if err == nil {
		err = fmt.Errorf("LedgerService status is %s", response.GetStatus())
	}
	log.Printf("readiness: Ledger is not ready: %v", err)
	writeError(w, r, http.StatusServiceUnavailable, "ledger is not ready")
}

func (h *handler) reportSummary(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query()
	from, to := query.Get("from"), query.Get("to")
	for _, parameter := range []struct{ name, value string }{{"from", from}, {"to", to}} {
		date, err := time.Parse(time.DateOnly, parameter.value)
		if err != nil || date.Year() < 1 || date.Format(time.DateOnly) != parameter.value {
			writeError(w, r, http.StatusBadRequest, parameter.name+" must be a valid YYYY-MM-DD date")
			return
		}
	}
	summary, err := h.ledger.GetReportSummary(r.Context(), &ledgerv1.ReportSummaryRequest{From: from, To: to})
	if err != nil {
		writeLedgerError(w, r, err)
		return
	}
	totals := summary.GetTotals()
	if totals == nil {
		totals = map[string]float64{}
	}
	writeJSON(w, r, http.StatusOK, totals)
}

func methodNotAllowed(w http.ResponseWriter, r *http.Request, allow string) {
	w.Header().Set("Allow", allow)
	writeError(w, r, http.StatusMethodNotAllowed, "method not allowed")
}

func (h *handler) createTransaction(w http.ResponseWriter, r *http.Request) {
	var request CreateTransactionRequest
	if err := decodeJSON(r.Body, &request); err != nil {
		writeDecodeError(w, r, err)
		return
	}
	tx, err := h.ledger.AddTransaction(r.Context(), request.toProto())
	if err != nil {
		writeLedgerError(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusCreated, transactionResponse(tx))
}

// importTransactions decodes the whole array before calling Ledger. The status
// is 200 even when elements are rejected; an interrupted import returns 504.
func (h *handler) importTransactions(w http.ResponseWriter, r *http.Request) {
	request := &ledgerv1.ImportTransactionsRequest{}
	if query := r.URL.Query(); query.Has("workers") {
		value, err := strconv.Atoi(query.Get("workers"))
		if err != nil {
			writeError(w, r, http.StatusBadRequest,
				fmt.Sprintf("workers must be an integer between 1 and %d", maxImportWorkers))
			return
		}
		request.Workers = proto.Int64(int64(value))
	}
	var transactions []CreateTransactionRequest
	if err := decodeJSON(r.Body, &transactions); err != nil {
		writeDecodeError(w, r, err)
		return
	}
	if transactions == nil {
		writeError(w, r, http.StatusBadRequest, "invalid JSON: request body must be an array of transactions")
		return
	}
	request.Transactions = make([]*ledgerv1.CreateTransactionRequest, 0, len(transactions))
	for _, transaction := range transactions {
		request.Transactions = append(request.Transactions, transaction.toProto())
	}
	summary, err := h.ledger.ImportTransactions(r.Context(), request)
	if err != nil {
		writeLedgerError(w, r, err)
		return
	}
	response := BulkImportResponse{
		Accepted: summary.GetAccepted(),
		Rejected: summary.GetRejected(),
		Errors:   make([]BulkImportError, 0, len(summary.GetErrors())),
	}
	for _, importError := range summary.GetErrors() {
		_, message := ledgerErrorResponse(codes.Code(importError.GetCode()), importError.GetMessage())
		response.Errors = append(response.Errors, BulkImportError{Index: int(importError.GetIndex()), Error: message})
	}
	writeJSON(w, r, http.StatusOK, response)
}

func (h *handler) listTransactions(w http.ResponseWriter, r *http.Request) {
	list, err := h.ledger.ListTransactions(r.Context(), &emptypb.Empty{})
	if err != nil {
		writeLedgerError(w, r, err)
		return
	}
	response := make([]TransactionResponse, 0, len(list.GetTransactions()))
	for _, tx := range list.GetTransactions() {
		response = append(response, transactionResponse(tx))
	}
	writeJSON(w, r, http.StatusOK, response)
}

func (h *handler) createBudget(w http.ResponseWriter, r *http.Request) {
	var request CreateBudgetRequest
	if err := decodeJSON(r.Body, &request); err != nil {
		writeDecodeError(w, r, err)
		return
	}
	budget, err := h.ledger.SetBudget(r.Context(), request.toProto())
	if err != nil {
		writeLedgerError(w, r, err)
		return
	}
	writeJSON(w, r, http.StatusCreated, budgetResponse(budget))
}

func (h *handler) listBudgets(w http.ResponseWriter, r *http.Request) {
	list, err := h.ledger.ListBudgets(r.Context(), &emptypb.Empty{})
	if err != nil {
		writeLedgerError(w, r, err)
		return
	}
	response := make([]BudgetResponse, 0, len(list.GetBudgets()))
	for _, budget := range list.GetBudgets() {
		response = append(response, budgetResponse(budget))
	}
	writeJSON(w, r, http.StatusOK, response)
}

// writeLedgerError translates the gRPC status of a failed Ledger call.
func writeLedgerError(w http.ResponseWriter, r *http.Request, err error) {
	ledgerStatus := status.Convert(err)
	switch code, message := ledgerErrorResponse(ledgerStatus.Code(), ledgerStatus.Message()); code {
	case http.StatusGatewayTimeout:
		writeTimeoutError(w, r)
	case http.StatusInternalServerError:
		writeInternalError(w, r, err)
	default:
		writeError(w, r, code, message)
	}
}

// ledgerErrorResponse maps a gRPC code to the public HTTP status and message;
// bulk import uses the same messages for rejected elements.
func ledgerErrorResponse(code codes.Code, message string) (int, string) {
	switch code {
	case codes.InvalidArgument:
		return http.StatusBadRequest, message
	case codes.FailedPrecondition, codes.Aborted:
		return http.StatusConflict, "budget exceeded"
	case codes.DeadlineExceeded, codes.Canceled:
		return http.StatusGatewayTimeout, timeoutMessage
	default:
		return http.StatusInternalServerError, "internal server error"
	}
}
