package interceptor_test

import (
	"context"
	"errors"
	"testing"

	"go.opentelemetry.io/otel/metric"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"google.golang.org/grpc"

	"github.com/yshengliao/gortexa/interceptor"
	"github.com/yshengliao/gortexa/observability"
)

type deniedAuth struct{ err error }

func (a deniedAuth) Authenticate(context.Context) (context.Context, error) { return nil, a.err }

type deniedCounter struct {
	metric.Int64Counter
	ctx   context.Context
	total int64
}

func (c *deniedCounter) Add(ctx context.Context, n int64, opts ...metric.AddOption) {
	c.ctx = ctx
	c.total += n
	c.Int64Counter.Add(ctx, n, opts...)
}

func TestAuthDeniedUsesRequestContext(t *testing.T) {
	provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(sdkmetric.NewManualReader()))
	defer func() { _ = provider.Shutdown(t.Context()) }()
	counter, err := provider.Meter("test").Int64Counter("denied")
	if err != nil {
		t.Fatal(err)
	}
	spy := &deniedCounter{Int64Counter: counter}
	denied := errors.New("denied")
	auth := interceptor.AuthWith(deniedAuth{denied}, nil, &observability.GovernanceMetrics{AuthDenied: spy})
	ctx := t.Context()
	_, err = auth(ctx, nil, &grpc.UnaryServerInfo{FullMethod: "/test.Service/Read"}, func(context.Context, any) (any, error) { t.Fatal("handler called"); return nil, nil })
	if !errors.Is(err, denied) || spy.total != 1 || spy.ctx != ctx {
		t.Fatalf("auth error = %v, total = %d, original context = %t", err, spy.total, spy.ctx == ctx)
	}
}
