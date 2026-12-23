//go:build integration

package pgtest_test

import (
	"context"
	"errors"
	"os"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yshengliao/gortexa/testutil/pgtest"
)

func TestClusterAndSchema(t *testing.T) {
	dsn, id := os.Getenv("POSTGRES_TEST_DSN"), os.Getenv("POSTGRES_TEST_SYSTEM_ID")
	if id == "" {
		if os.Getenv("GITHUB_ACTIONS") == "true" {
			t.Fatal("expected POSTGRES_TEST_SYSTEM_ID from the isolated PostgreSQL launcher")
		}
		t.Skip("set POSTGRES_TEST_SYSTEM_ID and POSTGRES_TEST_PORT from the disposable PostgreSQL launcher")
	}
	port, err := strconv.ParseUint(os.Getenv("POSTGRES_TEST_PORT"), 10, 16)
	if dsn == "" || err != nil || port == 0 {
		t.Fatal("missing fixture coordinates")
	}
	target := pgtest.Target{Database: "gortexa", User: "postgres", Major: 18, Port: uint16(port), SystemID: id}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	var setups atomic.Int32
	open := func(want pgtest.Target, readOnly bool) *pgxpool.Pool {
		t.Helper()
		cfg, err := pgxpool.ParseConfig(dsn)
		if err != nil {
			t.Fatal("invalid fixture")
		}
		cfg.MaxConns = 2
		cfg.AfterConnect = func(context.Context, *pgx.Conn) error { setups.Add(1); return nil }
		if readOnly {
			cfg.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
		}
		if err := pgtest.GuardCluster(cfg, want); err != nil {
			t.Fatal(err)
		}
		pool, err := pgxpool.NewWithConfig(ctx, cfg)
		if err != nil {
			t.Fatal("fixture unavailable")
		}
		t.Cleanup(pool.Close)
		return pool
	}
	wrong := target
	wrong.SystemID = "1"
	if open(wrong, false).Ping(ctx) == nil || open(target, true).Ping(ctx) == nil || setups.Load() != 0 {
		t.Fatal("wrong cluster or read-only session reached setup")
	}
	pool := open(target, false)
	c, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal("fixture acquisition failed")
	}
	defer c.Release()
	if pool.Ping(ctx) != nil || setups.Load() != 2 {
		t.Fatal("second connection not verified")
	}
	if err := pgtest.WithSchema(ctx, pool, wrong, func(pgx.Tx, string) error { t.Fatal("wrong cluster reached callback"); return nil }); err == nil {
		t.Fatal("wrong target accepted")
	}
	failure := errors.New("fixture failure")
	var previous string
	for _, want := range []error{nil, failure} {
		var name string
		err := pgtest.WithSchema(ctx, pool, target, func(tx pgx.Tx, schema string) error {
			name = schema
			var current string
			if err := tx.QueryRow(ctx, "SELECT current_schema()").Scan(&current); err != nil || current != name || current == previous {
				t.Fatal("unexpected schema")
			}
			if _, err := tx.Exec(ctx, "CREATE TABLE marker(id integer)"); err != nil {
				return err
			}
			return want
		})
		if err != want || name == "" {
			t.Fatalf("got %v, want %v", err, want)
		}
		var gone bool
		if err := pool.QueryRow(ctx, "SELECT pg_catalog.to_regnamespace($1) IS NULL", name).Scan(&gone); err != nil || !gone {
			t.Fatal("schema survived rollback")
		}
		previous = name
	}
}
