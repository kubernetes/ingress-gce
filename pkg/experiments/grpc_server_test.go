package experiments_test

import (
	"context"
	"net"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/local"
	"k8s.io/ingress-gce/pkg/experiments/pb/epb"
)

// testServer is meant to be used for testing purposes only.
// It enforces this by being in experiments_test package.
type testServer struct {
	epb.UnimplementedExperimentsServer
	client     client
	grpcServer *grpc.Server
	errHook    errorHook
}

type client interface {
	BoolFlagValueOrFailsafe(ctx context.Context, flagName string, failsafe bool) bool
	StringFlagValueOrFailsafe(ctx context.Context, flagName, failsafe string) string
	Int64FlagValueOrFailsafe(ctx context.Context, flagName string, failsafe int64) int64
	DoubleFlagValueOrFailsafe(ctx context.Context, flagName string, failsafe float64) float64
}

func newTestServer(experimentsClient client) *testServer {
	return &testServer{
		client:  experimentsClient,
		errHook: noopHook,
	}
}

func (s *testServer) setErrorHook(errHook errorHook) {
	s.errHook = errHook
}

type errorHook func(flagName string, failsafe any) error

func noopHook(flagName string, failsafe any) error {
	return nil
}

func (s *testServer) BoolFlagValueOrFailsafe(ctx context.Context, req *epb.BoolFlagValueOrFailsafeRequest) (*epb.BoolFlagValueOrFailsafeResponse, error) {
	if err := s.errHook(req.GetFlagName(), req.GetFailsafeValue()); err != nil {
		return nil, err
	}
	val := s.client.BoolFlagValueOrFailsafe(ctx, req.GetFlagName(), req.GetFailsafeValue())
	return &epb.BoolFlagValueOrFailsafeResponse{Value: val}, nil
}

func (s *testServer) StringFlagValueOrFailsafe(ctx context.Context, req *epb.StringFlagValueOrFailsafeRequest) (*epb.StringFlagValueOrFailsafeResponse, error) {
	if err := s.errHook(req.GetFlagName(), req.GetFailsafeValue()); err != nil {
		return nil, err
	}
	val := s.client.StringFlagValueOrFailsafe(ctx, req.GetFlagName(), req.GetFailsafeValue())
	return &epb.StringFlagValueOrFailsafeResponse{Value: val}, nil
}

func (s *testServer) Int64FlagValueOrFailsafe(ctx context.Context, req *epb.Int64FlagValueOrFailsafeRequest) (*epb.Int64FlagValueOrFailsafeResponse, error) {
	if err := s.errHook(req.GetFlagName(), req.GetFailsafeValue()); err != nil {
		return nil, err
	}
	val := s.client.Int64FlagValueOrFailsafe(ctx, req.GetFlagName(), req.GetFailsafeValue())
	return &epb.Int64FlagValueOrFailsafeResponse{Value: val}, nil
}

func (s *testServer) DoubleFlagValueOrFailsafe(ctx context.Context, req *epb.DoubleFlagValueOrFailsafeRequest) (*epb.DoubleFlagValueOrFailsafeResponse, error) {
	if err := s.errHook(req.GetFlagName(), req.GetFailsafeValue()); err != nil {
		return nil, err
	}
	val := s.client.DoubleFlagValueOrFailsafe(ctx, req.GetFlagName(), req.GetFailsafeValue())
	return &epb.DoubleFlagValueOrFailsafeResponse{Value: val}, nil
}

func (s *testServer) MustStartOnUnixSocket(t *testing.T, socketPath string) chan error {
	lis, err := net.Listen("unix", socketPath)
	if err != nil {
		t.Fatalf("Failed to listen on unix socket %s: %v.", socketPath, err)
	}

	s.grpcServer = grpc.NewServer(grpc.Creds(local.NewCredentials()))
	epb.RegisterExperimentsServer(s.grpcServer, s)

	errCh := make(chan error, 1)
	go func() {
		errCh <- s.grpcServer.Serve(lis)
	}()

	return errCh
}

func (s *testServer) Stop() {
	if s.grpcServer != nil {
		s.grpcServer.GracefulStop()
	}
}
