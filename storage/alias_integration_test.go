//go:build integration

package storage_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yshengliao/gortexa/storage"
	"github.com/yshengliao/gortexa/storage/outbox"
)

// Simple, updatable views adapt physical column names and restrict the
// work queue without accepting arbitrary SQL fragments in framework options.
func TestQueueViews(t *testing.T) {
	pool := fixturePool(t, "POSTGRES_TEST_DSN")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	schema := fmt.Sprintf("queue_test_%d", time.Now().UnixNano())
	exec := func(q string) {
		t.Helper()
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	exec("CREATE SCHEMA " + schema)
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		if _, err := pool.Exec(cleanup, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Error("cleanup failed")
		}
	}()
	exec("CREATE TABLE " + schema + `.work(ticket text PRIMARY KEY, owner text NOT NULL, phase text NOT NULL CHECK(phase IN ('pending','settled')), revision bigint NOT NULL DEFAULT 0, due timestamptz NOT NULL DEFAULT clock_timestamp(),expires timestamptz)`)
	exec("INSERT INTO " + schema + ".work(ticket,owner,phase) VALUES('foreign','other','pending'),('mine','worker','pending')")
	exec("CREATE VIEW " + schema + ".jobs AS SELECT ticket AS id,phase AS status,revision AS version,due AS due_at,expires AS lease_until FROM " + schema + ".work WHERE owner='worker' WITH CHECK OPTION")
	jobs, err := storage.NewLeaseStore(pool, pgx.Identifier{schema, "jobs"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	l, ok, err := jobs.ClaimDue(ctx)
	if err != nil || !ok || l.ID != "mine" {
		t.Fatal("scope", err)
	}
	exec("UPDATE " + schema + ".work SET owner='other' WHERE ticket='mine'")
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return jobs.Finalize(ctx, tx, l, "settled") }); !errors.Is(err, storage.ErrStaleLease) {
		t.Fatal("claim survived change of owner", err)
	}
	cfg := outbox.Config{Table: pgx.Identifier{schema, "physical"}, Lease: time.Minute, PublishTimeout: time.Second, MaxAttempts: 1, Backoff: time.Second, MaxBackoff: time.Minute}
	base, err := outbox.New(pool, cfg)
	if err != nil {
		t.Fatal(err)
	}
	exec(base.Schema())
	exec("ALTER TABLE " + schema + ".physical RENAME COLUMN payload TO contents")
	exec("CREATE VIEW " + schema + ".relay AS SELECT seq,id,ordering_key,contents AS payload,state,attempts,version,due_at,lease_until,delivered_at FROM " + schema + ".physical")
	cfg.Table = pgx.Identifier{schema, "relay"}
	relay, err := outbox.New(pool, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		return relay.Enqueue(ctx, tx, outbox.Message{ID: "entry", Payload: []byte("test")})
	}); err != nil {
		t.Fatal(err)
	}
	sent, err := relay.Dispatch(ctx, func(_ context.Context, m outbox.Message) error {
		if string(m.Payload) != "test" || m.ID != "entry" {
			return errors.New("wrong payload")
		}
		return nil
	})
	if !sent || err != nil {
		t.Fatal(sent, err)
	}
}
