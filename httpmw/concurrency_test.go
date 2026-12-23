package httpmw_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yshengliao/gortexa/httpmw"
)

func TestIngress(t *testing.T) {
	if _, err := httpmw.ConcurrencyLimit(0); err == nil {
		t.Fatal("zero limit")
	}
	wrap, err := httpmw.ConcurrencyLimit(1)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("POST", "/", nil)
	r.Header.Set("X-Request-ID", "external")
	r.Header.Set("Idempotency-Key", "order-1")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started, stop, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-stop:
		default:
			close(stop)
		}
	}()
	go func() {
		defer close(done)
		wrap(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { close(started); <-stop })).ServeHTTP(httptest.NewRecorder(), r.WithContext(ctx))
	}()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not start")
	}
	cancel()
	w := httptest.NewRecorder()
	wrap(http.NotFoundHandler()).ServeHTTP(w, r)
	if w.Code != 503 {
		t.Fatal("slot released before handler exit")
	}
	close(stop)
	<-done
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := httpmw.FreshRequestID(httpmw.RecoverJSON(log)(wrap(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := httpmw.RequestIDFrom(r.Context())
		if !ok || id == "external" || id != r.Header.Get("X-Request-ID") || r.Header.Get("Idempotency-Key") != "order-1" {
			t.Fatal("identity")
		}
		w.Header().Set("Set-Cookie", "private")
		panic("private")
	}))))
	for range 2 {
		w = httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != 500 || !json.Valid(w.Body.Bytes()) || w.Header().Get("Set-Cookie") != "" || strings.Contains(w.Body.String(), "private") || !strings.Contains(w.Body.String(), w.Header().Get("X-Request-ID")) {
			t.Fatal(w.Code)
		}
	}
	if r.Header.Get("X-Request-ID") != "external" {
		t.Fatal("mutated caller header")
	}
}

func TestRecoverJSONCommitted(t *testing.T) {
	w := httptest.NewRecorder()
	defer func() {
		if recover() != http.ErrAbortHandler || w.Body.String() != "sent" {
			t.Fatal("response was not aborted")
		}
	}()
	httpmw.RecoverJSON(slog.New(slog.NewTextHandler(io.Discard, nil)))(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "sent")
		panic("private")
	})).ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
}

func BenchmarkConcurrencyLimit(b *testing.B) {
	wrap, err := httpmw.ConcurrencyLimit(4)
	if err != nil {
		b.Fatal(err)
	}
	end := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/", nil)
	for name, h := range map[string]http.Handler{"off": end, "on": wrap(end)} {
		b.Run(name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				h.ServeHTTP(w, r)
			}
		})
	}
}

func TestCustomRecovery(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, mode := range []string{"valid", "panic", "invalid", "oversize", "committed"} {
		t.Run(mode, func(t *testing.T) {
			called := false
			w := httptest.NewRecorder()
			h := httpmw.FreshRequestID(httpmw.RecoverWithJSON(log, func(id string) []byte {
				called = true
				if id == "" || id != w.Header().Get("X-Request-ID") {
					t.Fatal("request id")
				}
				switch mode {
				case "panic":
					panic("private")
				case "invalid":
					return []byte("private")
				case "oversize":
					return []byte(strings.Repeat(" ", 65536) + "{}")
				}
				return []byte(`{"public":"unavailable"}`)
			})(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Set-Cookie", "private")
				if mode == "committed" {
					w.WriteHeader(204)
				}
				panic("private")
			})))
			if mode == "committed" {
				defer func() {
					if recover() != http.ErrAbortHandler || called || w.Code != 204 {
						t.Fatal("committed response")
					}
				}()
			}
			h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
			if !called || w.Code != 500 || !json.Valid(w.Body.Bytes()) || w.Header().Get("Set-Cookie") != "" || strings.Contains(w.Body.String(), "private") || (mode == "valid") != strings.Contains(w.Body.String(), `"public"`) {
				t.Fatal("invalid recovery")
			}
		})
	}
}
