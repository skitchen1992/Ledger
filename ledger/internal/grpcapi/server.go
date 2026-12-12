// Package grpcapi exposes the Gateway-compatible Ledger service over gRPC.
// Handlers convert protobuf messages to domain models, call the service layer
// and translate service errors into gRPC status codes.
package grpcapi

import (
	"bytes"
	"context"
	"errors"
	"log"
	"strings"
	"time"

	ledgerv1 "github.com/skitchen1992/Ledger/ledger/ledger/v1"
	"github.com/skitchen1992/Ledger/ledger/service"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// Server implements ledgerv1.LedgerServiceServer over the service layer.
type Server struct {
	ledgerv1.UnimplementedLedgerServiceServer
	service service.ReportingService
}

// NewServer wraps a ready service; the caller owns its resources.
func NewServer(s service.ReportingService) *Server {
	return &Server{service: s}
}

func (s *Server) AddTransaction(ctx context.Context, request *ledgerv1.CreateTransactionRequest) (*ledgerv1.Transaction, error) {
	tx, err := s.service.CreateTransaction(ctx, transactionFromRequest(request))
	if err != nil {
		return nil, statusError(ctx, "AddTransaction", err)
	}
	return transactionMessage(tx), nil
}

func (s *Server) ListTransactions(ctx context.Context, _ *emptypb.Empty) (*ledgerv1.ListTransactionsResponse, error) {
	transactions, err := s.service.ListTransactions(ctx)
	if err != nil {
		return nil, statusError(ctx, "ListTransactions", err)
	}
	response := &ledgerv1.ListTransactionsResponse{Transactions: make([]*ledgerv1.Transaction, 0, len(transactions))}
	for _, tx := range transactions {
		response.Transactions = append(response.Transactions, transactionMessage(tx))
	}
	return response, nil
}

func (s *Server) SetBudget(ctx context.Context, request *ledgerv1.CreateBudgetRequest) (*ledgerv1.Budget, error) {
	budget := service.Budget{Category: request.GetCategory(), Limit: request.GetLimit()}
	if err := s.service.SetBudget(ctx, budget); err != nil {
		return nil, statusError(ctx, "SetBudget", err)
	}
	return budgetMessage(budget), nil
}

func (s *Server) ListBudgets(ctx context.Context, _ *emptypb.Empty) (*ledgerv1.ListBudgetsResponse, error) {
	budgets, err := s.service.ListBudgets(ctx)
	if err != nil {
		return nil, statusError(ctx, "ListBudgets", err)
	}
	response := &ledgerv1.ListBudgetsResponse{Budgets: make([]*ledgerv1.Budget, 0, len(budgets))}
	for _, budget := range budgets {
		response.Budgets = append(response.Budgets, budgetMessage(budget))
	}
	return response, nil
}

// GetReportSummary runs the concurrent per-category calculation of the service.
func (s *Server) GetReportSummary(ctx context.Context, request *ledgerv1.ReportSummaryRequest) (*ledgerv1.ReportSummaryResponse, error) {
	summary, err := s.service.GetReportSummary(ctx, request.GetFrom(), request.GetTo())
	if err != nil {
		return nil, statusError(ctx, "GetReportSummary", err)
	}
	response := &ledgerv1.ReportSummaryResponse{
		From: summary.From, To: summary.To, Total: summary.Total,
		Categories: make([]*ledgerv1.CategoryReport, 0, len(summary.Categories)),
	}
	for _, category := range summary.Categories {
		response.Categories = append(response.Categories, &ledgerv1.CategoryReport{
			Category: category.Category, Amount: category.Amount,
			Limit: category.Limit, BudgetPercent: category.BudgetPercent,
		})
	}
	return response, nil
}

// ExportTransactionsCSV returns the whole history as one CSV file.
func (s *Server) ExportTransactionsCSV(ctx context.Context, _ *emptypb.Empty) (*ledgerv1.CSVFile, error) {
	var content bytes.Buffer
	if err := s.service.ExportTransactionsCSV(ctx, &content); err != nil {
		return nil, statusError(ctx, "ExportTransactionsCSV", err)
	}
	return &ledgerv1.CSVFile{Content: content.Bytes()}, nil
}

// ImportTransactions returns rejected elements in the summary. An interrupted
// import fails as a whole; elements saved before the interruption stay saved.
func (s *Server) ImportTransactions(ctx context.Context, request *ledgerv1.ImportTransactionsRequest) (*ledgerv1.ImportTransactionsResponse, error) {
	workers := service.DefaultImportWorkers
	if request.Workers != nil {
		workers = int(request.GetWorkers())
	}
	transactions := make([]service.Transaction, 0, len(request.GetTransactions()))
	for _, item := range request.GetTransactions() {
		transactions = append(transactions, transactionFromRequest(item))
	}
	summary, err := s.service.ImportTransactions(ctx, transactions, workers)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			log.Printf("bulk import interrupted: accepted=%d rejected=%d unprocessed=%d: %v",
				summary.Accepted, summary.Rejected, int64(len(transactions))-summary.Accepted-summary.Rejected, err)
		}
		return nil, statusError(ctx, "ImportTransactions", err)
	}
	response := &ledgerv1.ImportTransactionsResponse{
		Accepted: summary.Accepted,
		Rejected: summary.Rejected,
		Errors:   make([]*ledgerv1.ImportError, 0, len(summary.Errors)),
	}
	for _, importError := range summary.Errors {
		code, message := publicError(importError.Err)
		if code == codes.Internal {
			log.Printf("ImportTransactions element %d: %v", importError.Index, importError.Err)
		}
		response.Errors = append(response.Errors, &ledgerv1.ImportError{
			Index: int64(importError.Index), Code: uint32(code), Message: message,
		})
	}
	return response, nil
}

