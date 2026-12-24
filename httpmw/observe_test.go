package httpmw_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/baggage"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"github.com/yshengliao/gortexa/httpmw"
)

func TestHTTPObservation(t *testing.T) {
	old := otel.GetTracerProvider()
	rec := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(rec))
	otel.SetTracerProvider(tp)
	t.Cleanup(func() { otel.SetTracerProvider(old); _ = tp.Shutdown(context.Background()) })
	var out bytes.Buffer
	log := slog.New(slog.NewJSONHandler(&out, nil))
	for i, fail := range []bool{false, true} {
		out.Reset()
		api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Get("token") != "private-query" || r.Header.Get("Authorization") != "private-token" || !strings.Contains(r.RequestURI, "private-path") {
				t.Error("application request was redacted")
			}
			if id, ok := httpmw.RequestIDFrom(r.Context()); !ok || id != "id-1" {
				t.Error("missing request ID")
			}
			if baggage.FromContext(r.Context()).Len() != 0 {
				t.Error("accepted remote baggage")
			}
			if !trace.SpanFromContext(r.Context()).IsRecording() {
				t.Error("no server span")
			}
			if fail {
				w.Header().Set("Set-Cookie", "private-cookie")
				panic("private-panic")
			}
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, "ok")
		})
		h := httpmw.RequestID(httpmw.Tracing(httpmw.AccessLog(log)(httpmw.Recover(log)(api))))
		req := httptest.NewRequest("GET", "/private-path?token=private-query", nil)
		req.Header.Set("X-Request-ID", "id-1")
		req.Header.Set("Authorization", "private-token")
		req.Header.Set("Baggage", "user=private-baggage")
		req.Header.Set("Traceparent", "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		want := 201
		if fail {
			want = 500
		}
		if w.Code != want || w.Header().Get("X-Request-ID") != "id-1" || w.Header().Get("Set-Cookie") != "" {
			t.Errorf("response %v %v", w.Code, w.Header())
		}
		if fail && w.Body.Len() != 0 {
			t.Error("unexpected panic body")
		}
		if !strings.Contains(out.String(), fmt.Sprintf(`"status":%d`, want)) || !strings.Contains(out.String(), `"request_id":"id-1"`) || !strings.Contains(out.String(), `"trace_id":"4bf92f3577b34da6a3ce929d0e0e4736"`) {
			t.Errorf("access log %s", out.String())
		}
		spans := rec.Ended()
		if len(spans) != i+1 || spans[i].SpanKind() != trace.SpanKindServer {
			t.Fatal("expected one server span per request")
		}
		if fail && spans[i].Status().Code != codes.Error {
			t.Error("500 not recorded")
		}
		if strings.Contains(out.String()+fmt.Sprint(spans[i].Attributes(), spans[i].Events(), spans[i].Name()), "private-") {
			t.Error("sensitive data escaped")
		}
	}
}

func TestRequestIDReplacesAmbiguousValues(t *testing.T) {
	for _, ids := range [][]string{nil, {"first", "second"}, {"bad id"}, {strings.Repeat("x", 129)}} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest("GET", "/", nil)
		for _, id := range ids {
			r.Header.Add("X-Request-ID", id)
		}
		httpmw.RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id, ok := httpmw.RequestIDFrom(r.Context())
			if !ok || len(id) != 32 || id != w.Header().Get("X-Request-ID") {
				t.Errorf("unexpected generated id %q", id)
			}
		})).ServeHTTP(w, r)
	}
}

func TestRecoverDoesNotRewriteCommittedResponses(t *testing.T) {
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	for _, kind := range []string{"flush", "header", "body", "abort"} {
		t.Run(kind, func(t *testing.T) {
			w := httptest.NewRecorder()
			h := httpmw.Recover(log)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch kind {
				case "flush":
					if err := http.NewResponseController(w).Flush(); err != nil {
						t.Fatal(err)
					}
				case "header":
					w.WriteHeader(202)
				case "body":
					_, _ = io.WriteString(w, "partial")
				case "abort":
					panic(http.ErrAbortHandler)
				}
				panic("private-panic")
			}))
			defer func() {
				if recover() != http.ErrAbortHandler {
					t.Error("expected net/http abort")
				}
				if w.Code == 500 || strings.Contains(w.Body.String(), "private") {
					t.Error("rewrote response")
				}
			}()
			h.ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
		})
	}
}

func TestTracingPreservesMultipartCleanup(t *testing.T) {
	for _, wrap := range []func(http.Handler) http.Handler{httpmw.Tracing, func(h http.Handler) http.Handler { return httpmw.RequestID(httpmw.Tracing(h)) }} {
		var body bytes.Buffer
		writer := multipart.NewWriter(&body)
		part, err := writer.CreateFormFile("pic", "example")
		if err != nil {
			t.Fatal(err)
		}
		if _, err = part.Write([]byte("demo")); err != nil {
			t.Fatal(err)
		}
		if err = writer.Close(); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodPost, "/upload", &body)
		req.Header.Set("Content-Type", writer.FormDataContentType())
		var parsed *multipart.Form
		wrap(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			if err := r.ParseMultipartForm(0); err != nil {
				t.Fatal(err)
			}
			parsed = r.MultipartForm
			t.Cleanup(func() { _ = parsed.RemoveAll() })
		})).ServeHTTP(httptest.NewRecorder(), req)
		if parsed == nil || req.MultipartForm != parsed {
			t.Error("original request cannot clean up the uploaded file")
		}
	}
}
