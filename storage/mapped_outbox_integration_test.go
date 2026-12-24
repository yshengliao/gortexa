//go:build integration

package storage_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yshengliao/gortexa/storage/outbox"
)

func TestMappedOutbox(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	pool := leasePool(t)
	tbl := pgx.Identifier{fmt.Sprintf("outbox_mapped_%d", time.Now().UnixNano())}
	sql := func(q string) {
		t.Helper()
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	sql("CREATE TABLE " + tbl.Sanitize() + ` (
 n bigint GENERATED ALWAYS AS IDENTITY UNIQUE, event_id uuid PRIMARY KEY, aggregate_id text NOT NULL,
 entity text NOT NULL, kind text NOT NULL, data jsonb NOT NULL, phase text NOT NULL CHECK (phase IN ('PENDING','PUBLISHED','DEAD')),
 tries integer NOT NULL DEFAULT 0,revision bigint NOT NULL DEFAULT 0,available_at timestamptz NOT NULL DEFAULT clock_timestamp(),expires timestamptz,sent_at timestamptz)`)
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		if _, err := pool.Exec(cleanup, "DROP TABLE "+tbl.Sanitize()); err != nil {
			t.Error(err)
		}
	}()
	cfg := outbox.Config{Table: tbl, Lease: time.Minute, PublishTimeout: time.Second, MaxAttempts: 1, Backoff: time.Second, MaxBackoff: time.Minute}
	m := outbox.Mapping{JSONB: true, Sequence: "n", ID: "event_id", Key: "aggregate_id", AggregateType: "entity", EventType: "kind", Payload: "data", State: "phase", Attempts: "tries", Version: "revision", DueAt: "available_at", Until: "expires", DeliveredAt: "sent_at", Pending: "PENDING", Delivered: "PUBLISHED", Parked: "DEAD"}
	store, err := outbox.NewMapped(pool, cfg, m)
	if err != nil {
		t.Fatal(err)
	}
	const id1 = "506894bc-4c36-4b09-a081-6b1588755370"
	const id2 = "506894bc-4c36-4b09-a081-6b1588755371"
	offline := errors.New("offline")
	enqueue := func(id string, fail bool) error {
		return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			e := outbox.Event{Message: outbox.Message{ID: id, Key: "a", Payload: []byte(`{"n":1}`)}, AggregateType: "batch", EventType: "closed"}
			if err := store.EnqueueEvent(ctx, tx, e); err != nil {
				return err
			}
			if fail {
				return offline
			}
			return nil
		})
	}
	// Wrong payload types must not silently reinterpret input bytes.
	sql("ALTER TABLE " + tbl.Sanitize() + " ALTER COLUMN data TYPE bytea USING NULL::bytea")
	if err := enqueue(id1, false); err == nil {
		t.Fatal("JSONB writer accepted bytea column")
	}
	sql("ALTER TABLE " + tbl.Sanitize() + " ALTER COLUMN data TYPE text USING NULL::text")
	saved := store
	m.JSONB = false
	store, err = outbox.NewMapped(pool, cfg, m)
	if err != nil {
		t.Fatal(err)
	}
	if err := enqueue(id1, false); err == nil {
		t.Fatal("bytea writer accepted text column")
	}
	m.JSONB = true
	store = saved
	sql("ALTER TABLE " + tbl.Sanitize() + " ALTER COLUMN data TYPE jsonb USING NULL::jsonb")
	if err := enqueue(id1, true); !errors.Is(err, offline) {
		t.Fatal("rollback failed", err)
	}
	for _, id := range []string{id1, id2} {
		if err := enqueue(id, false); err != nil {
			t.Fatal(err)
		}
	}
	var published []string
	publish := func(_ context.Context, e outbox.Event) error {
		var data struct{ N int }
		if e.EventType != "closed" || e.AggregateType != "batch" || e.Key != "a" || json.Unmarshal(e.Payload, &data) != nil || data.N != 1 {
			t.Fatal(e)
		}
		published = append(published, e.ID)
		if len(published) == 1 {
			return offline
		}
		return nil
	}
	if ok, err := store.DispatchEvent(ctx, publish); !ok || !errors.Is(err, offline) {
		t.Fatal(ok, err)
	}
	if ok, err := store.DispatchEvent(ctx, publish); ok || err != nil {
		t.Fatal("lost order", ok, err)
	}
	if p, d, err := store.Counts(ctx); p != 1 || d != 1 || err != nil {
		t.Fatal(p, d, err)
	}
	if ids, err := store.Parked(ctx, 10); err != nil || len(ids) != 1 || ids[0] != id1 {
		t.Fatal(ids, err)
	}
	m.SkipParked = true
	store, err = outbox.NewMapped(pool, cfg, m)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := store.DispatchEvent(ctx, publish); !ok || err != nil || published[1] != id2 {
		t.Fatal(ok, err, published)
	}
	sql("UPDATE " + tbl.Sanitize() + " SET sent_at=clock_timestamp()-interval '2 hours' WHERE phase='PUBLISHED'")
	if n, err := store.Prune(ctx, time.Hour, 10); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if ok, err := store.Redrive(ctx, id1); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if ok, err := store.DispatchEvent(ctx, publish); !ok || err != nil || published[2] != id1 {
		t.Fatal(ok, err, published)
	}
	if p, d, err := store.Counts(ctx); p != 0 || d != 0 || err != nil {
		t.Fatal(p, d, err)
	}
}

// The legacy constructor also works with domains over bytea and a
// database-supplied state. It must not inherit NewMapped's exact type guard.
func TestMappedOutboxLegacyDomain(t *testing.T) {
	pool := leasePool(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	name := pgx.Identifier{fmt.Sprintf("legacy_%d", time.Now().UnixNano())}
	s, err := outbox.New(pool, outbox.Config{Table: name, Lease: time.Minute, PublishTimeout: time.Second, MaxAttempts: 1, Backoff: time.Second, MaxBackoff: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	domain := pgx.Identifier{name[0] + "_payload"}.Sanitize()
	if _, err := tx.Exec(ctx, "CREATE DOMAIN "+domain+" AS bytea"); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, s.Schema()); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, "ALTER TABLE "+name.Sanitize()+" ALTER COLUMN payload TYPE "+domain); err != nil {
		t.Fatal(err)
	}
	if err := s.Enqueue(ctx, tx, outbox.Message{ID: "legacy", Payload: []byte{0, 1, 2}}); err != nil {
		t.Fatal(err)
	}
	var matches bool
	if err := tx.QueryRow(ctx, "SELECT payload=$1::bytea AND state='pending' FROM "+name.Sanitize(), []byte{0, 1, 2}).Scan(&matches); err != nil || !matches {
		t.Fatal(matches, err)
	}
}