// LoggingInterceptor logs unary calls with their method, status code and
// duration. Successful health checks are skipped: probes run every few seconds.
func LoggingInterceptor(ctx context.Context, request any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
	started := time.Now()
	response, err := handler(ctx, request)
	if err == nil && strings.HasPrefix(info.FullMethod, "/grpc.health.v1.Health/") {
		return response, nil
	}
	log.Printf("grpc method=%s code=%s duration=%s", info.FullMethod, status.Code(err), time.Since(started))
	return response, err
}

// statusError converts a service error into the public gRPC status. The cause
// of an internal error is logged and never returned to the client.
func statusError(ctx context.Context, method string, err error) error {
	if ctx.Err() != nil && !errors.Is(err, service.ErrInvalidInput) && !errors.Is(err, service.ErrBudgetExceeded) {
		// A canceled SQL call may fail with a driver error instead of ctx.Err().
		return status.FromContextError(ctx.Err()).Err()
	}
	code, message := publicError(err)
	if code == codes.Internal {
		log.Printf("%s: %v", method, err)
	}
	return status.Error(code, message)
}

// publicError maps a service error to the code and message shown to clients.
func publicError(err error) (codes.Code, string) {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return codes.DeadlineExceeded, err.Error()
	case errors.Is(err, context.Canceled):
		return codes.Canceled, err.Error()
	case errors.Is(err, service.ErrBudgetExceeded):
		return codes.FailedPrecondition, "budget exceeded"
	case errors.Is(err, service.ErrInvalidInput):
		return codes.InvalidArgument, err.Error()
	default:
		return codes.Internal, "internal server error"
	}
}

func transactionFromRequest(request *ledgerv1.CreateTransactionRequest) service.Transaction {
	return service.Transaction{
		Amount: request.GetAmount(), Category: request.GetCategory(),
		Description: request.GetDescription(), Date: request.GetDate(),
	}
}

func transactionMessage(tx service.Transaction) *ledgerv1.Transaction {
	return &ledgerv1.Transaction{
		Id: int64(tx.ID), Amount: tx.Amount, Category: tx.Category,
		Description: tx.Description, Date: tx.Date,
	}
}

func budgetMessage(budget service.Budget) *ledgerv1.Budget {
	return &ledgerv1.Budget{Category: budget.Category, Limit: budget.Limit}
}
