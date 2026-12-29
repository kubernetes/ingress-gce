package experiments_test

import (
	"path/filepath"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"k8s.io/ingress-gce/pkg/experiments"

	"k8s.io/klog/v2"
)

func TestGRPCClientSuccess(t *testing.T) {
	// Arrange
	ctx := t.Context()
	logger := klog.Background()

	mockClient := experiments.NewMockClient(logger)
	mockClient.Set("Bar", true)
	mockClient.Set("Foo", "Fighters")
	mockClient.Set("F", int64(1))
	mockClient.Set("Baz", float64(1.23))

	client := mustStartServerAndClient(t, newTestServer(mockClient), logger)

	testCases := []struct {
		name string
		get  func() any
		want any
	}{
		{"bool", func() any { return client.BoolFlagValueOrFailsafe(ctx, "Bar", false) }, true},
		{"string", func() any { return client.StringFlagValueOrFailsafe(ctx, "Foo", "Bar") }, "Fighters"},
		{"int64", func() any { return client.Int64FlagValueOrFailsafe(ctx, "F", 2) }, int64(1)},
		{"double", func() any { return client.DoubleFlagValueOrFailsafe(ctx, "Baz", 0.0) }, 1.23},
		{"unset failsafe true", func() any { return client.BoolFlagValueOrFailsafe(ctx, "FeatureUnset", true) }, true},
		{"unset failsafe false", func() any { return client.BoolFlagValueOrFailsafe(ctx, "FeatureUnset", false) }, false},
	}

	// Act & Assert
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.get(); got != tc.want {
				t.Errorf("got %v (%T), want %v (%T)", got, got, tc.want, tc.want)
			}
		})
	}
}

func TestGRPCClientFallbackWhenServerUnreachable(t *testing.T) {
	ctx := t.Context()
	logger := klog.Background()

	tmpDir := t.TempDir()
	socketPath := filepath.Join(tmpDir, "non_existent.sock")

	client, err := experiments.NewGRPCClient(socketPath, logger, time.Second)
	if err != nil {
		t.Fatalf("failed to create gRPC client: %v", err)
	}
	defer client.Close()

	if got := client.StringFlagValueOrFailsafe(ctx, "FeatureA", "fallback"); got != "fallback" {
		t.Errorf("expected failsafe `fallback` when server unreachable, got %q", got)
	}
}

// TestGRPCClientFallbackOnServerError verifies that the client returns the
// failsafe when the server returns an error. The test server returns (nil, err)
// whenever its errorHook returns a non-nil error.
func TestGRPCClientFallbackOnServerError(t *testing.T) {
	// Arrange
	ctx := t.Context()
	logger := klog.Background()

	mockClient := experiments.NewMockClient(logger)
	mockClient.Set("Bar", true)
	mockClient.Set("Foo", "Fighters")
	mockClient.Set("F", int64(1))
	mockClient.Set("Baz", float64(1.23))
	mockClient.Set("Healthy", "ok")

	errorFlags := map[string]error{
		"Bar": status.Error(codes.Internal, "internal error"),
		"Foo": status.Error(codes.Unavailable, "unavailable"),
		"F":   status.Error(codes.NotFound, "not found"),
		"Baz": status.Error(codes.InvalidArgument, "invalid argument"),
	}

	var flagsCalled sync.Map
	server := newTestServer(mockClient)
	server.setErrorHook(func(flagName string, failsafe any) error {
		flagsCalled.Store(flagName, struct{}{})
		return errorFlags[flagName]
	})
	client := mustStartServerAndClient(t, server, logger)

	testCases := []struct {
		name string
		flag string
		get  func() any
		want any
	}{
		{"bool", "Bar", func() any { return client.BoolFlagValueOrFailsafe(ctx, "Bar", false) }, false},
		{"string", "Foo", func() any { return client.StringFlagValueOrFailsafe(ctx, "Foo", "fallback") }, "fallback"},
		{"int64", "F", func() any { return client.Int64FlagValueOrFailsafe(ctx, "F", 2) }, int64(2)},
		{"double", "Baz", func() any { return client.DoubleFlagValueOrFailsafe(ctx, "Baz", 4.56) }, 4.56},
		{"no error for other flag", "Healthy", func() any { return client.StringFlagValueOrFailsafe(ctx, "Healthy", "fallback") }, "ok"},
	}

	// Act & Assert
	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := tc.get(); got != tc.want {
				t.Errorf("flag %q: got %v (%T), want %v (%T)", tc.flag, got, got, tc.want, tc.want)
			}
			if _, ok := flagsCalled.Load(tc.flag); !ok {
				t.Errorf("flag %q: request did not reach the server", tc.flag)
			}
		})
	}
}

// mustStartServerAndClient starts server on a unix socket in a temp dir and
// returns a client connected to it. Both are stopped on test cleanup.
func mustStartServerAndClient(t *testing.T, server *testServer, logger klog.Logger) *experiments.GRPCClient {
	t.Helper()
	socketPath := filepath.Join(t.TempDir(), "exp.sock")

	errCh := server.MustStartOnUnixSocket(t, socketPath)
	t.Cleanup(func() {
		server.Stop()
		if err := <-errCh; err != nil && err != grpc.ErrServerStopped {
			t.Errorf("Got unexpected err %v for grpcServer.Serve.", err)
		}
	})

	client, err := experiments.NewGRPCClient(socketPath, logger, 10*time.Second)
	if err != nil {
		t.Fatalf("failed to create gRPC client: %v", err)
	}
	t.Cleanup(func() {
		if err := client.Close(); err != nil {
			t.Error(err)
		}
	})
	return client
}
