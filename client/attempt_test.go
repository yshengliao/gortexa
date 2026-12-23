package client_test

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yshengliao/gortexa/client"
	"go.opentelemetry.io/otel/trace"
)

func attemptConfig() client.AttemptConfig {
	return client.AttemptConfig{Timeout: 2 * time.Second, MaxResponseBytes: 16, FailureThreshold: 2, Cooldown: time.Hour,
		Classify: func(status int, _ http.Header, data []byte) client.Outcome {
			switch {
			case status == 200 && string(data) == "ok":
				return client.Confirmed
			case status == 400 && string(data) == "invalid":
				return client.Rejected
			default:
				return client.Unknown
			}
		}}
}

func post(ctx context.Context, url string) *http.Request {
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader("body"))
	if err != nil {
		panic(err)
	}
	r.Header.Set("Idempotency-Key", "synthetic")
	return r
}

func TestSingleAttemptResponseEvidence(t *testing.T) {
	for _, tc := range []struct {
		code int
		data string
		want client.Outcome
		err  error
	}{
		{200, "ok", client.Confirmed, nil}, {400, "invalid", client.Rejected, nil},
		{200, "unknown format", client.Unknown, nil}, {307, "", client.Unknown, nil},
		{302, "", client.Unknown, nil}, {200, strings.Repeat("y", 16), client.Unknown, nil},
		{200, strings.Repeat("y", 17), client.Unknown, client.ErrResponseTooLarge},
	} {
		var hits atomic.Int32
		sc := trace.NewSpanContext(trace.SpanContextConfig{TraceID: trace.TraceID{1}, SpanID: trace.SpanID{2}})
		ctx := trace.ContextWithSpanContext(t.Context(), sc)
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			if !strings.Contains(r.Header.Get("Traceparent"), sc.TraceID().String()) {
				t.Error("lost trace")
			}
			if r.Method != http.MethodPost || r.URL.Path != "/charge" {
				t.Error("followed redirect")
			}
			w.Header().Set("Location", "/other")
			w.WriteHeader(tc.code)
			_, _ = io.WriteString(w, tc.data)
		}))
		c, err := client.NewSingleAttemptClient(attemptConfig())
		if err != nil {
			t.Fatal(err)
		}
		req := post(ctx, s.URL+"/charge")
		got, err := c.Do(req)
		s.Close()
		if hits.Load() != 1 || got.StatusCode != tc.code || got.Outcome != tc.want || !errors.Is(err, tc.err) ||
			(err != nil && len(got.Body) > 0) || (err == nil && string(got.Body) != tc.data) || req.Header.Get("Traceparent") != "" {
			t.Fatalf("%+v: result=%+v err=%v hits=%d", tc, got, err, hits.Load())
		}
	}
}

func TestSingleAttemptLoss(t *testing.T) {
	for _, drop := range []bool{true, false} {
		var commits atomic.Int32
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body)
			commits.Add(1)
			if drop {
				conn, _, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				_ = conn.Close()
			} else {
				<-r.Context().Done()
			}
		}))
		cfg := attemptConfig()
		if !drop {
			cfg.Timeout = 250 * time.Millisecond
		}
		c, err := client.NewSingleAttemptClient(cfg)
		if err != nil {
			t.Fatal(err)
		}
		got, err := c.Do(post(t.Context(), s.URL))
		s.Close()
		if err == nil || got.Outcome != client.Unknown || commits.Load() != 1 {
			t.Fatalf("drop=%t, result=%v err=%v commits=%d", drop, got, err, commits.Load())
		}
	}
}

func TestSingleAttemptBreaker(t *testing.T) {
	for _, tc := range []client.AttemptConfig{{Timeout: time.Second}, {MaxResponseBytes: 1}, {Timeout: time.Second, MaxResponseBytes: 1, FailureThreshold: 3}} {
		if _, err := client.NewSingleAttemptClient(tc); err == nil {
			t.Error("bad options accepted")
		}
	}
	var hits atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/busy":
			w.WriteHeader(429)
		case "/err":
			w.WriteHeader(500)
		default:
			w.WriteHeader(404)
		}
	}))
	defer s.Close()
	c, err := client.NewSingleAttemptClient(attemptConfig())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for range 4 {
		if res, err := c.Do(post(ctx, s.URL)); !errors.Is(err, context.Canceled) || res.Outcome != client.NotSent {
			t.Fatal(res, err)
		}
		if res, err := c.Do(nil); !errors.Is(err, client.ErrInvalidAttempt) || res.Outcome != client.NotSent {
			t.Fatal(res, err)
		}
		if res, err := c.Do(post(t.Context(), s.URL)); err != nil || res.StatusCode != 404 {
			t.Fatal(res, err)
		}
	}
	for _, path := range []string{"/err", "/busy"} {
		if _, err := c.Do(post(t.Context(), s.URL+path)); err != nil {
			t.Fatal(err)
		}
	}
	if res, err := c.Do(post(t.Context(), s.URL)); !errors.Is(err, client.ErrCircuitOpen) || res.Outcome != client.NotSent || hits.Load() != 6 {
		t.Fatal(res, err, hits.Load())
	}
}

