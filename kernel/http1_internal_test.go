package kernel

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yshengliao/gortexa/config"
	"github.com/yshengliao/gortexa/health"
	"github.com/yshengliao/gortexa/interceptor"
)

func TestHTTP1OnlyRequiresPlainHTTP(t *testing.T) {
	for _, opts := range [][]Option{
		{WithoutInterceptors()},
		{WithoutInterceptors(), WithGateway(http.NotFoundHandler())},
		{WithHTTPHandler(http.NotFoundHandler()), WithInterceptors(interceptor.Set{})},
	} {
		if _, err := New(append(opts, WithHTTP1Only())...); err == nil {
			t.Error("accepted HTTP/1-only on a gRPC port")
		}
	}
}

// Pin the observed HTTP/1 behaviour for a single header value, including
// net/http's read buffer allowance. An oversized request must not reach auth.
func TestHTTP1HeaderBoundaries(t *testing.T) {
	for _, tc := range []struct {
		limit int
		want  [3]int
	}{
		{0, [3]int{401, 401, 401}},
		{16 << 10, [3]int{401, 431, 431}},
		{32 << 10, [3]int{401, 401, 431}},
	} {
		t.Run(fmt.Sprint(tc.limit), func(t *testing.T) {
			var calls atomic.Int32
			cfg := &config.Config{Server: config.ServerConfig{MaxHeaderBytes: tc.limit, ShutdownTimeout: time.Second}}
			app, err := New(WithConfig(cfg), WithLogger(quiet()), WithoutInterceptors(), WithHTTP1Only(), WithHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				calls.Add(1)
				w.WriteHeader(401)
			})))
			if err != nil {
				t.Fatal(err)
			}
			ln, err := listenTCP(t.Context(), "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- app.serve(ctx, ln) }()
			defer func() {
				cancel()
				if err := <-done; err != nil {
					t.Error(err)
				}
			}()
			url := "http://" + ln.Addr().String()
			client := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
			for i, n := range []int{8, 32, 40} {
				before := calls.Load()
				r, err := http.NewRequestWithContext(ctx, "GET", url, nil)
				if err != nil {
					t.Fatal(err)
				}
				r.Header.Set("X-Large", strings.Repeat("a", n<<10))
				resp, err := client.Do(r)
				if err != nil {
					t.Fatal(err)
				}
				_ = resp.Body.Close()
				if resp.ProtoMajor != 1 || resp.StatusCode != tc.want[i] || (calls.Load() != before) != (tc.want[i] == 401) {
					t.Errorf("%d KiB: %s %d, want HTTP/1.1 %d, handler calls %d", n, resp.Proto, resp.StatusCode, tc.want[i], calls.Load()-before)
				}
			}
			p := new(http.Protocols)
			p.SetUnencryptedHTTP2(true)
			h2 := &http.Client{Timeout: 3 * time.Second, Transport: &http.Transport{Protocols: p}}
			defer h2.CloseIdleConnections()
			before := calls.Load()
			if resp, err := h2.Get(url); err == nil {
				_ = resp.Body.Close()
				t.Fatalf("unexpected h2c response %s", resp.Proto)
			}
			if calls.Load() != before {
				t.Error("h2c preface reached application")
			}
		})
	}
}

func TestShutdownTotalTimeout(t *testing.T) {
	for _, tc := range []struct {
		name                string
		total, caller, want time.Duration
	}{
		{"default", 0, 0, 13 * time.Second},
		{"total", 8 * time.Second, 0, 8 * time.Second},
		{"delay exhausted", time.Second, 0, time.Second},
		{"caller wins", 8 * time.Second, 5 * time.Second, 5 * time.Second},
		{"per-phase wins", 30 * time.Second, 0, 13 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cfg := &config.Config{Server: config.ServerConfig{ShutdownDelay: 3 * time.Second, ShutdownTimeout: 10 * time.Second, ShutdownTotalTimeout: tc.total}}
				app := &App{cfg: cfg, health: health.NewRegistry()}
				calls := 0
				app.shutdownFns = []func(context.Context) error{
					func(ctx context.Context) error { calls++; <-ctx.Done(); return ctx.Err() },
					func(ctx context.Context) error {
						calls++
						if ctx.Err() == nil {
							t.Error("hook budget restarted")
						}
						return nil
					},
				}
				ctx := t.Context()
				if tc.caller > 0 {
					var cancel context.CancelFunc
					ctx, cancel = context.WithTimeout(ctx, tc.caller)
					defer cancel()
				}
				start := time.Now()
				for range 2 {
					if err := app.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
						t.Errorf("unexpected shutdown error %v", err)
					}
				}
				if got := time.Since(start); got != tc.want || calls != 2 {
					t.Errorf("elapsed %v want %v, %d hook calls", got, tc.want, calls)
				}
			})
		})
	}
}
