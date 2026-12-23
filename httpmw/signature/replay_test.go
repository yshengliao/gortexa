package signature_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yshengliao/gortexa/httpmw"
	"github.com/yshengliao/gortexa/httpmw/signature"
)

type consume func(context.Context, signature.Principal, string, time.Duration) (bool, error)

func (f consume) Consume(ctx context.Context, p signature.Principal, n string, ttl time.Duration) (bool, error) {
	return f(ctx, p, n, ttl)
}

func v2(t *testing.T, cfg signature.Config, guard signature.ReplayGuard, onFailure func(signature.Failure)) http.Handler {
	t.Helper()
	verify, err := signature.NewV2(cfg, signature.ReplayConfig{Guard: guard, Timeout: time.Second, OnFailure: onFailure})
	if err != nil {
		t.Fatal(err)
	}
	return verify(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p, ok := signature.FromContext(r.Context()); !ok || p != tenant {
			t.Error("wrong principal")
		}
		w.WriteHeader(204)
	}))
}

func attempt(t *testing.T) *http.Request {
	t.Helper()
	r := httptest.NewRequest("GET", "/items?z=1&a=2", nil)
	r.Header.Set("Idempotency-Key", "order-1")
	if err := signature.SignV2(r, tenant, secret('a'), now, 32); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestConcurrentReplay(t *testing.T) {
	var seen sync.Map
	g := consume(func(_ context.Context, p signature.Principal, nonce string, ttl time.Duration) (bool, error) {
		if p != tenant || len(nonce) != 32 || ttl != 62*time.Second {
			t.Error("wrong replay scope or retention")
		}
		_, used := seen.LoadOrStore(nonce, true)
		return !used, nil
	})
	replicas := []http.Handler{v2(t, config(), g, nil), v2(t, config(), g, nil)}
	r := attempt(t)
	var accepted atomic.Int32
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Go(func() {
			switch code := run(replicas[i%2], r.Clone(t.Context())).Code; code {
			case 204:
				accepted.Add(1)
			case 401:
			default:
				t.Errorf("unexpected response %d", code)
			}
		})
	}
	wg.Wait()
	if accepted.Load() != 1 {
		t.Fatal(accepted.Load())
	}
	if err := signature.SignV2(r, tenant, secret('a'), now, 32); err != nil {
		t.Fatal(err)
	}
	if r.Header.Get("Idempotency-Key") != "order-1" || run(replicas[1], r).Code != 204 {
		t.Fatal("fresh retry failed")
	}
}

func TestV2RejectBeforeConsume(t *testing.T) {
	calls := 0
	var failures []signature.Failure
	h := httpmw.FreshRequestID(v2(t, config(), consume(func(context.Context, signature.Principal, string, time.Duration) (bool, error) {
		calls++
		return true, nil
	}), func(f signature.Failure) { failures = append(failures, f) }))
	original := attempt(t)
	for _, change := range []func(*http.Request){
		func(r *http.Request) { r.Header.Del(signature.NonceHeader) },
		func(r *http.Request) { r.Header.Set(signature.NonceHeader, strings.Repeat("0", 32)) },
		func(r *http.Request) { r.Header.Add(signature.NonceHeader, r.Header.Get(signature.NonceHeader)) },
		func(r *http.Request) { r.Header.Set(signature.NonceHeader, "bad") },
		func(r *http.Request) { r.Header.Set(signature.SignatureHeader, strings.Repeat("0", 64)) },
		func(r *http.Request) { r.URL.RawQuery = "a=3" },
		func(r *http.Request) { r.Header.Set("Idempotency-Key", "other") },
	} {
		r := original.Clone(t.Context())
		change(r)
		r.Pattern = "GET /items"
		n := len(failures)
		w := run(h, r)
		if w.Code != 401 || len(failures) != n+1 || failures[n].Reason != "invalid" || failures[n].Pattern != r.Pattern || failures[n].RequestID == "" || failures[n].RequestID != w.Header().Get("X-Request-ID") {
			t.Fatal(w.Code, failures)
		}
	}
	large := original.Clone(t.Context())
	large.ContentLength = 33
	n := len(failures)
	if w := run(h, large); w.Code != 413 || len(failures) != n+1 || failures[n].Reason != "too_large" {
		t.Fatal("size rejection")
	}
	legacy, err := signature.New(config())
	if err != nil {
		t.Fatal(err)
	}
	if run(legacy(http.NotFoundHandler()), original).Code != 401 {
		t.Fatal("accepted v2 as v1")
	}
	old := signed(t, tenant, 'a', now)
	old.Header.Set(signature.NonceHeader, original.Header.Get(signature.NonceHeader))
	if run(h, old).Code != 401 || calls != 0 {
		t.Fatal("downgrade or premature consume")
	}
	if run(h, original).Code != 204 || calls != 1 {
		t.Fatal("valid request lost")
	}
}

