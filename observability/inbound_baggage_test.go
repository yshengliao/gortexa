package observability

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/stats"
)

func TestServerExtractsTraceWithoutClientBaggage(t *testing.T) {
	prev := otel.GetTextMapPropagator()
	t.Cleanup(func() { otel.SetTextMapPropagator(prev) })
	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))
	const id = "4bf92f3577b34da6a3ce929d0e0e4736"
	ctx := metadata.NewIncomingContext(context.Background(), metadata.Pairs(
		"traceparent", "00-"+id+"-00f067aa0ba902b7-01", "baggage", "tenant=outside,x-request-id=forged"))
	h := ServerStatsHandler()
	ctx = h.TagRPC(ctx, &stats.RPCTagInfo{FullMethodName: "/grpc.health.v1.Health/Check"})
	defer h.HandleRPC(ctx, &stats.End{})
	if trace.SpanContextFromContext(ctx).TraceID().String() != id {
		t.Error("lost trace parent")
	}
	out := propagation.MapCarrier{}
	otel.GetTextMapPropagator().Inject(ctx, out)
	if baggage.FromContext(ctx).Len() != 0 || out.Get("baggage") != "" {
		t.Fatal("inbound baggage propagated downstream")
	}
}
