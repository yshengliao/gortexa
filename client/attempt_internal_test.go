package client

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestOutboundProbeGeneration(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := new(attemptBreaker)
		cfg := AttemptConfig{FailureThreshold: 1, Cooldown: time.Minute}
		old, _ := b.begin(cfg)
		current, _ := b.begin(cfg)
		b.finish(cfg, current, failed)
		time.Sleep(cfg.Cooldown)
		probe, ok := b.begin(cfg)
		if !ok {
			t.Fatal("probe rejected")
		}
		b.finish(cfg, old, healthy)
		if _, ok := b.begin(cfg); ok {
			t.Fatal("stale result released probe")
		}
		b.finish(cfg, probe, healthy)
		b.finish(cfg, old, failed)
		if _, ok := b.begin(cfg); !ok {
			t.Fatal("stale failure opened circuit")
		}
	})
}

func TestHalfOpenBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := AttemptConfig{Timeout: time.Hour, MaxResponseBytes: 1, FailureThreshold: 1, Cooldown: time.Minute}
		c, err := NewSingleAttemptClientWithBreaker(cfg, BreakerPolicy{HalfOpenMaxConcurrent: 2})
		if err != nil {
			t.Fatal(err)
		}
		b := &c.breaker
		start := func() attemptTicket {
			t.Helper()
			token, ok := b.begin(cfg)
			if !ok {
				t.Fatal("unexpected denial")
			}
			return token
		}
		denied := func() {
			t.Helper()
			if _, ok := b.begin(cfg); ok || c.Preflight() != ErrCircuitOpen {
				t.Fatal("expected open circuit")
			}
		}
		b.finish(cfg, start(), failed)
		denied()
		time.Sleep(cfg.Cooldown)
		for range 50 {
			if err := c.Preflight(); err != nil {
				t.Fatal("preflight consumed a probe")
			}
		}
		slow, fast := start(), start()
		denied()
		b.finish(cfg, fast, neutral)
		probe := start()
		denied()
		b.finish(cfg, probe, failed)
		time.Sleep(cfg.Cooldown)
		active := start()
		denied() // The old probe still occupies its concurrency slot.
		b.finish(cfg, slow, healthy)
		other := start()
		denied()
		b.finish(cfg, active, healthy)
		b.finish(cfg, other, failed) // Earlier generation.
		if c.Preflight() != nil {
			t.Fatal("stale failure changed circuit state")
		}
	})
}

func TestConcurrentProbeAdmission(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cfg := AttemptConfig{FailureThreshold: 1, Cooldown: time.Minute}
		b := attemptBreaker{policy: BreakerPolicy{HalfOpenMaxConcurrent: 3}}
		token, _ := b.begin(cfg)
		b.finish(cfg, token, failed)
		time.Sleep(cfg.Cooldown)
		admitted := make(chan struct{}, 50)
		release := make(chan struct{})
		for range cap(admitted) {
			go func() {
				if token, ok := b.begin(cfg); ok {
					admitted <- struct{}{}
					<-release
					b.finish(cfg, token, neutral)
				}
			}()
		}
		synctest.Wait()
		close(release)
		synctest.Wait()
		if len(admitted) != 3 || b.probes != 0 || b.until.IsZero() {
			t.Fatal("wrong probe count or neutral result closed circuit", len(admitted), b.probes)
		}
	})
}

func TestAddressFallbackThenReplyLost(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		hits.Add(1)
		panic(http.ErrAbortHandler)
	}))
	defer server.Close()
	c, err := NewSingleAttemptClient(AttemptConfig{Timeout: 2 * time.Second, MaxResponseBytes: 16})
	if err != nil {
		t.Fatal(err)
	}
	dial := c.transport.DialContext
	c.transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		// Simulate one failed candidate before the successful dial.
		if trace := httptrace.ContextClientTrace(ctx); trace != nil && trace.ConnectDone != nil {
			trace.ConnectDone("tcp6", "[::1]:1", errors.New("unavailable"))
		}
		return dial(ctx, network, address)
	}
	var failures atomic.Int32
	ctx := httptrace.WithClientTrace(t.Context(), &httptrace.ClientTrace{
		ConnectDone: func(_, _ string, err error) {
			if err != nil {
				failures.Add(1)
			}
		},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL, strings.NewReader("pay"))
	if err != nil {
		t.Fatal(err)
	}
	res, err := c.Do(req)
	if !errors.Is(err, ErrAttemptFailed) || res.Outcome != Unknown || hits.Load() != 1 || failures.Load() != 1 {
		t.Fatal(res, err, hits.Load(), failures.Load())
	}
}
