package sli_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yshengliao/gortexa/health"
	"github.com/yshengliao/gortexa/observability/sli"
)

func registry(t testing.TB, c sli.Config) *sli.Registry {
	t.Helper()
	r, err := sli.New(c)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func scrape(r *sli.Registry) string {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	return w.Body.String()
}

func TestBoundedHTTP(t *testing.T) {
	const pattern = "GET /items/{id}"
	a := registry(t, sli.Config{Routes: []string{pattern}})
	b := registry(t, sli.Config{Routes: []string{pattern}})
	mux := http.NewServeMux()
	mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(201)
	})
	h := a.Middleware(mux)
	var group sync.WaitGroup
	for i := range 20 {
		group.Go(func() {
			for j := range 50 {
				req := httptest.NewRequest("GET", fmt.Sprintf("/items/private-%d-%d?q=secret", i, j), nil)
				h.ServeHTTP(httptest.NewRecorder(), req)
				req = httptest.NewRequest("UNKNOWN"+fmt.Sprint(j), "/private", nil)
				h.ServeHTTP(httptest.NewRecorder(), req)
				if j%20 == 0 {
					scrape(a)
				}
			}
		})
	}
	group.Wait()
	got := scrape(a)
	if strings.Contains(got, "private") || strings.Contains(got, "secret") || strings.Contains(got, "UNKNOWN") ||
		strings.Count(got, "gortexa_http_requests_total{") != 2 || strings.Count(got, "} 1000\n") < 6 ||
		strings.Contains(scrape(b), "gortexa_http_requests_total{") {
		t.Fatal(got)
	}
	for _, labels := range []string{`method="GET",route="GET /items/{id}",status_class="2xx"`, `method="OTHER",route="unmatched",status_class="4xx"`} {
		for _, line := range []string{"gortexa_http_requests_total{" + labels + "} 1000\n", "gortexa_http_request_duration_seconds_count{" + labels + "} 1000\n", "gortexa_http_request_duration_seconds_bucket{" + labels + `,le="+Inf"} 1000` + "\n"} {
			if !strings.Contains(got, line) {
				t.Errorf("missing %q", line)
			}
		}
	}
}

func TestGaugeChanges(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var workers health.Workers
		w, err := workers.Register("relay", true, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		var parked int64
		r := registry(t, sli.Config{Workers: &workers, Outbox: func() (int64, int64) { return 8 - parked, parked }})
		if strings.Contains(scrape(r), "gortexa_worker_heartbeat_age_seconds{") {
			t.Fatal("uninitialised heartbeat")
		}
		w.Beat()
		if !strings.Contains(scrape(r), `gortexa_worker_healthy{worker="relay"} 1`) {
			t.Fatal("missing heartbeat")
		}
		parked = 3
		time.Sleep(3 * time.Second)
		got := scrape(r)
		for _, line := range []string{`gortexa_worker_healthy{worker="relay"} 0`, `gortexa_worker_heartbeat_age_seconds{worker="relay"} 3`, `gortexa_worker_lag_seconds{worker="relay"} 2`, "gortexa_outbox_pending_messages 5", "gortexa_outbox_parked_messages 3"} {
			if !strings.Contains(got, line) {
				t.Error(line)
			}
		}
	})
}

func TestInvalidLabels(t *testing.T) {
	for _, names := range [][]string{{""}, {"a", "a"}, {"unmatched"}, {"x\ny"}, {strings.Repeat("a", 257)}, make([]string, 129)} {
		if _, err := sli.New(sli.Config{Routes: names}); err == nil {
			t.Fatal("accepted invalid labels")
		}
	}
}

func BenchmarkSLI(b *testing.B) {
	r := registry(b, sli.Config{Routes: []string{"/orders/{id}"}})
	mux := http.NewServeMux()
	mux.HandleFunc("/orders/{id}", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(204) })
	for _, tc := range []struct {
		name string
		h    http.Handler
	}{{"plain", mux}, {"instrumented", r.Middleware(mux)}} {
		b.Run(tc.name, func(b *testing.B) {
			req := httptest.NewRequest("GET", "/orders/123", nil)
			b.ReportAllocs()
			for b.Loop() {
				tc.h.ServeHTTP(httptest.NewRecorder(), req)
			}
		})
	}
}

func TestFailureReasons(t *testing.T) {
	for _, names := range [][]string{nil, {"bad\nlabel"}, {"other"}, {"x", "x"}, make([]string, 33)} {
		if _, err := sli.NewWithFailureReasons(sli.Config{}, names...); err == nil {
			t.Fatal("invalid reason list accepted")
		}
	}
	labels := []string{"replay", "unavailable"}
	r, err := sli.NewWithFailureReasons(sli.Config{}, labels...)
	if err != nil {
		t.Fatal(err)
	}
	labels[0] = "private"
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Go(func() {
			r.RecordFailure("replay")
			r.RecordFailure(fmt.Sprint("private", i))
			_ = scrape(r)
		})
	}
	wg.Wait()
	out := scrape(r)
	for _, reason := range []string{"replay", "other"} {
		if !strings.Contains(out, "gortexa_http_failures_total{reason=\""+reason+"\"} 50\n") {
			t.Fatal(out)
		}
	}
	if strings.Contains(out, "private") {
		t.Fatal("untrusted label")
	}
	plain := registry(t, sli.Config{})
	plain.RecordFailure("replay")
	if strings.Contains(scrape(plain), "gortexa_http_failures_total") {
		t.Fatal("unexpected metric")
	}
}
