package grpcapi

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/skitchen1992/Ledger/ledger/domain"
	ledgerv1 "github.com/skitchen1992/Ledger/ledger/ledger/v1"
	"github.com/skitchen1992/Ledger/ledger/service"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

type ledgerRepository interface {
	domain.BudgetRepository
	domain.ExpenseRepository
	domain.UnitOfWork
	domain.ReportRepository
}

type testLedger struct {
	client ledgerv1.LedgerServiceClient
	server *grpc.Server
}

// startLedger serves the production gRPC handlers and Gateway-compatible
// service over an in-memory connection; only persistence is replaced.
func startLedger(t *testing.T, repository ledgerRepository) testLedger {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer(grpc.ChainUnaryInterceptor(LoggingInterceptor))
	application := service.NewReporting(service.New(repository, repository, repository), repository, nil)
	ledgerv1.RegisterLedgerServiceServer(server, NewServer(application))
	go server.Serve(listener)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		conn.Close()
		server.Stop()
	})
	return testLedger{client: ledgerv1.NewLedgerServiceClient(conn), server: server}
}

func TestTransactionsAndBudgetsRoundTrip(t *testing.T) {
	ledger := startLedger(t, newMemoryRepository())
	ctx := context.Background()
	assertTransactions(t, ledger, nil)
	assertBudgets(t, ledger, nil)

	budget, err := ledger.client.SetBudget(ctx, &ledgerv1.CreateBudgetRequest{Category: "еда", Limit: 5000})
	if err != nil || !proto.Equal(budget, &ledgerv1.Budget{Category: "еда", Limit: 5000}) {
		t.Fatalf("SetBudget = %v, %v", budget, err)
	}
	first := &ledgerv1.Transaction{Id: 1, Amount: 450, Category: "еда", Description: "ланч", Date: "2025-09-10"}
	assertAdded(t, ledger, first)
	_, err = ledger.client.AddTransaction(ctx, &ledgerv1.CreateTransactionRequest{Amount: 4550.01, Category: "еда", Date: "2025-09-11"})
	assertStatus(t, err, codes.FailedPrecondition, "budget exceeded")
	second := &ledgerv1.Transaction{Id: 2, Amount: 80.5, Category: "транспорт", Description: "метро", Date: "2025-09-11"}
	assertAdded(t, ledger, second)

	assertTransactions(t, ledger, []*ledgerv1.Transaction{first, second})
	assertBudgets(t, ledger, []*ledgerv1.Budget{{Category: "еда", Limit: 5000}})
}

