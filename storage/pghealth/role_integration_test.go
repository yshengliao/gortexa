//go:build integration

package pghealth_test

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yshengliao/gortexa/health"
	"github.com/yshengliao/gortexa/storage/pghealth"
	"github.com/yshengliao/gortexa/testutil/pgtest"
)

func TestPostgreSQLServerRole(t *testing.T) {
	dsn := os.Getenv("POSTGRES_ROLE_TEST_DSN")
	if dsn == "" {
		t.Skip("use acceptance-postgres.sh")
	}
	role := os.Getenv("POSTGRES_EXPECT_ROLE")
	if role != "writer" && role != "standby" {
		t.Fatal("invalid role")
	}
	for _, readOnly := range []bool{false, true} {
		cfg, err := pgxpool.ParseConfig(dsn)
		if err != nil || pgtest.Guard(cfg, "gortexa", "postgres", 18) != nil {
			t.Fatal("invalid fixture")
		}
		if readOnly {
			cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
		}
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal("fixture unavailable")
		}
		defer pool.Close()
		check, err := pghealth.ReplicaReadiness(pool, pghealth.Options{Timeout: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		want := health.Unhealthy
		if role == "standby" {
			want = health.Healthy
		}
		if got := check(ctx); got != want {
			t.Errorf("server=%s readOnly=%t got=%v want=%v", role, readOnly, got, want)
		}
		verifySnapshot(t, ctx, pool, role)
		if pool.Stat().AcquiredConns() != 0 {
			t.Fatal("probe leaked a connection")
		}
	}
}

func verifySnapshot(t *testing.T, ctx context.Context, pool *pgxpool.Pool, role string) {
	t.Helper()
	want := pghealth.Unknown
	if role == "standby" {
		switch os.Getenv("POSTGRES_EXPECT_MARKER") {
		case "behind":
			want = pghealth.Behind
		case "visible":
			want = pghealth.CaughtUp
		case "":
			return
		default:
			t.Fatal("invalid marker fixture")
		}
	}
	var pid, value int
	state, err := pghealth.ReadReplica(ctx, pool, time.Second, func(ctx context.Context, q pghealth.Querier) (pghealth.Freshness, error) {
		var seen bool
		err := q.QueryRow(ctx, "SELECT pg_backend_pid(), EXISTS (SELECT FROM proof WHERE marker=$1)", "batch-1").Scan(&pid, &seen)
		if err != nil {
			return pghealth.Unknown, err
		}
		if !seen {
			return pghealth.Behind, nil
		}
		return pghealth.CaughtUp, nil
	}, func(ctx context.Context, tx pgx.Tx) error {
		if want != pghealth.CaughtUp {
			t.Fatal("admitted premature read")
		}
		return tx.QueryRow(ctx, "SELECT value FROM proof WHERE marker=$1 AND pg_backend_pid()=$2 AND current_setting('transaction_isolation')='repeatable read'", "batch-1", pid).Scan(&value)
	})
	if state != want || (want == pghealth.CaughtUp && (err != nil || value != 42)) || (want != pghealth.CaughtUp && !errors.Is(err, pghealth.ErrNotFresh)) {
		t.Fatalf("snapshot %v value %d error %v", state, value, err)
	}
}
