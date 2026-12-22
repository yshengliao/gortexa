package idempotency_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yshengliao/gortexa/httpmw/idempotency"
)

type probe struct {
	begins, completes, abandons int
	response                    idempotency.Response
	err                         error
}

func (p *probe) Begin(_ context.Context, k idempotency.Key, _ [32]byte, _ time.Duration) (idempotency.Result, error) {
	p.begins++
	return idempotency.Result{State: idempotency.New, Claim: idempotency.Claim{Key: k, Version: 1}}, nil
}

func (p *probe) Complete(ctx context.Context, _ idempotency.Claim, r idempotency.Response, _ time.Duration) error {
	p.completes++
	p.response = r
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return p.err
}

func (p *probe) Abandon(context.Context, idempotency.Claim) error { p.abandons++; return p.err }

func cfg(s idempotency.Store) idempotency.Config {
	return idempotency.Config{Store: s, Scope: func(*http.Request) string { return "verified" }, Lease: time.Minute, TTL: time.Hour, MaxBodyBytes: 4, MaxResponseBytes: 4, Required: true}
}

func TestBeforeReservation(t *testing.T) {
	s := new(probe)
	for _, tc := range []struct {
		body, key, scope string
		want             int
	}{
		{"ab", "", "ok", 400}, {"ab", "key", "", 401}, {"abcde", "key", "ok", 413}, {"ab", "duplicate", "ok", 400},
	} {
		c := cfg(s)
		c.Scope = func(*http.Request) string { return tc.scope }
		mw, err := idempotency.Middleware(c)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest("POST", "/", strings.NewReader(tc.body))
		r.ContentLength = -1
		if tc.key != "" {
			r.Header.Set("Idempotency-Key", tc.key)
		}
		if tc.key == "duplicate" {
			r.Header.Add("Idempotency-Key", "other")
		}
		w := httptest.NewRecorder()
		mw(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("unreserved handler") })).ServeHTTP(w, r)
		if w.Code != tc.want || s.begins != 0 {
			t.Fatal(w.Code, s.begins)
		}
	}
	c := cfg(s)
	c.Required = false
	c.Header = "X-Once"
	mw, err := idempotency.Middleware(c)
	if err != nil {
		t.Fatal(err)
	}
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	r := httptest.NewRequest("POST", "/", nil)
	h.ServeHTTP(httptest.NewRecorder(), r)
	if s.begins != 0 {
		t.Fatal("optional key reserved")
	}
	r.Header.Set("X-Once", "k")
	h.ServeHTTP(httptest.NewRecorder(), r)
	if s.completes != 1 {
		t.Fatal("custom key skipped")
	}
}

func TestResponseDecisions(t *testing.T) {
	for _, tc := range []struct {
		status                     int
		body                       string
		fail                       bool
		want, completed, abandoned int
	}{
		{200, "abcd", false, 200, 1, 0}, {400, "abcd", false, 400, 1, 0}, {503, "abcd", false, 503, 0, 1},
		{200, "extra", false, 500, 0, 0}, {201, "abcd", true, 503, 1, 0}, {429, "abcd", false, 429, 0, 1},
	} {
		s := new(probe)
		if tc.fail {
			s.err = errors.New("private failure")
		}
		c := cfg(s)
		if tc.status == 429 {
			c.Final = func(int) bool { return false }
		}
		mw, err := idempotency.Middleware(c)
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		r := httptest.NewRequestWithContext(ctx, "POST", "/", strings.NewReader("body"))
		r.Header.Set("Idempotency-Key", "a")
		w := httptest.NewRecorder()
		mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			cancel()
			b, _ := io.ReadAll(r.Body)
			if string(b) != "body" {
				t.Fatal("missing request")
			}
			w.Header().Set("Set-Cookie", "private")
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(tc.status)
			w.Header().Set("Content-Type", "ignored")
			_, _ = io.WriteString(w, tc.body)
		})).ServeHTTP(w, r)
		cancel()
		if w.Code != tc.want || s.completes != tc.completed || s.abandons != tc.abandoned {
			t.Fatal(tc, w.Code, s)
		}
		if tc.status != tc.want && (strings.Contains(w.Body.String(), "private") || w.Header().Get("Set-Cookie") != "") {
			t.Fatal("uncommitted response escaped")
		}
		if s.completes == 1 && (s.response.Header.Get("Set-Cookie") != "" || s.response.Header.Get("Content-Type") != "text/plain") {
			t.Fatal("unsafe headers")
		}
	}
}

func TestFingerprint(t *testing.T) {
	fp := func(url, ct, body string) [32]byte {
		t.Helper()
		r := httptest.NewRequest("POST", url, nil)
		r.Pattern = "POST /orders/{id}"
		r.Header.Set("Content-Type", ct)
		h, err := idempotency.Fingerprint(r, []byte(body))
		if err != nil {
			t.Fatal(err)
		}
		return h
	}
	const path = "/orders/1?a=1&b=2"
	const ct = "application/json"
	const body = `{"a":1}`
	h := fp(path, ct, body)
	if h != fp("/orders/1?b=2&a=1", ct, `{ "a" : 1 }`) {
		t.Fatal("equivalent input differed")
	}
	for _, other := range [][32]byte{fp("/orders/2?a=1&b=2", ct, body), fp(path, "text/plain", body), fp(path, ct, `{"a":2,"a":1}`), fp(path, ct, `{"a":12}`)} {
		if h == other {
			t.Fatal("different command matched")
		}
	}
}

func BenchmarkFingerprint(b *testing.B) {
	r := httptest.NewRequest("POST", "/v1/orders?a=1&z=2", nil)
	r.Header.Set("Content-Type", "application/json")
	body := []byte(`{"payload":"` + strings.Repeat("a", 1010) + `"}`)
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	for b.Loop() {
		if _, err := idempotency.Fingerprint(r, body); err != nil {
			b.Fatal(err)
		}
	}
}
