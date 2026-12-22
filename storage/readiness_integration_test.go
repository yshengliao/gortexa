//go:build integration

package storage_test

import (
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yshengliao/gortexa/health"
	"github.com/yshengliao/gortexa/observability/sli"
	"github.com/yshengliao/gortexa/storage/pghealth"
)

func TestPoolReadiness(t *testing.T) {
	for _, source := range []string{"PGBOUNCER_DSN", "POSTGRES_TEST_DSN"} {
		t.Run(source, func(t *testing.T) {
			pool := fixturePool(t, source)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			probe, err := pghealth.Readiness(pool, pghealth.Options{Timeout: time.Second, RequireWriter: true, Saturation: 0.75})
			if err != nil {
				t.Fatal(err)
			}
			if got := probe(ctx); got != health.Healthy {
				t.Fatal(got)
			}
			hold := func() *pgxpool.Conn {
				t.Helper()
				conn, err := pool.Acquire(ctx)
				if err != nil {
					t.Fatal("fixture acquire failed")
				}
				return conn
			}
			registry, err := sli.New(sli.Config{Pool: pghealth.PoolStats(pool)})
			if err != nil {
				t.Fatal(err)
			}
			checkGauge := func(want string) {
				t.Helper()
				w := httptest.NewRecorder()
				registry.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
				if !strings.Contains(w.Body.String(), "gortexa_pool_acquired_connections "+want+"\n") {
					t.Fatal(w.Body.String())
				}
			}
			checkGauge("0")
			held := []*pgxpool.Conn{}
			defer func() {
				for _, conn := range held {
					conn.Release()
				}
			}()
			for range 3 {
				held = append(held, hold())
			}
			if got := probe(ctx); got != health.Degraded {
				t.Fatal(got)
			}
			held = append(held, hold())
			checkGauge("4")
			timeout, stop := context.WithTimeout(ctx, 50*time.Millisecond)
			defer stop()
			if got := probe(timeout); got != health.Unhealthy || timeout.Err() == nil {
				t.Fatal("expected bounded acquisition timeout", got)
			}
			for _, conn := range held {
				conn.Release()
			}
			held = nil
			checkGauge("0")
			if got := probe(ctx); got != health.Healthy || pool.Stat().AcquiredConns() != 0 {
				t.Fatal("probe leaked connection", got)
			}
			pool.Close()
			if got := probe(ctx); got != health.Unhealthy {
				t.Fatal("closed pool healthy")
			}
		})
	}
}

func TestReadOnlySession(t *testing.T) {
	pool := fixturePool(t, "POSTGRES_TEST_DSN")
	cfg := pool.Config()
	cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	ro, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal("read-only pool unavailable")
	}
	defer ro.Close()
	for _, requireWriter := range []bool{false, true} {
		probe, err := pghealth.Readiness(ro, pghealth.Options{Timeout: time.Second, RequireWriter: requireWriter})
		if err != nil {
			t.Fatal(err)
		}
		want := health.Healthy
		if requireWriter {
			want = health.Unhealthy
		}
		if got := probe(t.Context()); got != want {
			t.Fatal(got, want)
		}
	}
}

func TestPostgreSQLServerRole(t *testing.T) {
	pool := fixturePool(t, "POSTGRES_ROLE_TEST_DSN")
	want := os.Getenv("POSTGRES_EXPECT_ROLE")
	if want != "writer" && want != "standby" {
		t.Fatal("expected writer or standby")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var recovery bool
	if err := pool.QueryRow(ctx, "SELECT pg_is_in_recovery()").Scan(&recovery); err != nil || recovery != (want == "standby") {
		t.Fatal("incorrect role in fixture")
	}
	for _, require := range []bool{false, true} {
		probe, err := pghealth.Readiness(pool, pghealth.Options{Timeout: time.Second, RequireWriter: require})
		if err != nil {
			t.Fatal(err)
		}
		if (probe(ctx) == health.Healthy) != (want == "writer" || !require) {
			t.Fatal("unexpected probe for role", want, require)
		}
	}
}

type queryTrace struct{ started atomic.Bool }

func (tr *queryTrace) TraceQueryStart(ctx context.Context, _ *pgx.Conn, d pgx.TraceQueryStartData) context.Context {
	if strings.Contains(d.SQL, "pg_is_in_recovery()") {
		tr.started.Store(true)
	}
	return ctx
}
func (*queryTrace) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// The role acceptance script owns the disposable container and the barriers.
// Warm a single connection before pausing the server. No acquisition ping
// should obscure whether the readiness SQL itself ran into its deadline.
func TestStalledReadinessQuery(t *testing.T) {
	gate := os.Getenv("GORTEXA_PROBE_BARRIER")
	if gate == "" {
		t.Skip("use acceptance-postgres.sh")
	}
	syncWithScript := func(send, wait string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(gate, send), nil, 0600); err != nil {
			t.Fatal(err)
		}
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if _, err := os.Stat(filepath.Join(gate, wait)); err == nil {
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatalf("missing %s signal", wait)
	}
	cfg := fixturePool(t, "POSTGRES_ROLE_TEST_DSN").Config()
	cfg.MaxConns = 1
	cfg.ShouldPing = func(context.Context, pgxpool.ShouldPingParams) bool { return false }
	tr := new(queryTrace)
	cfg.ConnConfig.Tracer = tr
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal("fixture pool unavailable")
	}
	defer pool.Close()
	probe, err := pghealth.Readiness(pool, pghealth.Options{Timeout: 250 * time.Millisecond, RequireWriter: true})
	if err != nil || probe(t.Context()) != health.Healthy {
		t.Fatal("warm-up failed")
	}
	tr.started.Store(false)
	syncWithScript("ready", "paused")
	start := time.Now()
	got := probe(t.Context())
	elapsed := time.Since(start)
	syncWithScript("finished", "resumed")
	if !tr.started.Load() || got != health.Unhealthy || elapsed < 225*time.Millisecond || elapsed > 2*time.Second {
		t.Fatalf("query started=%t, status=%v, elapsed=%v", tr.started.Load(), got, elapsed)
	}
	if pool.Stat().AcquiredConns() != 0 || probe(t.Context()) != health.Healthy {
		t.Fatal("no recovery after query timeout")
	}
	t.Logf("blocked SQL cancelled in %s, pool recovered", elapsed)
}
