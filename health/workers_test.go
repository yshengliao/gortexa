package health_test

import (
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yshengliao/gortexa/health"
)

func TestWorkerThreshold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var workers health.Workers
		registry := health.NewRegistry()
		registry.Register("workers", workers.Readiness)
		check := func(want health.State) {
			t.Helper()
			if state, ok := registry.State(t.Context(), "workers"); !ok || state != want {
				t.Fatalf("got %v, want %v", state, want)
			}
		}
		optional, err := workers.Register("archive", false, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		optional.Beat()
		optional.Stop()
		check(health.Healthy)
		req, err := workers.Register("sweep", true, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		check(health.Unhealthy)
		req.Beat()
		time.Sleep(time.Second)
		check(health.Healthy)
		time.Sleep(time.Nanosecond)
		check(health.Unhealthy)
		snap := workers.Snapshot()
		if !snap["archive"].Stopped || snap["sweep"].Age != time.Second+time.Nanosecond || snap["sweep"].Healthy {
			t.Fatal(snap)
		}
		req.Beat()
		check(health.Healthy)
		req.Stop()
		req.Beat()
		check(health.Unhealthy)
		if _, err := workers.Register("sweep", false, time.Second); err == nil {
			t.Fatal("duplicate registration")
		}
	})
}

func TestWorkerConcurrentObservation(t *testing.T) {
	var workers health.Workers
	worker, err := workers.Register("dispatch", true, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 100 {
				worker.Beat()
				workers.Snapshot()
				workers.Readiness(t.Context())
			}
		})
	}
	worker.Stop()
	wg.Wait()
	if workers.Readiness(t.Context()) != health.Unhealthy {
		t.Fatal("stopped worker recovered")
	}
}
