package api

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	authv1 "github.com/skitchen1992/Ledger/gateway/auth/v1"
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
	calls []rpcCall
}

// rpcCall is one recorded call of a fake Ledger or Auth.
type rpcCall struct {
	method      string
	request     proto.Message
	received    time.Time
	deadline    time.Time
	hasDeadline bool
}

func newRPCCall(ctx context.Context, method string, request proto.Message) rpcCall {
	call := rpcCall{method: method, request: request, received: time.Now()}
	call.deadline, call.hasDeadline = ctx.Deadline()
	return call
}

func (f *fakeLedger) handle(ctx context.Context, method string, request proto.Message) (proto.Message, error) {
	f.mu.Lock()
	f.calls = append(f.calls, newRPCCall(ctx, method, request))
	respond := f.respond
	f.mu.Unlock()
	if respond == nil {
		return nil, nil
	}
	return respond(ctx, method, request)
}

func (f *fakeLedger) recorded() []rpcCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]rpcCall(nil), f.calls...)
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

func (f *fakeLedger) ExportTransactionsCSV(ctx context.Context, request *emptypb.Empty) (*ledgerv1.CSVFile, error) {
	return reply[*ledgerv1.CSVFile](f.handle(ctx, "ExportTransactionsCSV", request))
}

// fakeAuth is a scripted Auth gRPC server; password and token rules are tested
// with the real service in auth/internal/grpcapi.
type fakeAuth struct {
	authv1.UnimplementedAuthServiceServer
	respond func(ctx context.Context, method string, request proto.Message) (proto.Message, error)

	mu    sync.Mutex
	calls []rpcCall
}

func (f *fakeAuth) handle(ctx context.Context, method string, request proto.Message) (proto.Message, error) {
	f.mu.Lock()
	f.calls = append(f.calls, newRPCCall(ctx, method, request))
	respond := f.respond
	f.mu.Unlock()
	if respond == nil {
		return nil, nil
	}
	return respond(ctx, method, request)
}

func (f *fakeAuth) recorded() []rpcCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]rpcCall(nil), f.calls...)
}

func (f *fakeAuth) Register(ctx context.Context, request *authv1.RegisterRequest) (*authv1.RegisterResponse, error) {
	return reply[*authv1.RegisterResponse](f.handle(ctx, "Register", request))
}

func (f *fakeAuth) Login(ctx context.Context, request *authv1.LoginRequest) (*authv1.LoginResponse, error) {
	return reply[*authv1.LoginResponse](f.handle(ctx, "Login", request))
}

// testService is a fake gRPC service with its health server on bufconn.
type testService struct {
	health *health.Server
	server *grpc.Server
	conn   *grpc.ClientConn
}

type testLedger struct {
	fake *fakeLedger
	testService
}

// startService serves the registered service and a health service reporting
// name SERVING over an in-memory connection and returns the client connection.
func startService(t *testing.T, name string, register func(*grpc.Server)) testService {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	server := grpc.NewServer()
	register(server)
	healthServer := health.NewServer()
	healthServer.SetServingStatus(name, healthpb.HealthCheckResponse_SERVING)
	healthpb.RegisterHealthServer(server, healthServer)
	go server.Serve(listener)
	conn, err := grpc.NewClient("passthrough:///"+name,
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		conn.Close()
		server.Stop()
	})
	return testService{health: healthServer, server: server, conn: conn}
}

// startLedger serves fake and a SERVING health service over an in-memory
// connection and returns the client connection Gateway uses.
func startLedger(t *testing.T, fake *fakeLedger) testLedger {
	t.Helper()
	service := startService(t, ledgerv1.LedgerService_ServiceDesc.ServiceName, func(server *grpc.Server) {
		ledgerv1.RegisterLedgerServiceServer(server, fake)
	})
	return testLedger{fake: fake, testService: service}
}

// startAuth serves a fake Auth like startLedger.
func startAuth(t *testing.T, fake *fakeAuth) testService {
	t.Helper()
	return startService(t, authv1.AuthService_ServiceDesc.ServiceName, func(server *grpc.Server) {
		authv1.RegisterAuthServiceServer(server, fake)
	})
}

// testJWTSecret is shared by the test Gateway and the tokens signed in tests.
var testJWTSecret = []byte("gateway-test-secret-32-bytes-long")

// newHandler returns the production handler with the test JWT secret.
func newHandler(t *testing.T, ledger, auth grpc.ClientConnInterface, timeout time.Duration) http.Handler {
	t.Helper()
	handler, err := NewHandler(Config{Ledger: ledger, Auth: auth, JWTSecret: testJWTSecret, RequestTimeout: timeout})
	if err != nil {
		t.Fatal(err)
	}
	return handler
}

// newGateway returns the production handler connected to fake Ledger and an
// idle fake Auth over gRPC.
func newGateway(t *testing.T, fake *fakeLedger) http.Handler {
	t.Helper()
	return newHandler(t, startLedger(t, fake).conn, startAuth(t, &fakeAuth{}).conn, DefaultRequestTimeout)
}

func newTestHandler(t *testing.T) http.Handler {
	t.Helper()
	return newGateway(t, &fakeLedger{})
}

// testClaims are the claims Auth puts into an access token for user 1.
func testClaims() jwt.MapClaims {
	now := time.Now()
	return jwt.MapClaims{
		"iss":      "ledger-auth",
		"sub":      strconv.Itoa(1),
		"username": "alice",
		"iat":      now.Unix(),
		"exp":      now.Add(time.Hour).Unix(),
	}
}

// signToken signs claims independently of the Gateway verifier.
func signToken(t *testing.T, method jwt.SigningMethod, key any, claims jwt.MapClaims) string {
	t.Helper()
	signed, err := jwt.NewWithClaims(method, claims).SignedString(key)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

// authorize adds a valid access token to a request for a protected endpoint.
func authorize(t *testing.T, r *http.Request) *http.Request {
	t.Helper()
	r.Header.Set("Authorization", "Bearer "+signToken(t, jwt.SigningMethodHS256, testJWTSecret, testClaims()))
	return r
}

// callRecorder is a fake service that records its calls.
type callRecorder interface {
	recorded() []rpcCall
}

func assertNoCalls(t *testing.T, fake callRecorder) {
	t.Helper()
	if calls := fake.recorded(); len(calls) != 0 {
		t.Fatalf("service was called %d times (first %s), want no calls", len(calls), calls[0].method)
	}
}

// onlyCall returns the only recorded call and checks its method.
func onlyCall(t *testing.T, fake callRecorder, method string) rpcCall {
	t.Helper()
	calls := fake.recorded()
	if len(calls) != 1 || calls[0].method != method {
		t.Fatalf("calls = %v, want one %s", callMethods(calls), method)
	}
	return calls[0]
}

func callMethods(calls []rpcCall) []string {
	methods := make([]string, 0, len(calls))
	for _, call := range calls {
		methods = append(methods, call.method)
	}
	return methods
}
