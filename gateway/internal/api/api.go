package api

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"time"

	authv1 "github.com/skitchen1992/Ledger/gateway/auth/v1"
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
	// readyCheckTimeout limits the Ledger and Auth health checks of GET /ready.
	readyCheckTimeout = time.Second
)

// Config задаёт зависимости и параметры HTTP API Gateway.
type Config struct {
	// Ledger и Auth — gRPC-соединения с сервисами; закрывает их владелец.
	Ledger grpc.ClientConnInterface
	Auth   grpc.ClientConnInterface
	// JWTSecret — общий с Auth секрет HS256, не короче MinJWTSecretBytes.
	JWTSecret []byte
	// RequestTimeout ограничивает обработку запроса; дедлайн передаётся в gRPC-вызов.
	RequestTimeout time.Duration
}

type handler struct {
	ledger       ledgerv1.LedgerServiceClient
	auth         authv1.AuthServiceClient
	ledgerHealth healthpb.HealthClient
	authHealth   healthpb.HealthClient
}

// NewHandler создаёт HTTP-маршруты над gRPC-соединениями с Ledger и Auth.
// Прикладные маршруты /api/… (кроме /api/auth/…) требуют JWT от Auth.
func NewHandler(config Config) (http.Handler, error) {
	if config.RequestTimeout <= 0 {
		return nil, fmt.Errorf("request timeout must be positive")
	}
	if len(config.JWTSecret) < MinJWTSecretBytes {
		return nil, fmt.Errorf("JWT secret must be at least %d bytes long", MinJWTSecretBytes)
	}
	routes := &handler{
		ledger:       ledgerv1.NewLedgerServiceClient(config.Ledger),
		auth:         authv1.NewAuthServiceClient(config.Auth),
		ledgerHealth: healthpb.NewHealthClient(config.Ledger),
		authHealth:   healthpb.NewHealthClient(config.Auth),
	}
	protected := authMiddleware(routes, newTokenVerifier(config.JWTSecret))
	return loggingMiddleware(timeoutMiddleware(protected, config.RequestTimeout)), nil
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
	case "/api/auth/register":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, r, "POST")
			return
		}
		h.register(w, r)
	case "/api/auth/login":
		if r.Method != http.MethodPost {
			methodNotAllowed(w, r, "POST")
			return
		}
		h.login(w, r)
	case "/api/transactions":
		switch r.Method {
		case http.MethodGet:
			h.listTransactions(w, r)
		case http.MethodPost:
			h.createTransaction(w, r)
		default:
			methodNotAllowed(w, r, "GET, POST")
		}
	case "/api/transactions/export.csv":
		if r.Method != http.MethodGet {
			methodNotAllowed(w, r, "GET")
			return
		}
		h.exportTransactionsCSV(w, r)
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

// ready reports whether both Ledger and Auth answer the gRPC health check
// with SERVING. /ping stays a liveness check that depends on neither. The
// checks run concurrently with their own short timeout, so an unreachable
// service gives 503, not 504.
func (h *handler) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), readyCheckTimeout)
	defer cancel()
	ledgerResult := make(chan error, 1)
	go func() {
		ledgerResult <- checkServing(ctx, h.ledgerHealth, ledgerv1.LedgerService_ServiceDesc.ServiceName)
	}()
	authErr := checkServing(ctx, h.authHealth, authv1.AuthService_ServiceDesc.ServiceName)
	if err := <-ledgerResult; err != nil {
		log.Printf("readiness: Ledger is not ready: %v", err)
		writeError(w, r, http.StatusServiceUnavailable, "ledger is not ready")
		return
	}
	if authErr != nil {
		log.Printf("readiness: Auth is not ready: %v", authErr)
		writeError(w, r, http.StatusServiceUnavailable, "auth is not ready")
		return
	}
	writeJSON(w, r, http.StatusOK, readyResponse{Status: "ready"})
}

// checkServing returns nil only when the health service reports service SERVING.
func checkServing(ctx context.Context, health healthpb.HealthClient, service string) error {
	response, err := health.Check(ctx, &healthpb.HealthCheckRequest{Service: service})
	if err != nil {
		return err
	}
	if response.GetStatus() != healthpb.HealthCheckResponse_SERVING {
		return fmt.Errorf("%s status is %s", service, response.GetStatus())
	}
	return nil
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
		writeGRPCError(w, r, err, ledgerErrorResponse)
		return
	}
	writeJSON(w, r, http.StatusOK, reportResponse(summary))
}

// exportTransactionsCSV returns Ledger's CSV as a downloadable file; errors
// keep the JSON format of every other endpoint.
func (h *handler) exportTransactionsCSV(w http.ResponseWriter, r *http.Request) {
	file, err := h.ledger.ExportTransactionsCSV(r.Context(), &emptypb.Empty{})
	if err != nil {
		writeGRPCError(w, r, err, ledgerErrorResponse)
		return
	}
	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="transactions.csv"`)
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(file.GetContent()); err != nil {
		log.Printf("write %s response: %v", r.URL.Path, err)
	}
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
		writeGRPCError(w, r, err, ledgerErrorResponse)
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
		writeGRPCError(w, r, err, ledgerErrorResponse)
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
		writeGRPCError(w, r, err, ledgerErrorResponse)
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
		writeGRPCError(w, r, err, ledgerErrorResponse)
		return
	}
	writeJSON(w, r, http.StatusCreated, budgetResponse(budget))
}

func (h *handler) listBudgets(w http.ResponseWriter, r *http.Request) {
	list, err := h.ledger.ListBudgets(r.Context(), &emptypb.Empty{})
	if err != nil {
		writeGRPCError(w, r, err, ledgerErrorResponse)
		return
	}
	response := make([]BudgetResponse, 0, len(list.GetBudgets()))
	for _, budget := range list.GetBudgets() {
		response = append(response, budgetResponse(budget))
	}
	writeJSON(w, r, http.StatusOK, response)
}

// writeGRPCError translates the gRPC status of a failed Ledger or Auth call
// with the service's mapping of codes to HTTP statuses and messages.
func writeGRPCError(w http.ResponseWriter, r *http.Request, err error, mapCode func(codes.Code, string) (int, string)) {
	grpcStatus := status.Convert(err)
	switch code, message := mapCode(grpcStatus.Code(), grpcStatus.Message()); code {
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
