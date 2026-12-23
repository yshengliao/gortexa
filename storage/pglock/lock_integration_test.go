//go:build integration

package pglock_test

import (
	"context"
	"errors"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yshengliao/gortexa/storage/pglock"
	"github.com/yshengliao/gortexa/testutil/pgtest"
)

func TestLockTx(t *testing.T) {
	id := os.Getenv("POSTGRES_TEST_SYSTEM_ID")
	if id == "" {
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			t.Fatal("expected POSTGRES_TEST_SYSTEM_ID from the isolated PostgreSQL launcher")
		}
		t.Skip("use isolated PostgreSQL launcher")
	}
	port, err := strconv.ParseUint(os.Getenv("POSTGRES_TEST_PORT"), 10, 16)
	if err != nil || os.Getenv("POSTGRES_TEST_DSN") == "" {
		t.Fatal("missing fixture coordinates")
	}
	cfg, err := pgxpool.ParseConfig(os.Getenv("POSTGRES_TEST_DSN"))
	if err != nil {
		t.Fatal("invalid fixture")
	}
	target := pgtest.Target{Database: "gortexa", User: "postgres", Major: 18, Port: uint16(port), SystemID: id}
	if err := pgtest.GuardCluster(cfg, target); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal("fixture unavailable")
	}
	defer pool.Close()
	begin := func() pgx.Tx {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal("begin transaction failed")
		}
		return tx
	}
	holder := begin()
	defer func() { _ = holder.Rollback(ctx) }()
	key := -time.Now().UnixNano()
	if err := pglock.LockTx(ctx, holder, key, 0); err == nil {
		t.Fatal("zero wait accepted")
	}
	if err := pglock.LockTx(ctx, holder, key, time.Second); err != nil {
		t.Fatal(err)
	}
	rival := begin()
	defer func() { _ = rival.Rollback(ctx) }()
	var acquired bool
	if err := rival.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock($1::bigint)", key).Scan(&acquired); err != nil || acquired {
		t.Fatal("did not contend on the supplied bigint")
	}
	start := time.Now()
	err = pglock.LockTx(ctx, rival, key, 80*time.Millisecond)
	if !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > 2*time.Second {
		t.Fatalf("bounded wait: %v", err)
	}
	if err := holder.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	next := begin()
	defer func() { _ = next.Rollback(ctx) }()
	if err := pglock.LockTx(ctx, next, key, time.Second); err != nil {
		t.Fatal("rollback did not release lock", err)
	}
}
