//go:build integration

package observability_test

import (
	"context"
	"net/netip"
	"os"
	"strconv"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"google.golang.org/grpc/codes"
	_ "google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"

	"github.com/yshengliao/gortexa/config"
	"github.com/yshengliao/gortexa/observability"
)

// The monitoring target checks the corresponding series at the scrape endpoint.
func TestCollectorRPCMetrics(t *testing.T) {
	endpoint := os.Getenv("GORTEXA_TEST_OTLP")
	if endpoint == "" {
		t.Skip("run make test-monitoring with an isolated collector")
	}
	addr, err := netip.ParseAddrPort(endpoint)
	if err != nil || !addr.Addr().IsLoopback() {
		t.Fatal("expected a loopback collector")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	previous := otel.GetMeterProvider()
	defer otel.SetMeterProvider(previous)
	previousTracer, previousPropagator := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	defer otel.SetTracerProvider(previousTracer)
	defer otel.SetTextMapPropagator(previousPropagator)
	cfg, err := (config.ObservConfig{ServiceName: "monitoring-test", SampleRatio: 1, OTLPInsecure: true}).WithOTLP("", addr.Addr().String(), strconv.Itoa(int(addr.Port())))
	if err != nil {
		t.Fatal(err)
	}
	stopTrace, err := observability.SetupTracing(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, span := otel.Tracer("acceptance").Start(ctx, "gortexa.acceptance")
	t.Logf("acceptance-trace=%s", span.SpanContext().TraceID().String())
	span.End()
	if err := stopTrace(ctx); err != nil {
		t.Fatal(err)
	}
	shutdown, err := observability.SetupMetrics(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	h := observability.ServerStatsHandler()
	for _, code := range []codes.Code{codes.OK, codes.Unavailable} {
		call := h.TagRPC(ctx, &stats.RPCTagInfo{FullMethodName: "/grpc.health.v1.Health/Check"})
		start := time.Now()
		h.HandleRPC(call, &stats.Begin{BeginTime: start})
		h.HandleRPC(call, &stats.End{BeginTime: start, EndTime: start.Add(time.Millisecond), Error: status.Error(code, "test")})
	}
	if err := shutdown(ctx); err != nil {
		t.Fatal(err)
	}
}
