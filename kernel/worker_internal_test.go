package kernel

import (
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yshengliao/gortexa/health"
)

func TestRequiredWorkerOnlyAffectsReadiness(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		app, err := New(WithLogger(quiet()), WithoutInterceptors())
		if err != nil {
			t.Fatal(err)
		}
		var workers health.Workers
		w, err := workers.Register("sweeper", true, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		app.Health().Register("workers", workers.Readiness)
		handler := app.handler()
		check := func(ready int) {
			t.Helper()
			for path, want := range map[string]int{"/readyz": ready, "/healthz": 200} {
				rec := httptest.NewRecorder()
				handler.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
				if rec.Code != want {
					t.Errorf("%s: %d, want %d", path, rec.Code, want)
				}
			}
		}
		check(503)
		w.Beat()
		// Readiness probes share a one-second cache across clients.
		check(503)
		time.Sleep(time.Second)
		check(200)
		time.Sleep(time.Minute)
		check(503)
		w.Beat()
		time.Sleep(time.Second)
		check(200)
		w.Stop()
		check(200)
		time.Sleep(time.Second)
		check(503)
	})
}
