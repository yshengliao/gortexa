package httpcompat_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"github.com/yshengliao/gortexa/apperr"
	"github.com/yshengliao/gortexa/httpcompat"
	"github.com/yshengliao/gortexa/httpmw"
)

func TestErrorEnvelope(t *testing.T) {
	envelope := func(b apperr.ErrorBody) any {
		if strings.Contains(b.Message, "secret") {
			t.Fatal("raw error exposed to envelope")
		}
		return map[string]any{"failure": b}
	}
	mux := httpcompat.NewServeMuxWithErrorEnvelope(apperr.Default, envelope)
	internal := apperr.Wrap(apperr.CatInternal, "secret message", errors.New("secret cause"))
	if err := mux.HandlePath("GET", "/test", func(w http.ResponseWriter, r *http.Request, _ map[string]string) {
		runtime.HTTPError(r.Context(), mux, &runtime.JSONPb{}, w, r, internal)
	}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		method, path string
		status       int
		code         string
	}{
		{"GET", "/test", 500, "internal"}, {"POST", "/test", 405, "method_not_allowed"}, {"GET", "/missing", 404, "not_found"},
	} {
		r := httptest.NewRequest(tc.method, tc.path, nil)
		r.Header.Set("X-Request-ID", "safe-id")
		w := httptest.NewRecorder()
		mux.ServeHTTP(w, r)
		body := w.Body.String()
		if w.Code != tc.status || !strings.Contains(body, `"failure":{"code":"`+tc.code+`"`) || strings.Contains(body, "secret") || !strings.Contains(body, `"request_id":"safe-id"`) || w.Header().Get("X-Request-ID") != "safe-id" {
			t.Fatalf("%s %s: %d %s", tc.method, tc.path, w.Code, body)
		}
	}
	w := httptest.NewRecorder()
	httpmw.RequestID(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpcompat.WriteError(w, r, apperr.Default, apperr.Wrap(apperr.CatInvalidArgument, "bad input", errors.New("secret cause")), envelope)
	})).ServeHTTP(w, httptest.NewRequest("GET", "/", nil))
	id := w.Header().Get("X-Request-ID")
	if w.Code != 400 || id == "" || !strings.Contains(w.Body.String(), id) || !strings.Contains(w.Body.String(), "bad input") || strings.Contains(w.Body.String(), "secret") {
		t.Fatalf("plain HTTP %d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	httpcompat.WriteError(w, httptest.NewRequest("GET", "/", nil), apperr.Default, internal, func(apperr.ErrorBody) any { return make(chan int) })
	if w.Code != 500 || w.Body.String() != `{"code":"internal","message":"internal error"}` {
		t.Fatalf("fallback %d %s", w.Code, w.Body)
	}
}
