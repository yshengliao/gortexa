//go:build integration

package pghealth_test

import (
	"context"
	"os"
	"testing"
	"time"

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
		if pool.Stat().AcquiredConns() != 0 {
			t.Fatal("probe leaked a connection")
		}
	}
}
