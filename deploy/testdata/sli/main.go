// This fixture feeds real exposition data to promtool in test-monitoring.
package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"time"

	"github.com/yshengliao/gortexa/health"
	"github.com/yshengliao/gortexa/observability/sli"
)

func main() {
	var workers health.Workers
	worker, err := workers.Register("relay", true, time.Second)
	if err != nil {
		panic(err)
	}
	worker.Beat()
	r, err := sli.New(sli.Config{
		Routes: []string{"GET /items/{id}"}, Workers: &workers,
		Pool:   func() (int32, int32) { return 2, 4 },
		Outbox: func() (int64, int64) { return 10, 1 },
	})
	if err != nil {
		panic(err)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /items/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	h := r.Middleware(mux)
	for _, s := range []string{"/items/1", "/missing"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", s, nil))
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	if _, err := io.Copy(os.Stdout, w.Body); err != nil {
		panic(err)
	}
}
