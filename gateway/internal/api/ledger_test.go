package api

import (
	"context"
	"net"
	"net/http"
	"sync"
	"testing"
	"time"

	ledgerv1 "github.com/skitchen1992/Ledger/gateway/ledger/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health"
	healthpb "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/emptypb"
)

// fakeLedger is a scripted Ledger gRPC server. Gateway tests check how HTTP is
// translated to gRPC and back; business rules are tested with the real service
// in ledger/internal/grpcapi.
type fakeLedger struct {
	ledgerv1.UnimplementedLedgerServiceServer
	// respond returns the reply for a call; nil or a nil reply means an empty message.
	respond func(ctx context.Context, method string, request proto.Message) (proto.Message, error)

	mu    sync.Mutex
	calls []ledgerCall
}

type ledgerCall struct {
	method      string
	request     proto.Message
	received    time.Time
	deadline    time.Time
	hasDeadline bool
}

func (f *fakeLedger) handle(ctx context.Context, method string, request proto.Message) (proto.Message, error) {
	call := ledgerCall{method: method, request: request, received: time.Now()}
	call.deadline, call.hasDeadline = ctx.Deadline()
	f.mu.Lock()
	f.calls = append(f.calls, call)
	respond := f.respond
	f.mu.Unlock()
	if respond == nil {
		return nil, nil
	}
	return respond(ctx, method, request)
}

func (f *fakeLedger) recorded() []ledgerCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]ledgerCall(nil), f.calls...)
}

// reply converts a scripted reply to the RPC result type.
func reply[T proto.Message](message proto.Message, err error) (T, error) {
	var zero T
	if err != nil {
		return zero, err
	}
	if message == nil {
		return zero.ProtoReflect().New().Interface().(T), nil
	}
	return message.(T), nil
}

func (f *fakeLedger) AddTransaction(ctx context.Context, request *ledgerv1.CreateTransactionRequest) (*ledgerv1.Transaction, error) {
	return reply[*ledgerv1.Transaction](f.handle(ctx, "AddTransaction", request))
}

func (f *fakeLedger) ListTransactions(ctx context.Context, request *emptypb.Empty) (*ledgerv1.ListTransactionsResponse, error) {
	return reply[*ledgerv1.ListTransactionsResponse](f.handle(ctx, "ListTransactions", request))
}

func (f *fakeLedger) SetBudget(ctx context.Context, request *ledgerv1.CreateBudgetRequest) (*ledgerv1.Budget, error) {
	return reply[*ledgerv1.Budget](f.handle(ctx, "SetBudget", request))
}

func (f *fakeLedger) ListBudgets(ctx context.Context, request *emptypb.Empty) (*ledgerv1.ListBudgetsResponse, error) {
	return reply[*ledgerv1.ListBudgetsResponse](f.handle(ctx, "ListBudgets", request))
}

func (f *fakeLedger) GetReportSummary(ctx context.Context, request *ledgerv1.ReportSummaryRequest) (*ledgerv1.ReportSummaryResponse, error) {
	return reply[*ledgerv1.ReportSummaryResponse](f.handle(ctx, "GetReportSummary", request))
}

func (f *fakeLedger) ImportTransactions(ctx context.Context, request *ledgerv1.ImportTransactionsRequest) (*ledgerv1.ImportTransactionsResponse, error) {
	return reply[*ledgerv1.ImportTransactionsResponse](f.handle(ctx, "ImportTransactions", request))
}

type testLedger struct {
	fake   *fakeLedger
	health *health.Server
	server *grpc.Server
	conn   *grpc.ClientConn
}

// startLedger serves fake and a SERVING health service over an in-memory
// connection and returns the client connection Gateway uses.
func startLedger(t *testing.T, fake *fakeLedger) testLedger {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	ledgerv1.RegisterLedgerServiceServer(server, fake)
	healthServer := health.NewServer()
	healthServer.SetServingStatus(ledgerv1.LedgerService_ServiceDesc.ServiceName, healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(server, healthServer)
	go server.Serve(listener)
	conn, err := grpc.NewClient("passthrough:///ledger",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		conn.Close()
		server.Stop()
	})
	return testLedger{fake: fake, health: healthServer, server: server, conn: conn}
}

// newGateway returns the production handler connected to fake over gRPC.
func newGateway(t *testing.T, fake *fakeLedger) http.Handler {
	t.Helper()
	return NewHandler(startLedger(t, fake).conn)
}

func newTestHandler(t *testing.T) http.Handler {
	t.Helper()
	return newGateway(t, &fakeLedger{})
}

func assertNoLedgerCalls(t *testing.T, fake *fakeLedger) {
	t.Helper()
	if calls := fake.recorded(); len(calls) != 0 {
		t.Fatalf("Ledger was called %d times (first %s), want no calls", len(calls), calls[0].method)
	}
}

// onlyCall returns the only recorded call and checks its method.
func onlyCall(t *testing.T, fake *fakeLedger, method string) ledgerCall {
	t.Helper()
	calls := fake.recorded()
	if len(calls) != 1 || calls[0].method != method {
		t.Fatalf("Ledger calls = %v, want one %s", callMethods(calls), method)
	}
	return calls[0]
}

func callMethods(calls []ledgerCall) []string {
	methods := make([]string, 0, len(calls))
	for _, call := range calls {
		methods = append(methods, call.method)
	}
	return methods
}
