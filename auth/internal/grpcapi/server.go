// Package grpcapi exposes the Auth service over gRPC. Handlers call the service
// layer and translate its errors into gRPC status codes; they hold no rules.
package grpcapi

import (
	"context"
	"errors"
	"log"
	"strings"
	"time"

	authv1 "github.com/skitchen1992/Ledger/auth/auth/v1"
	"github.com/skitchen1992/Ledger/auth/domain"
	"github.com/skitchen1992/Ledger/auth/service"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Server implements authv1.AuthServiceServer.
type Server struct {
	authv1.UnimplementedAuthServiceServer
	service *service.Service
}

// NewServer wraps a ready service; the caller owns its resources.
func NewServer(s *service.Service) *Server {
	return &Server{service: s}
}

func (s *Server) Register(ctx context.Context, request *authv1.RegisterRequest) (*authv1.RegisterResponse, error) {
	user, err := s.service.Register(ctx, request.GetUsername(), request.GetPassword())
	if err != nil {
		return nil, statusError(ctx, "Register", err)
	}
	return &authv1.RegisterResponse{UserId: user.ID, Username: user.Username}, nil
}

func (s *Server) Login(ctx context.Context, request *authv1.LoginRequest) (*authv1.LoginResponse, error) {
	token, err := s.service.Login(ctx, request.GetUsername(), request.GetPassword())
	if err != nil {
		return nil, statusError(ctx, "Login", err)
	}
	return &authv1.LoginResponse{
		AccessToken: token.AccessToken,
		TokenType:   "Bearer",
		ExpiresIn:   int64(token.ExpiresIn / time.Second),
	}, nil
}

// LoggingInterceptor logs unary calls with their method, status code and
// duration, never their requests: those contain passwords. Successful health
// checks are skipped because probes run every few seconds.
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
	if ctx.Err() != nil && !isClientError(err) {
		// A canceled SQL call may fail with a driver error instead of ctx.Err().
		return status.FromContextError(ctx.Err()).Err()
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return status.Error(codes.DeadlineExceeded, err.Error())
	case errors.Is(err, context.Canceled):
		return status.Error(codes.Canceled, err.Error())
	case errors.Is(err, domain.ErrInvalidInput):
		return status.Error(codes.InvalidArgument, err.Error())
	case errors.Is(err, domain.ErrUserExists):
		return status.Error(codes.AlreadyExists, domain.ErrUserExists.Error())
	case errors.Is(err, domain.ErrInvalidCredentials):
		return status.Error(codes.Unauthenticated, domain.ErrInvalidCredentials.Error())
	default:
		log.Printf("%s: %v", method, err)
		return status.Error(codes.Internal, "internal server error")
	}
}

func isClientError(err error) bool {
	return errors.Is(err, domain.ErrInvalidInput) || errors.Is(err, domain.ErrUserExists) ||
		errors.Is(err, domain.ErrInvalidCredentials)
}