func TestInvalidInputReturnsInvalidArgumentWithoutChanges(t *testing.T) {
	type call func(context.Context, ledgerv1.LedgerServiceClient) error
	addTransaction := func(amount float64, category string) call {
		return func(ctx context.Context, client ledgerv1.LedgerServiceClient) error {
			_, err := client.AddTransaction(ctx, &ledgerv1.CreateTransactionRequest{Amount: amount, Category: category, Date: "2026-11-01"})
			return err
		}
	}
	setBudget := func(category string, limit float64) call {
		return func(ctx context.Context, client ledgerv1.LedgerServiceClient) error {
			_, err := client.SetBudget(ctx, &ledgerv1.CreateBudgetRequest{Category: category, Limit: limit})
			return err
		}
	}
	report := func(from, to string) call {
		return func(ctx context.Context, client ledgerv1.LedgerServiceClient) error {
			_, err := client.GetReportSummary(ctx, &ledgerv1.ReportSummaryRequest{From: from, To: to})
			return err
		}
	}
	importWith := func(workers int64) call {
		return func(ctx context.Context, client ledgerv1.LedgerServiceClient) error {
			_, err := client.ImportTransactions(ctx, &ledgerv1.ImportTransactionsRequest{
				Transactions: []*ledgerv1.CreateTransactionRequest{{Amount: 1, Category: "еда", Date: "2026-11-01"}},
				Workers:      proto.Int64(workers),
			})
			return err
		}
	}
	const (
		badAmount   = "transaction amount must be a positive finite number"
		badCategory = "transaction category must not be empty"
		badLimit    = "budget limit must be a positive finite number"
		badWorkers  = "invalid input: workers must be between 1 and 32"
	)
	for _, tc := range []struct {
		name    string
		call    call
		message string
	}{
		{name: "zero amount", call: addTransaction(0, "еда"), message: badAmount},
		{name: "negative amount", call: addTransaction(-1, "еда"), message: badAmount},
		{name: "NaN amount", call: addTransaction(math.NaN(), "еда"), message: badAmount},
		{name: "infinite amount", call: addTransaction(math.Inf(1), "еда"), message: badAmount},
		{name: "empty category", call: addTransaction(1, ""), message: badCategory},
		{name: "blank category", call: addTransaction(1, " \t\n"), message: badCategory},
		{name: "zero limit", call: setBudget("еда", 0), message: badLimit},
		{name: "negative limit", call: setBudget("еда", -1), message: badLimit},
		{name: "NaN limit", call: setBudget("еда", math.NaN()), message: badLimit},
		{name: "infinite limit", call: setBudget("еда", math.Inf(1)), message: badLimit},
		{name: "blank budget category", call: setBudget(" ", 100), message: "budget category must not be empty"},
		{name: "invalid report date", call: report("2026-02-30", "2026-03-01"), message: "invalid input: date must be a valid YYYY-MM-DD"},
		{name: "reversed report interval", call: report("2026-11-30", "2026-11-01"), message: "invalid input: from must not be after to"},
		{name: "zero workers", call: importWith(0), message: badWorkers},
		{name: "negative workers", call: importWith(-2), message: badWorkers},
		{name: "too many workers", call: importWith(33), message: badWorkers},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ledger := startLedger(t, newMemoryRepository())
			seedBudgetAndTransaction(t, ledger)
			assertStatus(t, tc.call(context.Background(), ledger.client), codes.InvalidArgument, tc.message)
			assertBudgets(t, ledger, []*ledgerv1.Budget{{Category: "еда", Limit: 10}})
			assertTransactions(t, ledger, []*ledgerv1.Transaction{{Id: 1, Amount: 4, Category: "еда", Date: "2026-11-01"}})
			assertAdded(t, ledger, &ledgerv1.Transaction{Id: 2, Amount: 6, Category: "еда", Date: "2026-11-01"})
		})
	}
}

func TestBudgetUpdatesKeepHistoryAndUseCumulativeSpending(t *testing.T) {
	ledger := startLedger(t, newMemoryRepository())
	ctx := context.Background()
	assertAdded(t, ledger, &ledgerv1.Transaction{Id: 1, Amount: 60, Category: "еда", Date: "2026-11-01"})
	nextID := int64(2)
	for _, tc := range []struct {
		limit, amount float64
		exceeded      bool
	}{
		{limit: 100, amount: 40},
		{limit: 150, amount: 50},
		{limit: 100, amount: 1, exceeded: true},
		{limit: 200, amount: 50},
	} {
		if _, err := ledger.client.SetBudget(ctx, &ledgerv1.CreateBudgetRequest{Category: "еда", Limit: tc.limit}); err != nil {
			t.Fatal(err)
		}
		if tc.exceeded {
			_, err := ledger.client.AddTransaction(ctx, &ledgerv1.CreateTransactionRequest{Amount: tc.amount, Category: "еда", Date: "2026-11-01"})
			assertStatus(t, err, codes.FailedPrecondition, "budget exceeded")
			continue
		}
		assertAdded(t, ledger, &ledgerv1.Transaction{Id: nextID, Amount: tc.amount, Category: "еда", Date: "2026-11-01"})
		nextID++
	}
	// Categories are independent; a category without a budget is unlimited.
	if _, err := ledger.client.SetBudget(ctx, &ledgerv1.CreateBudgetRequest{Category: "транспорт", Limit: 20}); err != nil {
		t.Fatal(err)
	}
	assertAdded(t, ledger, &ledgerv1.Transaction{Id: 5, Amount: 20, Category: "транспорт", Date: "2026-11-01"})
	assertAdded(t, ledger, &ledgerv1.Transaction{Id: 6, Amount: 10000, Category: "книги", Date: "2026-11-01"})
	_, err := ledger.client.AddTransaction(ctx, &ledgerv1.CreateTransactionRequest{Amount: 1, Category: "еда", Date: "2026-11-01"})
	assertStatus(t, err, codes.FailedPrecondition, "budget exceeded")
	assertBudgets(t, ledger, []*ledgerv1.Budget{{Category: "еда", Limit: 200}, {Category: "транспорт", Limit: 20}})
	if got := len(listTransactions(t, ledger)); got != 6 {
		t.Fatalf("history has %d transactions, want 6", got)
	}
}

