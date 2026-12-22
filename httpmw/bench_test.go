package httpmw_test

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/yshengliao/gortexa/httpmw"
)

func BenchmarkHTTPMiddleware(b *testing.B) {
	log := slog.New(slog.NewJSONHandler(io.Discard, nil))
	end := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	handler := httpmw.RequestID(httpmw.Tracing(httpmw.AccessLog(log)(httpmw.Recover(log)(end))))
	req := httptest.NewRequest(http.MethodGet, "/items/1", nil)
	req.Header.Set("X-Request-ID", "benchmark-request")
	b.ReportAllocs()
	for b.Loop() {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, req)
		if w.Code != http.StatusNoContent || w.Header().Get("X-Request-ID") != "benchmark-request" {
			b.Fatal("unexpected response")
		}
	}
}
