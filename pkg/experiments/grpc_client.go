package experiments

import (
	"context"
	"fmt"
	"net"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/local"
	"k8s.io/ingress-gce/pkg/experiments/pb/epb"
	"k8s.io/klog/v2"
)

type GRPCClient struct {
	socketPath string
	logger     klog.Logger
	timeout    time.Duration
	client     epb.ExperimentsClient
	conn       *grpc.ClientConn
}

func NewGRPCClient(socketPath string, logger klog.Logger, timeout time.Duration) (*GRPCClient, error) {
	dialer := func(ctx context.Context, addr string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socketPath)
	}

	conn, err := grpc.NewClient(
		"passthrough:///unix",
		grpc.WithContextDialer(dialer),
		grpc.WithTransportCredentials(local.NewCredentials()),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create gRPC client for unix socket %s: %w", socketPath, err)
	}

	pbClient := epb.NewExperimentsClient(conn)
	return &GRPCClient{
		socketPath: socketPath,
		logger:     logger,
		timeout:    timeout,
		client:     pbClient,
		conn:       conn,
	}, nil
}

func (g *GRPCClient) Close() error {
	if g.conn != nil {
		return g.conn.Close()
	}
	return nil
}

func (g *GRPCClient) BoolFlagValueOrFailsafe(ctx context.Context, name string, failsafe bool) bool {
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()

	resp, err := g.client.BoolFlagValueOrFailsafe(ctx, &epb.BoolFlagValueOrFailsafeRequest{
		FlagName:      name,
		FailsafeValue: failsafe,
	})
	if err != nil {
		g.logger.Error(err, "failed to get bool flag value", "name", name)
		return failsafe
	}
	return resp.Value
}

func (g *GRPCClient) StringFlagValueOrFailsafe(ctx context.Context, name, failsafe string) string {
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()

	resp, err := g.client.StringFlagValueOrFailsafe(ctx, &epb.StringFlagValueOrFailsafeRequest{
		FlagName:      name,
		FailsafeValue: failsafe,
	})
	if err != nil {
		g.logger.Error(err, "failed to get string flag value", "name", name)
		return failsafe
	}
	return resp.Value
}

func (g *GRPCClient) Int64FlagValueOrFailsafe(ctx context.Context, name string, failsafe int64) int64 {
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()

	resp, err := g.client.Int64FlagValueOrFailsafe(ctx, &epb.Int64FlagValueOrFailsafeRequest{
		FlagName:      name,
		FailsafeValue: failsafe,
	})
	if err != nil {
		g.logger.Error(err, "failed to get int64 flag value", "name", name)
		return failsafe
	}
	return resp.Value
}

func (g *GRPCClient) DoubleFlagValueOrFailsafe(ctx context.Context, name string, failsafe float64) float64 {
	ctx, cancel := context.WithTimeout(ctx, g.timeout)
	defer cancel()

	resp, err := g.client.DoubleFlagValueOrFailsafe(ctx, &epb.DoubleFlagValueOrFailsafeRequest{
		FlagName:      name,
		FailsafeValue: failsafe,
	})
	if err != nil {
		g.logger.Error(err, "failed to get double flag value", "name", name)
		return failsafe
	}
	return resp.Value
}