func TestExactLimitsRequiredDatesAndArbitraryPrecision(t *testing.T) {
	ledger := startLedger(t, newMemoryRepository())
	ctx := context.Background()
	if _, err := ledger.client.SetBudget(ctx, &ledgerv1.CreateBudgetRequest{Category: "еда", Limit: 0.3}); err != nil {
		t.Fatal(err)
	}
	want := []*ledgerv1.Transaction{
		{Id: 1, Amount: 0.1, Category: "еда", Date: "2026-11-01"},
		{Id: 2, Amount: 0.2, Category: "еда", Date: "2026-11-02"},
		{Id: 3, Amount: 0.00001, Category: "книги", Description: "малая сумма", Date: "2026-11-01"},
		{Id: 4, Amount: 1000000000000, Category: "книги", Date: "2020-01-01"},
	}
	for _, tx := range want {
		assertAdded(t, ledger, tx)
	}
	_, err := ledger.client.AddTransaction(ctx, &ledgerv1.CreateTransactionRequest{Amount: 0.0000001, Category: "еда", Date: "2026-11-01"})
	assertStatus(t, err, codes.FailedPrecondition, "budget exceeded")
	// The date is required and must be a real day written as YYYY-MM-DD.
	for _, date := range []string{"", " ", "произвольная дата", "2026-02-30", "01.11.2026", "2026-1-5", "0000-01-01"} {
		_, err := ledger.client.AddTransaction(ctx, &ledgerv1.CreateTransactionRequest{Amount: 0.1, Category: "книги", Date: date})
		assertStatus(t, err, codes.InvalidArgument, "invalid input: date must be a valid YYYY-MM-DD")
	}
	assertTransactions(t, ledger, want)
}

func TestRepositoryFailuresReturnInternalAndHideCause(t *testing.T) {
	output := captureLog(t)
	for _, tc := range []struct {
		method string
		call   func(context.Context, ledgerv1.LedgerServiceClient) error
	}{
		{method: "ListBudgets", call: func(ctx context.Context, client ledgerv1.LedgerServiceClient) error {
			_, err := client.ListBudgets(ctx, &emptypb.Empty{})
			return err
		}},
		{method: "ListTransactions", call: func(ctx context.Context, client ledgerv1.LedgerServiceClient) error {
			_, err := client.ListTransactions(ctx, &emptypb.Empty{})
			return err
		}},
		{method: "SetBudget", call: func(ctx context.Context, client ledgerv1.LedgerServiceClient) error {
			_, err := client.SetBudget(ctx, &ledgerv1.CreateBudgetRequest{Category: "еда", Limit: 100})
			return err
		}},
		{method: "AddTransaction", call: func(ctx context.Context, client ledgerv1.LedgerServiceClient) error {
			_, err := client.AddTransaction(ctx, &ledgerv1.CreateTransactionRequest{Amount: 1, Category: "еда", Date: "2026-11-01"})
			return err
		}},
		{method: "GetReportSummary", call: func(ctx context.Context, client ledgerv1.LedgerServiceClient) error {
			_, err := client.GetReportSummary(ctx, &ledgerv1.ReportSummaryRequest{From: "2026-11-01", To: "2026-11-30"})
			return err
		}},
	} {
		t.Run(tc.method, func(t *testing.T) {
			repository := newMemoryRepository()
			ledger := startLedger(t, repository)
			seedBudgetAndTransaction(t, ledger)
			output.Reset()
			repository.state.err = errors.New("SQL password=secret failed")
			assertStatus(t, tc.call(context.Background(), ledger.client), codes.Internal, "internal server error")
			if got := output.String(); !strings.Contains(got, tc.method+": ") || !strings.Contains(got, "SQL password=secret failed") {
				t.Errorf("log = %q, want the hidden cause of %s", got, tc.method)
			}
			repository.state.err = nil
			assertBudgets(t, ledger, []*ledgerv1.Budget{{Category: "еда", Limit: 10}})
			assertTransactions(t, ledger, []*ledgerv1.Transaction{{Id: 1, Amount: 4, Category: "еда", Date: "2026-11-01"}})
		})
	}
}

