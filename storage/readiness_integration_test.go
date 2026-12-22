//go:build integration

package storage_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yshengliao/gortexa/health"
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
			timeout, stop := context.WithTimeout(ctx, 50*time.Millisecond)
			defer stop()
			if got := probe(timeout); got != health.Unhealthy || timeout.Err() == nil {
				t.Fatal("expected bounded acquisition timeout", got)
			}
			for _, conn := range held {
				conn.Release()
			}
			held = nil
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
