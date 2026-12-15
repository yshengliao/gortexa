package client

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	tracenoop "go.opentelemetry.io/otel/trace/noop"
)

func TestNewHTTPClient(t *testing.T) {
	c := NewHTTPClient(HTTPClientConfig{})
	if c.Timeout != 30*time.Second {
		t.Fatalf("timeout = %v", c.Timeout)
	}
	if c.Transport == nil {
		t.Fatal("nil transport")
	}
}

// TestNewHTTPClientNegativeTimeout pins that a negative Timeout — which
// net/http treats as "no deadline" — falls back to the 30s default.
func TestNewHTTPClientNegativeTimeout(t *testing.T) {
	c := NewHTTPClient(HTTPClientConfig{Timeout: -time.Second})
	if c.Timeout != 30*time.Second {
		t.Fatalf("timeout = %v, want 30s", c.Timeout)
	}
}

// TestNewHTTPClientCustomTimeout pins that a non-zero Timeout is honoured
// as-is instead of being replaced by the 30s default.
func TestNewHTTPClientCustomTimeout(t *testing.T) {
	c := NewHTTPClient(HTTPClientConfig{Timeout: 5 * time.Second})
	if c.Timeout != 5*time.Second {
		t.Fatalf("timeout = %v, want 5s", c.Timeout)
	}
}

// TestNewHTTPClientOTelTransport pins the observability contract: the client
// must ship an otelhttp-instrumented transport that records client spans and
// injects traceparent into outbound requests, rather than a bare http.Transport.
// Do not run with t.Parallel(): it sets process-global OTel state.
func TestNewHTTPClientOTelTransport(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithSpanProcessor(sr),
	)
	otel.SetTracerProvider(tp)
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator())
		otel.SetTracerProvider(tracenoop.NewTracerProvider())
		_ = tp.Shutdown(context.Background())
	})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Got-Traceparent", r.Header.Get("Traceparent"))
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	c := NewHTTPClient(HTTPClientConfig{})
	if c.Transport == nil || c.Transport == http.DefaultTransport {
		t.Fatalf("transport = %T, want otelhttp-wrapped transport", c.Transport)
	}
	resp, err := c.Get(srv.URL)
	if err != nil {
		t.Fatalf("GET %s: %v", srv.URL, err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()

	gotTraceparent := resp.Header.Get("X-Got-Traceparent")
	if gotTraceparent == "" {
		t.Fatal("outbound request missing Traceparent header")
	}
	extracted := propagation.TraceContext{}.Extract(
		context.Background(),
		propagation.HeaderCarrier{"Traceparent": []string{gotTraceparent}},
	)
	sc := trace.SpanContextFromContext(extracted)
	if !sc.IsValid() {
		t.Fatalf("invalid Traceparent %q", gotTraceparent)
	}

	ended := sr.Ended()
	if len(ended) != 1 {
		t.Fatalf("recorded %d spans, want 1", len(ended))
	}
	if ended[0].SpanKind() != trace.SpanKindClient {
		t.Fatalf("span kind = %v, want SpanKindClient", ended[0].SpanKind())
	}
	if ended[0].SpanContext().TraceID() != sc.TraceID() || ended[0].SpanContext().SpanID() != sc.SpanID() {
		t.Fatalf("recorded span %v does not match propagated Traceparent %v", ended[0].SpanContext(), sc)
	}
}