func TestSingleAttemptMidFlightCancellation(t *testing.T) {
	started := make(chan struct{}, 4)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Baggage") != "" || r.Header.Get("Traceparent") != "" || r.Header.Get("Tracestate") != "" {
			t.Error("untrusted propagation")
		}
		_, _ = io.Copy(io.Discard, r.Body)
		started <- struct{}{}
		<-r.Context().Done()
	}))
	defer s.Close()
	c, err := client.NewSingleAttemptClient(attemptConfig())
	if err != nil {
		t.Fatal(err)
	}
	for range 3 {
		ctx, cancel := context.WithCancel(t.Context())
		req := post(ctx, s.URL)
		req.Header["baggage"] = []string{"private=value"}
		req.Header.Set("Tracestate", "external=value")
		req.Header.Set("Traceparent", "spoofed")
		go func() {
			select {
			case <-started:
				cancel()
			case <-ctx.Done():
			}
		}()
		res, err := c.Do(req)
		cancel()
		if !errors.Is(err, context.Canceled) || res.Outcome != client.Unknown || req.Header.Get("Traceparent") != "spoofed" {
			t.Fatal(res, err)
		}
	}
}

func TestPreConnectionFailure(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("unexpected request")
	}))
	s.Close()
	c, err := client.NewSingleAttemptClient(attemptConfig())
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		res, err := c.Do(post(t.Context(), s.URL))
		if !errors.Is(err, client.ErrAttemptFailed) || res.Outcome != client.NotSent {
			t.Fatalf("refused dial: %+v, %v", res, err)
		}
	}
	if err := c.Preflight(); !errors.Is(err, client.ErrCircuitOpen) {
		t.Fatal("dial errors should still count against provider health")
	}
}

func TestNeutralReplyPreservesFailures(t *testing.T) {
	cfg := attemptConfig()
	policy := client.BreakerPolicy{Neutral: func(status int, outcome client.Outcome) bool {
		return outcome == client.Unknown
	}}
	if _, err := client.NewSingleAttemptClientWithBreaker(client.AttemptConfig{Timeout: time.Second, MaxResponseBytes: 1}, policy); err == nil {
		t.Fatal("policy on disabled circuit")
	}
	if _, err := client.NewSingleAttemptClientWithBreaker(cfg, client.BreakerPolicy{HalfOpenMaxConcurrent: -1}); err == nil {
		t.Fatal("negative probe budget")
	}
	c, err := client.NewSingleAttemptClientWithBreaker(cfg, policy)
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/busy":
			w.WriteHeader(429)
		case "/failure":
			w.WriteHeader(500)
		default:
			w.WriteHeader(200)
		}
	}))
	defer s.Close()
	for _, path := range []string{"/failure", "/unknown", "/unknown", "/busy"} {
		if c.Preflight() != nil {
			t.Fatal("unexpected open circuit")
		}
		if result, err := c.Do(post(t.Context(), s.URL+path)); err != nil || result.Outcome != client.Unknown {
			t.Fatal(result, err)
		}
	}
	if c.Preflight() != client.ErrCircuitOpen {
		t.Fatal("neutral responses cleared prior health evidence")
	}
}

func TestSingleAttemptHandshakeFailure(t *testing.T) {
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("handler reached without a trusted certificate")
	}))
	s.Config.ErrorLog = log.New(io.Discard, "", 0)
	s.StartTLS()
	defer s.Close()
	c, err := client.NewSingleAttemptClient(attemptConfig())
	if err != nil {
		t.Fatal(err)
	}
	var connected, acquired atomic.Bool
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
		ConnectDone: func(_, _ string, err error) { connected.Store(err == nil) },
		GotConn:     func(httptrace.GotConnInfo) { acquired.Store(true) },
	})
	res, err := c.Do(post(ctx, s.URL))
	if !errors.Is(err, client.ErrAttemptFailed) || res.Outcome != client.NotSent || !connected.Load() || acquired.Load() {
		t.Fatalf("TLS handshake: %+v, %v", res, err)
	}
}
