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

type receipts struct {
	probe
	reserved bool
	key      idempotency.Key
	fp       [32]byte
}

func (s *receipts) Begin(_ context.Context, k idempotency.Key, fp [32]byte, _ time.Duration) (idempotency.Result, error) {
	switch {
	case !s.reserved:
		s.reserved, s.key, s.fp = true, k, fp
		return idempotency.Result{State: idempotency.New, Claim: idempotency.Claim{Key: k}}, nil
	case k != s.key || fp != s.fp:
		return idempotency.Result{State: idempotency.Mismatch}, nil
	case s.completes > 0:
		return idempotency.Result{State: idempotency.Completed, Response: s.response}, nil
	default:
		return idempotency.Result{State: idempotency.InFlight}, nil
	}
}

func TestReceiptStates(t *testing.T) {
	t.Run("default", func(t *testing.T) { testReceipt(t, nil) })
	t.Run("custom", func(t *testing.T) { testReceipt(t, func(status int) bool { return status == 200 }) })
}

func testReceipt(t *testing.T, final func(int) bool) {
	s := new(receipts)
	c := cfg(s)
	c.Fingerprint = func(_ *http.Request, body []byte) ([32]byte, error) {
		return [32]byte{body[0]}, nil
	}
	c.Final = final
	mw, err := idempotency.ReceiptMiddleware(c)
	if err != nil {
		t.Fatal(err)
	}
	var calls int
	var h http.Handler
	send := func(body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/", strings.NewReader(body))
		r.Header.Set("Idempotency-Key", "key")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	h = mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		if calls > 1 {
			t.Fatal("command repeated")
		}
		if pending := send("a2"); pending.Code != 202 || pending.Header().Get(idempotency.StatusHeader) != "in-flight" || pending.Header().Get("Retry-After") != "1" || pending.Body.Len() != 0 {
			t.Fatalf("pending: %+v", pending)
		}
		if mismatch := send("b1"); mismatch.Code != 409 {
			t.Fatalf("mismatch: %+v", mismatch)
		}
		w.Header().Set(idempotency.StatusHeader, "in-flight")
		w.WriteHeader(202)
		_, _ = io.WriteString(w, "id42")
	}))
	first := send("a1")
	again := send("a3")
	if calls != 1 || s.completes != 1 || s.abandons != 0 || first.Code != 202 || again.Code != 202 ||
		first.Header().Get(idempotency.StatusHeader) != "accepted" || again.Header().Get(idempotency.StatusHeader) != "accepted" ||
		again.Header().Get(idempotency.ReplayHeader) != "true" || first.Body.String() != "id42" || again.Body.String() != "id42" {
		t.Fatal(first, again, s)
	}
	if mismatch := send("b1"); mismatch.Code != 409 || strings.Contains(mismatch.Body.String(), "id42") {
		t.Fatalf("mismatch: %+v", mismatch)
	}
}

func TestReceiptStatusOnlyOnAccepted(t *testing.T) {
	mw, err := idempotency.ReceiptMiddleware(cfg(new(receipts)))
	if err != nil {
		t.Fatal(err)
	}
	handler := mw(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(idempotency.StatusHeader, "in-flight")
		w.WriteHeader(200)
	}))
	for i := range 2 {
		w := httptest.NewRecorder()
		w.Header().Set(idempotency.StatusHeader, "in-flight")
		r := httptest.NewRequest("POST", "/", nil)
		r.Header.Set("Idempotency-Key", "key")
		handler.ServeHTTP(w, r)
		if w.Code != 200 || w.Header().Get(idempotency.StatusHeader) != "" || (w.Header().Get(idempotency.ReplayHeader) == "true") != (i == 1) {
			t.Fatal("incorrect receipt state", w)
		}
	}
}