func TestReportSummaryIncludesBothBoundariesOnlyCanonicalDatesAndBudgets(t *testing.T) {
	repository := newMemoryRepository()
	// Rows saved before dates were validated stay in history but not in reports.
	repository.state.transactions = []domain.Transaction{
		{ID: 1, Amount: 1000, Category: "книги", Date: "ноябрь"},
		{ID: 2, Amount: 1000, Category: "книги"},
	}
	ledger := startLedger(t, repository)
	ctx := context.Background()
	for _, budget := range []*ledgerv1.CreateBudgetRequest{{Category: "еда", Limit: 200}, {Category: "книги", Limit: 3000}} {
		if _, err := ledger.client.SetBudget(ctx, budget); err != nil {
			t.Fatal(err)
		}
	}
	for _, tx := range []*ledgerv1.CreateTransactionRequest{
		{Amount: 100, Category: "еда", Date: "2026-11-01"},
		{Amount: 0.5, Category: "еда", Date: "2026-11-30"},
		{Amount: 7, Category: "транспорт", Date: "2026-11-15"},
		{Amount: 50, Category: "еда", Date: "2026-10-31"},
		{Amount: 49, Category: "еда", Date: "2026-12-01"},
	} {
		if _, err := ledger.client.AddTransaction(ctx, tx); err != nil {
			t.Fatal(err)
		}
	}
	report, err := ledger.client.GetReportSummary(ctx, &ledgerv1.ReportSummaryRequest{From: "2026-11-01", To: "2026-11-30"})
	if err != nil {
		t.Fatal(err)
	}
	// The budget share covers expenses of the period only: 100.5 of 200 is 50.25%.
	want := &ledgerv1.ReportSummaryResponse{From: "2026-11-01", To: "2026-11-30", Total: 107.5, Categories: []*ledgerv1.CategoryReport{
		{Category: "еда", Amount: 100.5, Limit: proto.Float64(200), BudgetPercent: proto.Float64(50.25)},
		{Category: "книги", Amount: 0, Limit: proto.Float64(3000), BudgetPercent: proto.Float64(0)},
		{Category: "транспорт", Amount: 7},
	}}
	if !proto.Equal(report, want) {
		t.Errorf("report = %v, want %v", report, want)
	}
	report, err = ledger.client.GetReportSummary(ctx, &ledgerv1.ReportSummaryRequest{From: "2027-01-01", To: "2027-01-31"})
	want = &ledgerv1.ReportSummaryResponse{From: "2027-01-01", To: "2027-01-31", Categories: []*ledgerv1.CategoryReport{
		{Category: "еда", Limit: proto.Float64(200), BudgetPercent: proto.Float64(0)},
		{Category: "книги", Limit: proto.Float64(3000), BudgetPercent: proto.Float64(0)},
	}}
	if err != nil || !proto.Equal(report, want) {
		t.Errorf("empty interval = %v, %v; want only budgets with zero amounts", report, err)
	}
}