func TestV2FailClosed(t *testing.T) {
	for _, cfg := range []signature.ReplayConfig{{Timeout: time.Second}, {Guard: consume(func(context.Context, signature.Principal, string, time.Duration) (bool, error) { return true, nil })}} {
		if _, err := signature.NewV2(config(), cfg); err == nil {
			t.Fatal("invalid replay config")
		}
	}
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			code   int
			reason string
			fn     consume
		}{
			{401, "replay", func(context.Context, signature.Principal, string, time.Duration) (bool, error) { return false, nil }},
			{503, "unavailable", func(context.Context, signature.Principal, string, time.Duration) (bool, error) {
				return true, errors.New("private")
			}},
			{503, "unavailable", func(ctx context.Context, _ signature.Principal, _ string, _ time.Duration) (bool, error) {
				<-ctx.Done()
				return true, nil
			}},
		} {
			n := 0
			h := v2(t, config(), tc.fn, func(f signature.Failure) {
				n++
				if f.Reason != tc.reason {
					t.Error("wrong reason", f.Reason)
				}
			})
			w := run(h, attempt(t))
			if w.Code != tc.code || n != 1 || strings.Contains(w.Body.String(), "private") {
				t.Fatal(w.Code, n)
			}
		}
	})
}

// Independent Python hmac.digest vectors. Preserve repeated query order,
// the empty operator line and the escaped slash byte for byte.
func TestWireVectors(t *testing.T) {
	r := httptest.NewRequest("POST", "/v1/a%2Fb?z=a%20b&x=2&x=1", strings.NewReader("actor=impostor"))
	r.Header.Set("Idempotency-Key", "order-1")
	if err := signature.Sign(r, tenant, secret('a'), now, 32); err != nil {
		t.Fatal(err)
	}
	if r.Header.Get(signature.SignatureHeader) != "f901183c8a5ea96459bebb3f373028486e82b91a61d6fe37a7e35fa8d905ad59" {
		t.Fatal("v1 changed")
	}
	r.Header.Set(signature.NonceHeader, "000102030405060708090a0b0c0d0e0f")
	r.Header.Set(signature.SignatureHeader, "38a95cce6c93f91f38fa7b6ea777a30059a4340679df5c8ce38d3573c4e606b2")
	h := v2(t, config(), consume(func(context.Context, signature.Principal, string, time.Duration) (bool, error) { return true, nil }), nil)
	if w := run(h, r); w.Code != 204 {
		t.Fatal(w.Code)
	}
}

func TestExpiryWhileConsuming(t *testing.T) {
	for _, tc := range []struct {
		key   byte
		delay time.Duration
	}{{'b', time.Second}, {'a', 61 * time.Second}} {
		clock := now
		cfg := config()
		cfg.Now = func() time.Time { return clock }
		calls := 0
		h := v2(t, cfg, consume(func(context.Context, signature.Principal, string, time.Duration) (bool, error) {
			calls++
			clock = clock.Add(tc.delay)
			return true, nil
		}), nil)
		r := attempt(t)
		if err := signature.SignV2(r, tenant, secret(tc.key), now, 32); err != nil {
			t.Fatal(err)
		}
		if w := run(h, r); w.Code != 401 || calls != 1 {
			t.Fatal(w.Code, calls)
		}
	}
}

func TestFromVerifier(t *testing.T) {
	if _, err := signature.FromVerifier(nil); err == nil {
		t.Fatal("nil verifier")
	}
	for _, tc := range []struct {
		identity signature.Principal
		err      error
		code     int
	}{
		{operator, nil, 204}, {operator, errors.New("private"), 401}, {signature.Principal{Tenant: "invalid:"}, nil, 401},
	} {
		verify, err := signature.FromVerifier(func(*http.Request) (signature.Principal, error) { return tc.identity, tc.err })
		if err != nil {
			t.Fatal(err)
		}
		h := verify(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if signature.Scope(r) != "north:ops" {
				t.Fatal("wrong grant")
			}
			w.WriteHeader(204)
		}))
		if w := run(h, httptest.NewRequest("GET", "/", nil)); w.Code != tc.code || strings.Contains(w.Body.String(), "private") {
			t.Fatal(w.Code)
		}
	}
}

func TestV2RetentionBoundary(t *testing.T) {
	clock := now
	cfg := config()
	cfg.Now = func() time.Time { return clock }
	calls := 0
	g := consume(func(_ context.Context, _ signature.Principal, _ string, ttl time.Duration) (bool, error) {
		calls++
		if ttl != 65*time.Second {
			t.Fatal("missing skew margin", ttl)
		}
		return true, nil
	})
	replay := signature.ReplayConfig{Guard: g, Timeout: time.Second, RetentionMargin: 3 * time.Second}
	verify, err := signature.NewV2(cfg, replay)
	if err != nil {
		t.Fatal(err)
	}
	h := verify(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) }))
	for _, tc := range []struct {
		delay time.Duration
		code  int
	}{{0, 204}, {62*time.Second - time.Nanosecond, 204}, {62 * time.Second, 401}} {
		clock = now.Add(tc.delay)
		r := httptest.NewRequest("GET", "/", nil)
		if err := signature.SignV2(r, tenant, secret('a'), now.Add(time.Second), 32); err != nil {
			t.Fatal(err)
		}
		if w := run(h, r); w.Code != tc.code {
			t.Fatal(tc.delay, w.Code)
		}
	}
	if calls != 2 {
		t.Fatal(calls)
	}
	for _, margin := range []time.Duration{-1, 1<<63 - 1} {
		replay.RetentionMargin = margin
		if _, err := signature.NewV2(cfg, replay); err == nil {
			t.Fatal("bad retention accepted")
		}
	}
}
