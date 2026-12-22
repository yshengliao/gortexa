package signature_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yshengliao/gortexa/httpmw"
	"github.com/yshengliao/gortexa/httpmw/signature"
)

var (
	tenant   = signature.Principal{Tenant: "north"}
	operator = signature.Principal{Tenant: "north", Operator: "ops"}
	now      = time.Unix(1700000000, 0)
)

func secret(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func config() signature.Config {
	return signature.Config{
		Keys: map[signature.Principal][]signature.Key{
			tenant:            {{Secret: secret('a')}, {Secret: secret('b'), Until: now.Add(time.Second)}},
			operator:          {{Secret: secret('c')}},
			{Tenant: "south"}: {{Secret: secret('d')}},
		},
		MaxAge: time.Minute, FutureSkew: time.Second, MaxBodyBytes: 32, Now: func() time.Time { return now },
	}
}

func signed(t *testing.T, p signature.Principal, b byte, at time.Time) *http.Request {
	t.Helper()
	r := httptest.NewRequest("POST", "/v1/a%2Fb?z=a%20b&x=1&x=2", strings.NewReader("actor=impostor"))
	r.Header.Set("Idempotency-Key", "order-1")
	if err := signature.Sign(r, p, secret(b), at, 128); err != nil {
		t.Fatal(err)
	}
	return r
}

func run(h http.Handler, r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func TestSignedFields(t *testing.T) {
	mw, err := signature.New(config())
	if err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	h := httpmw.AccessLog(slog.New(slog.NewJSONHandler(&log, nil)))(mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, ok := signature.FromContext(r.Context())
		body, err := io.ReadAll(r.Body)
		if !ok || p != tenant || signature.Scope(r) != "north:" || string(body) != "actor=impostor" || err != nil {
			t.Error("identity or body mismatch")
		}
		w.WriteHeader(204)
	})))
	r := signed(t, tenant, 'a', now)
	if r.Header.Get(signature.SignatureHeader) != "559ad180fc54e7813551b8e23b4b710d18f87a207b8a142f5336902616c451cf" {
		t.Fatal("canonical signature changed")
	}
	r.URL.RawQuery = "x=1&x=2&z=a+b"
	if w := run(h, r); w.Code != 204 {
		t.Fatal(w.Code)
	}
	for name, change := range map[string]func(*http.Request){
		"method":      func(r *http.Request) { r.Method = "PUT" },
		"path":        func(r *http.Request) { r.URL.RawPath = "" },
		"query":       func(r *http.Request) { r.URL.RawQuery = "x=2&x=1&z=a+b" },
		"malformed":   func(r *http.Request) { r.URL.RawQuery += "&bad=%zz" },
		"tenant":      func(r *http.Request) { r.Header.Set(signature.TenantHeader, "south") },
		"operator":    func(r *http.Request) { r.Header.Set(signature.OperatorHeader, "ops") },
		"idempotency": func(r *http.Request) { r.Header.Set("Idempotency-Key", "other") },
		"timestamp":   func(r *http.Request) { r.Header.Set(signature.TimestampHeader, "1699999999") },
		"duplicate":   func(r *http.Request) { r.Header.Add(signature.TenantHeader, "north") },
		"signature":   func(r *http.Request) { r.Header.Add(signature.SignatureHeader, "invalid") },
		"body":        func(r *http.Request) { r.Body = io.NopCloser(strings.NewReader("changed")) },
	} {
		r := signed(t, tenant, 'a', now)
		change(r)
		w := run(h, r)
		if w.Code != 401 || !json.Valid(w.Body.Bytes()) {
			t.Errorf("%s: %d", name, w.Code)
		}
		for _, v := range []string{"actor=impostor", string(secret('a')), r.Header.Get(signature.SignatureHeader)} {
			if strings.Contains(log.String()+w.Body.String(), v) {
				t.Errorf("%s leaked request material", name)
			}
		}
	}
	for _, n := range []int64{40, -1} {
		r := signed(t, tenant, 'a', now)
		r.ContentLength = n
		r.Body = io.NopCloser(strings.NewReader(strings.Repeat("x", 40)))
		if w := run(h, r); w.Code != 413 {
			t.Error(w.Code)
		}
	}
}

func TestRotationAndSkew(t *testing.T) {
	cfg := config()
	clock := now
	cfg.Now = func() time.Time { return clock }
	mw, err := signature.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Keys[tenant][0].Secret[0] = 0
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	for _, tc := range []struct {
		k     byte
		delta int
		want  int
	}{{'a', -60, 204}, {'a', 1, 204}, {'a', -61, 401}, {'a', 2, 401}, {'b', 0, 204}, {'c', 0, 401}} {
		if w := run(h, signed(t, tenant, tc.k, now.Add(time.Duration(tc.delta)*time.Second))); w.Code != tc.want {
			t.Error(tc, w.Code)
		}
	}
	clock = now.Add(time.Second)
	if w := run(h, signed(t, tenant, 'b', now)); w.Code != 401 {
		t.Fatal(w.Code)
	}
}

func TestOperatorScope(t *testing.T) {
	auth, err := signature.New(config())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		p        signature.Principal
		k        byte
		resource string
		hide     bool
		want     int
	}{
		{tenant, 'a', "north", false, 403}, {operator, 'c', "north", false, 204}, {operator, 'c', "south", false, 403}, {operator, 'c', "south", true, 404},
	} {
		only := signature.OperatorOnly(func(*http.Request) string { return tc.resource }, tc.hide)
		h := auth(only(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p, _ := signature.FromContext(r.Context())
			if p.Actor() != "ops" || signature.Scope(r) != "north:ops" {
				t.Error("unverified actor")
			}
			w.WriteHeader(204)
		})))
		if w := run(h, signed(t, tc.p, tc.k, now)); w.Code != tc.want {
			t.Error(tc, w.Code)
		}
	}
}

func TestInvalidGrants(t *testing.T) {
	for _, keys := range [][]signature.Key{nil, {{Secret: []byte("short")}}, {{Secret: secret('a')}}, {{Secret: secret(0)}}, {{Secret: secret('x'), Until: now}}, {{Secret: secret('x'), From: now.Add(time.Hour)}}} {
		cfg := config()
		cfg.Keys[operator] = keys
		if _, err := signature.New(cfg); err == nil || strings.Contains(err.Error(), "short") {
			t.Fatal("invalid grant")
		}
	}
	cfg := config()
	cfg.Keys = nil
	if _, err := signature.New(cfg); err == nil {
		t.Fatal("empty grant set")
	}
	k := signature.Key{Secret: secret('x')}
	b, _ := json.Marshal(k)
	if strings.Contains(fmt.Sprintf("%+v %#v", k, k), "120 120") || strings.Contains(string(b), "Secret") {
		t.Fatal("key not redacted")
	}
}

func BenchmarkVerify(b *testing.B) {
	cfg := config()
	cfg.MaxBodyBytes = 4096
	verify, err := signature.New(cfg)
	if err != nil {
		b.Fatal(err)
	}
	handler := verify(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(204) }))
	body := bytes.Repeat([]byte("a"), 1024)
	req := httptest.NewRequest("POST", "/v1/orders?a=1&z=2", bytes.NewReader(body))
	req.Header.Set("Idempotency-Key", "example")
	if err := signature.Sign(req, tenant, secret('a'), now, 4096); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.SetBytes(int64(len(body)))
	for b.Loop() {
		r := req.WithContext(b.Context())
		r.Body = io.NopCloser(bytes.NewReader(body))
		if run(handler, r).Code != 204 {
			b.Fatal("verification failed")
		}
	}
}