func TestExportTransactionsCSVKeepsHistoryOrderAndQuotes(t *testing.T) {
	ledger := startLedger(t, newMemoryRepository())
	ctx := context.Background()
	for _, tx := range []*ledgerv1.CreateTransactionRequest{
		{Amount: 1000000000000, Category: "книги", Description: "собрание, том 1", Date: "2026-11-02"},
		{Amount: 0.1, Category: "еда", Description: `ланч "у дома"`, Date: "2026-11-01"},
	} {
		if _, err := ledger.client.AddTransaction(ctx, tx); err != nil {
			t.Fatal(err)
		}
	}
	file, err := ledger.client.ExportTransactionsCSV(ctx, &emptypb.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	want := "id,date,category,amount,description\n" +
		"1,2026-11-02,книги,1000000000000,\"собрание, том 1\"\n" +
		"2,2026-11-01,еда,0.1,\"ланч \"\"у дома\"\"\"\n"
	if got := string(file.GetContent()); got != want {
		t.Errorf("CSV = %q, want %q", got, want)
	}
	empty, err := startLedger(t, newMemoryRepository()).client.ExportTransactionsCSV(ctx, &emptypb.Empty{})
	if err != nil || string(empty.GetContent()) != "id,date,category,amount,description\n" {
		t.Errorf("empty export = %q, %v; want only the header", empty.GetContent(), err)
	}
}

func TestImportTransactionsReturnsPerElementStatuses(t *testing.T) {
	ledger := startLedger(t, newMemoryRepository())
	ctx := context.Background()
	if _, err := ledger.client.SetBudget(ctx, &ledgerv1.CreateBudgetRequest{Category: "еда", Limit: 10}); err != nil {
		t.Fatal(err)
	}
	// One worker processes elements in input order, so budget rejections are deterministic.
	response, err := ledger.client.ImportTransactions(ctx, &ledgerv1.ImportTransactionsRequest{
		Workers: proto.Int64(1),
		Transactions: []*ledgerv1.CreateTransactionRequest{
			{Amount: 4, Category: "еда", Description: "ланч", Date: "2026-11-01"},
			{Amount: 0, Category: "еда", Date: "2026-11-01"},
			{Amount: 5, Category: " ", Date: "2026-11-01"},
			{Amount: 7, Category: "еда", Date: "2026-11-01"},
			{Amount: 6, Category: "еда", Date: "2026-11-02"},
			{Amount: 0.00001, Category: "книги", Date: "2026-11-01"},
			{Amount: 1, Category: "книги", Date: "любая дата"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := &ledgerv1.ImportTransactionsResponse{Accepted: 3, Rejected: 4, Errors: []*ledgerv1.ImportError{
		{Index: 1, Code: uint32(codes.InvalidArgument), Message: "transaction amount must be a positive finite number"},
		{Index: 2, Code: uint32(codes.InvalidArgument), Message: "transaction category must not be empty"},
		{Index: 3, Code: uint32(codes.FailedPrecondition), Message: "budget exceeded"},
		{Index: 6, Code: uint32(codes.InvalidArgument), Message: "invalid input: date must be a valid YYYY-MM-DD"},
	}}
	if !proto.Equal(response, want) {
		t.Fatalf("summary = %v, want %v", response, want)
	}
	assertTransactions(t, ledger, []*ledgerv1.Transaction{
		{Id: 1, Amount: 4, Category: "еда", Description: "ланч", Date: "2026-11-01"},
		{Id: 2, Amount: 6, Category: "еда", Date: "2026-11-02"},
		{Id: 3, Amount: 0.00001, Category: "книги", Date: "2026-11-01"},
	})
}

func TestImportTransactionsWithDefaultWorkersKeepsBudgetUnderConcurrency(t *testing.T) {
	ledger := startLedger(t, newMemoryRepository())
	ctx := context.Background()
	if _, err := ledger.client.SetBudget(ctx, &ledgerv1.CreateBudgetRequest{Category: "еда", Limit: 25}); err != nil {
		t.Fatal(err)
	}
	request := &ledgerv1.ImportTransactionsRequest{}
	for i := 0; i < 60; i++ {
		category := "еда"
		if i%3 == 0 {
			category = "транспорт"
		}
		request.Transactions = append(request.Transactions, &ledgerv1.CreateTransactionRequest{Amount: 1, Category: category, Date: "2026-11-01"})
	}
	response, err := ledger.client.ImportTransactions(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	// 40 food elements compete for 25 units; 20 unbudgeted transport elements all pass.
	if response.GetAccepted() != 45 || response.GetRejected() != 15 || len(response.GetErrors()) != 15 {
		t.Fatalf("summary = %v, want 45 accepted and 15 rejected", response)
	}
	for i, element := range response.GetErrors() {
		if element.GetIndex()%3 == 0 || codes.Code(element.GetCode()) != codes.FailedPrecondition ||
			element.GetMessage() != "budget exceeded" || (i > 0 && element.GetIndex() <= response.GetErrors()[i-1].GetIndex()) {
			t.Fatalf("errors must be ordered budget rejections of food elements: %v", response.GetErrors())
		}
	}
	food, ids := 0, make(map[int64]bool)
	history := listTransactions(t, ledger)
	for _, tx := range history {
		if tx.GetCategory() == "еда" {
			food++
		}
		if ids[tx.GetId()] {
			t.Errorf("duplicate ID %d in history", tx.GetId())
		}
		ids[tx.GetId()] = true
	}
	if len(history) != 45 || food != 25 {
		t.Fatalf("history has %d rows and %d food rows, want 45 and 25", len(history), food)
	}
}

func TestImportTransactionsHidesRepositoryFailuresPerElement(t *testing.T) {
	output := captureLog(t)
	repository := newMemoryRepository()
	repository.state.err = errors.New("SQL password=secret failed")
	ledger := startLedger(t, repository)
	response, err := ledger.client.ImportTransactions(context.Background(), &ledgerv1.ImportTransactionsRequest{
		Workers:      proto.Int64(2),
		Transactions: []*ledgerv1.CreateTransactionRequest{{Amount: 1, Category: "еда", Date: "2026-11-01"}, {Amount: 0, Category: "еда", Date: "2026-11-01"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := &ledgerv1.ImportTransactionsResponse{Rejected: 2, Errors: []*ledgerv1.ImportError{
		{Index: 0, Code: uint32(codes.Internal), Message: "internal server error"},
		{Index: 1, Code: uint32(codes.InvalidArgument), Message: "transaction amount must be a positive finite number"},
	}}
	if !proto.Equal(response, want) {
		t.Fatalf("summary = %v, want %v", response, want)
	}
	if got := output.String(); !strings.Contains(got, "ImportTransactions element 0: SQL password=secret failed") {
		t.Errorf("log = %q, want the hidden repository cause for element 0", got)
	}
}

// slowCategoryRepository blocks units of work for the "slow" category until
// the call context ends, as a locked PostgreSQL row would.
type slowCategoryRepository struct {
	memoryRepository
	started chan struct{}
}

func (r slowCategoryRepository) WithinCategory(ctx context.Context, category string, apply func(domain.BudgetRepository, domain.ExpenseRepository) error) error {
	if category != "slow" {
		return r.memoryRepository.WithinCategory(ctx, category, apply)
	}
	select {
	case r.started <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return fmt.Errorf("lock category: %w", ctx.Err())
}

func TestImportDeadlineReachesLedgerAndKeepsProcessedElements(t *testing.T) {
	output := captureLog(t)
	repository := slowCategoryRepository{memoryRepository: newMemoryRepository(), started: make(chan struct{}, 1)}
	ledger := startLedger(t, repository)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	_, err := ledger.client.ImportTransactions(ctx, &ledgerv1.ImportTransactionsRequest{
		Workers: proto.Int64(1),
		Transactions: []*ledgerv1.CreateTransactionRequest{
			{Amount: 1, Category: "еда", Date: "2026-11-01"}, {Amount: 0, Category: "еда", Date: "2026-11-01"}, {Amount: 1, Category: "slow", Date: "2026-11-01"}, {Amount: 2, Category: "еда", Date: "2026-11-01"},
		},
	})
	assertStatus(t, err, codes.DeadlineExceeded, "")
	// The client deadline is propagated: the blocked unit of work must end and
	// the handler must return, otherwise GracefulStop would wait forever.
	ledger.server.GracefulStop()
	select {
	case <-repository.started:
	default:
		t.Fatal("the slow element was never processed")
	}
	if got := output.String(); !strings.Contains(got, "bulk import interrupted: accepted=1 rejected=1 unprocessed=2") {
		t.Errorf("log = %q, want the partial summary", got)
	}
	history, err := repository.memoryRepository.ListTransactions(context.Background())
	if err != nil || len(history) != 1 || history[0] != (domain.Transaction{ID: 1, Amount: 1, Category: "еда", Date: "2026-11-01"}) {
		t.Fatalf("history after deadline = %+v, %v; want only the element saved before it", history, err)
	}
}

func TestConcurrentTransactionsKeepBudgetAndUniqueIDs(t *testing.T) {
	ledger := startLedger(t, newMemoryRepository())
	ctx := context.Background()
	if _, err := ledger.client.SetBudget(ctx, &ledgerv1.CreateBudgetRequest{Category: "еда", Limit: 20}); err != nil {
		t.Fatal(err)
	}
	var (
		mu        sync.Mutex
		ids       = make(map[int64]bool)
		conflicts int
		workers   sync.WaitGroup
	)
	for i := 0; i < 40; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			tx, err := ledger.client.AddTransaction(ctx, &ledgerv1.CreateTransactionRequest{Amount: 1, Category: "еда", Date: "2026-11-01"})
			mu.Lock()
			defer mu.Unlock()
			switch status.Code(err) {
			case codes.OK:
				if ids[tx.GetId()] {
					t.Errorf("two calls returned the same ID %d", tx.GetId())
				}
				ids[tx.GetId()] = true
			case codes.FailedPrecondition:
				conflicts++
			default:
				t.Errorf("concurrent AddTransaction error = %v", err)
			}
		}()
	}
	workers.Wait()
	if len(ids) != 20 || conflicts != 20 {
		t.Errorf("created = %d, conflicts = %d, want 20 each", len(ids), conflicts)
	}
}

func TestCallsLogMethodCodeAndDuration(t *testing.T) {
	output := captureLog(t)
	ledger := startLedger(t, newMemoryRepository())
	if _, err := ledger.client.ListBudgets(context.Background(), &emptypb.Empty{}); err != nil {
		t.Fatal(err)
	}
	_, err := ledger.client.AddTransaction(context.Background(), &ledgerv1.CreateTransactionRequest{Category: "еда"})
	assertStatus(t, err, codes.InvalidArgument, "")
	got := output.String()
	for _, want := range []string{
		"grpc method=/ledger.v1.LedgerService/ListBudgets code=OK duration=",
		"grpc method=/ledger.v1.LedgerService/AddTransaction code=InvalidArgument duration=",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("log = %q, want %q", got, want)
		}
	}

	// Probes call the health service every few seconds; only failures are logged.
	healthCheck := &grpc.UnaryServerInfo{FullMethod: "/grpc.health.v1.Health/Check"}
	output.Reset()
	LoggingInterceptor(context.Background(), nil, healthCheck, func(context.Context, any) (any, error) { return nil, nil })
	if got := output.String(); got != "" {
		t.Errorf("successful health check logged %q", got)
	}
	LoggingInterceptor(context.Background(), nil, healthCheck, func(context.Context, any) (any, error) {
		return nil, status.Error(codes.NotFound, "unknown service")
	})
	if got := output.String(); !strings.Contains(got, "grpc method=/grpc.health.v1.Health/Check code=NotFound") {
		t.Errorf("failed health check log = %q", got)
	}
}

func TestStatusErrorPrefersContextErrorForDriverFailures(t *testing.T) {
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	invalid := domain.ValidationError{Cause: errors.New("transaction category must not be empty")}
	for _, tc := range []struct {
		name string
		ctx  context.Context
		err  error
		code codes.Code
	}{
		{name: "driver error after cancel", ctx: canceled, err: errors.New("driver: bad connection"), code: codes.Canceled},
		{name: "driver error after deadline", ctx: expired, err: errors.New("driver: bad connection"), code: codes.DeadlineExceeded},
		{name: "validation stays definitive", ctx: canceled, err: invalid, code: codes.InvalidArgument},
		{name: "budget stays definitive", ctx: canceled, err: fmt.Errorf("category: %w", service.ErrBudgetExceeded), code: codes.FailedPrecondition},
		{name: "service deadline", ctx: context.Background(), err: fmt.Errorf("sum: %w", context.DeadlineExceeded), code: codes.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := status.Code(statusError(tc.ctx, "Test", tc.err)); got != tc.code {
				t.Errorf("code = %s, want %s", got, tc.code)
			}
		})
	}
}

func seedBudgetAndTransaction(t *testing.T, ledger testLedger) {
	t.Helper()
	if _, err := ledger.client.SetBudget(context.Background(), &ledgerv1.CreateBudgetRequest{Category: "еда", Limit: 10}); err != nil {
		t.Fatal(err)
	}
	assertAdded(t, ledger, &ledgerv1.Transaction{Id: 1, Amount: 4, Category: "еда", Date: "2026-11-01"})
}

// assertAdded creates want without its ID and checks the saved transaction.
func assertAdded(t *testing.T, ledger testLedger, want *ledgerv1.Transaction) {
	t.Helper()
	got, err := ledger.client.AddTransaction(context.Background(), &ledgerv1.CreateTransactionRequest{
		Amount: want.GetAmount(), Category: want.GetCategory(), Description: want.GetDescription(), Date: want.GetDate(),
	})
	if err != nil || !proto.Equal(got, want) {
		t.Fatalf("AddTransaction = %v, %v; want %v", got, err, want)
	}
}

func listTransactions(t *testing.T, ledger testLedger) []*ledgerv1.Transaction {
	t.Helper()
	response, err := ledger.client.ListTransactions(context.Background(), &emptypb.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	return response.GetTransactions()
}

func assertTransactions(t *testing.T, ledger testLedger, want []*ledgerv1.Transaction) {
	t.Helper()
	got := listTransactions(t, ledger)
	if !equalMessages(got, want) {
		t.Fatalf("transactions = %v, want %v", got, want)
	}
}

func assertBudgets(t *testing.T, ledger testLedger, want []*ledgerv1.Budget) {
	t.Helper()
	response, err := ledger.client.ListBudgets(context.Background(), &emptypb.Empty{})
	if err != nil {
		t.Fatal(err)
	}
	if got := response.GetBudgets(); !equalMessages(got, want) {
		t.Fatalf("budgets = %v, want %v", got, want)
	}
}

func equalMessages[T proto.Message](got, want []T) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if !proto.Equal(got[i], want[i]) {
			return false
		}
	}
	return true
}

func assertStatus(t *testing.T, err error, code codes.Code, message string) {
	t.Helper()
	got, ok := status.FromError(err)
	if !ok || got.Code() != code || (message != "" && got.Message() != message) {
		t.Fatalf("error = %v, want status %s %q", err, code, message)
	}
}

// lockedBuffer collects log output written by server goroutines.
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
