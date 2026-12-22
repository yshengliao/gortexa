// Package sli exposes bounded, instance-local Prometheus metrics for plain HTTP.
package sli

import (
	"bytes"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/felixge/httpsnoop"
	"github.com/yshengliao/gortexa/health"
)

// Config lists trusted ServeMux patterns, including any method prefix.
// Gauge functions must return concurrency-safe snapshots without doing I/O.
type Config struct {
	Routes  []string
	Pool    func() (acquired, capacity int32)
	Workers *health.Workers
	Outbox  func() (pending, parked int64)
}

var methods = [...]string{"GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "CONNECT", "OPTIONS", "TRACE", "OTHER"}
var classes = [...]string{"other", "1xx", "2xx", "3xx", "4xx", "5xx"}
var bounds = [...]time.Duration{5 * time.Millisecond, 25 * time.Millisecond, 100 * time.Millisecond, 250 * time.Millisecond, time.Second, 5 * time.Second}

type series struct {
	bins  [len(bounds) + 1]atomic.Uint64
	nanos atomic.Uint64
}

type route struct {
	label string
	data  [len(methods)][len(classes)]series
}

// Registry is both a middleware factory and a scrape handler. Each instance
// owns its own counters. Register all worker names before calling New.
type Registry struct {
	cfg     Config
	routes  map[string]*route
	order   []*route
	workers []string
}

func valid(s string) bool {
	return len(s) > 0 && len(s) <= 256 && utf8.ValidString(s) && !strings.ContainsAny(s, "\x00\r\n")
}

// New accepts at most 128 routes and 128 workers. Unlisted patterns, including
// unmatched requests, share one label. Raw URLs never enter the registry.
func New(cfg Config) (*Registry, error) {
	if len(cfg.Routes) > 128 {
		return nil, errors.New("sli: too many routes")
	}
	r := &Registry{cfg: cfg, routes: make(map[string]*route)}
	r.cfg.Routes = nil
	for _, name := range cfg.Routes {
		if !valid(name) || name == "unmatched" || r.routes[name] != nil {
			return nil, errors.New("sli: invalid or duplicate pattern")
		}
		v := &route{label: escape(name)}
		r.routes[name] = v
		r.order = append(r.order, v)
	}
	r.order = append(r.order, &route{label: "unmatched"})
	if cfg.Workers != nil {
		for name := range cfg.Workers.Snapshot() {
			if !valid(name) || len(r.workers) >= 128 {
				return nil, errors.New("sli: invalid or excessive worker names")
			}
			r.workers = append(r.workers, name)
		}
		slices.Sort(r.workers)
	}
	return r, nil
}

func escape(s string) string {
	return strings.NewReplacer("\\", "\\\\", "\"", "\\\"").Replace(s)
}

// Middleware wraps the mux directly, inside any middleware that copies the
// request. Put panic recovery inside this handler to record the returned 500.
func (r *Registry) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		method := slices.Index(methods[:], req.Method)
		if method < 0 {
			method = len(methods) - 1
		}
		m := httpsnoop.CaptureMetrics(next, w, req)
		v := r.routes[req.Pattern]
		if v == nil {
			v = r.order[len(r.order)-1]
		}
		class := m.Code / 100
		if class < 1 || class > 5 {
			class = 0
		}
		s := &v.data[method][class]
		i, _ := slices.BinarySearch(bounds[:], m.Duration)
		s.nanos.Add(uint64(m.Duration))
		s.bins[i].Add(1)
	})
}

func (r *Registry) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	var counts, hist bytes.Buffer
	counts.WriteString("# HELP gortexa_http_requests_total HTTP requests completed.\n# TYPE gortexa_http_requests_total counter\n")
	hist.WriteString("# HELP gortexa_http_request_duration_seconds HTTP request duration in seconds.\n# TYPE gortexa_http_request_duration_seconds histogram\n")
	for _, v := range r.order {
		for i, method := range methods {
			for j, class := range classes {
				s := &v.data[i][j]
				var total uint64
				var cumulative [len(bounds) + 1]uint64
				for k := range s.bins {
					total += s.bins[k].Load()
					cumulative[k] = total
				}
				if total == 0 {
					continue
				}
				labels := fmt.Sprintf(`method="%s",route="%s",status_class="%s"`, method, v.label, class)
				fmt.Fprintf(&counts, "gortexa_http_requests_total{%s} %d\n", labels, total)
				for k, count := range cumulative {
					le := "+Inf"
					if k < len(bounds) {
						le = strconv.FormatFloat(bounds[k].Seconds(), 'f', -1, 64)
					}
					fmt.Fprintf(&hist, "gortexa_http_request_duration_seconds_bucket{%s,le=\"%s\"} %d\n", labels, le, count)
				}
				fmt.Fprintf(&hist, "gortexa_http_request_duration_seconds_sum{%s} %g\ngortexa_http_request_duration_seconds_count{%s} %d\n", labels, float64(s.nanos.Load())/1e9, labels, total)
			}
		}
	}
	counts.Write(hist.Bytes())
	r.gauges(&counts)
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = w.Write(counts.Bytes())
}

func (r *Registry) gauges(b *bytes.Buffer) {
	gauge := func(name, help string, n int64) {
		fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s gauge\n%s %d\n", name, help, name, name, n)
	}
	if r.cfg.Pool != nil {
		used, max := r.cfg.Pool()
		gauge("gortexa_pool_acquired_connections", "Connections in use.", int64(used))
		gauge("gortexa_pool_max_connections", "Maximum pool connections.", int64(max))
	}
	if r.cfg.Outbox != nil {
		pending, parked := r.cfg.Outbox()
		gauge("gortexa_outbox_pending_messages", "Pending outbox messages.", pending)
		gauge("gortexa_outbox_parked_messages", "Parked outbox messages.", parked)
	}
	if len(r.workers) == 0 {
		return
	}
	workers := r.cfg.Workers.Snapshot()
	for _, metric := range []struct {
		name, help string
		value      func(health.WorkerStatus) float64
	}{
		{"gortexa_worker_healthy", "Worker has a recent success and is running.", func(s health.WorkerStatus) float64 {
			if s.Healthy {
				return 1
			}
			return 0
		}},
		{"gortexa_worker_heartbeat_age_seconds", "Time since last success.", func(s health.WorkerStatus) float64 { return s.Age.Seconds() }},
		{"gortexa_worker_lag_seconds", "Time overdue beyond the heartbeat budget.", func(s health.WorkerStatus) float64 { return max(0, s.Age-s.MaxAge).Seconds() }},
	} {
		fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s gauge\n", metric.name, metric.help, metric.name)
		for _, id := range r.workers {
			s := workers[id]
			if s.LastSuccess.IsZero() && metric.name != "gortexa_worker_healthy" {
				continue
			}
			fmt.Fprintf(b, "%s{worker=\"%s\"} %g\n", metric.name, escape(id), metric.value(s))
		}
	}
}
