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
)

func TestLeaseWorkflow(t *testing.T) {
	pool := leasePool(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	table := pgx.Identifier{fmt.Sprintf("workflow_%d", time.Now().UnixNano())}
	sql := func(s string) {
		t.Helper()
		if _, err := pool.Exec(ctx, s); err != nil {
			t.Fatal(err)
		}
	}
	sql("CREATE TABLE " + table.Sanitize() + " (ticket uuid PRIMARY KEY, worker text, phase text NOT NULL, revision bigint NOT NULL DEFAULT 0, available timestamptz NOT NULL DEFAULT now(), expires timestamptz, CHECK (revision>=0), CHECK ((worker IS NULL)=(expires IS NULL)))")
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		if _, err := pool.Exec(cleanup, "DROP TABLE "+table.Sanitize()); err != nil {
			t.Error(err)
		}
	}()
	columns := storage.LeaseColumns{ID: "ticket", Owner: "worker", Status: "phase", Version: "revision", DueAt: "available", Until: "expires"}
	rules := map[string]storage.LeaseRule{
		"sending": {OnExpiry: "unknown", Next: []string{"settled", "unknown"}},
		"unknown": {OnExpiry: "unknown", Next: []string{"resolved"}},
	}
	jobs, err := storage.NewLeaseWorkflow(pool, table, time.Minute, columns, rules)
	if err != nil {
		t.Fatal(err)
	}
	rules["sending"].Next[0] = "forbidden"
	delete(rules, "unknown")
	const id = "3a005319-3ad5-43f0-8a0c-c2df941cfce3"
	var old storage.OwnedLease
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "INSERT INTO "+table.Sanitize()+" (ticket,phase) VALUES ($1,'sending')", id); err != nil {
			return err
		}
		var err error
		old, err = jobs.InitialClaim(ctx, tx, id, "a")
		return err
	})
	if err != nil || old.Version != 1 || old.Owner != "a" || old.Status != "sending" {
		t.Fatal(old, err)
	}
	finish := func(l storage.OwnedLease, to string) error {
		return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error { return jobs.Finalize(ctx, tx, l, to) })
	}
	if err := finish(old, "forbidden"); err == nil {
		t.Fatal("unlisted transition")
	}
	bad := old
	bad.Owner = "b"
	if _, err := jobs.Extend(ctx, bad); !errors.Is(err, storage.ErrStaleLease) {
		t.Fatal("wrong owner", err)
	}
	old, err = jobs.Extend(ctx, old)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := jobs.ClaimDue(ctx, "b"); ok || err != nil {
		t.Fatal("stole live lease", err)
	}
	expire := func() { sql("UPDATE " + table.Sanitize() + " SET expires=clock_timestamp()-interval '1 second'") }
	expire()
	if err := finish(old, "settled"); !errors.Is(err, storage.ErrStaleLease) {
		t.Fatal("expired", err)
	}
	type result struct {
		l   storage.OwnedLease
		ok  bool
		err error
	}
	ch := make(chan result, 2)
	for range 2 {
		go func() { l, ok, err := jobs.ClaimDue(ctx, "b"); ch <- result{l, ok, err} }()
	}
	one, two := <-ch, <-ch
	if one.err != nil || two.err != nil || one.ok == two.ok {
		t.Fatal(one, two)
	}
	if !one.ok {
		one = two
	}
	if one.l.Version != 2 || one.l.Status != "unknown" || one.l.Owner != "b" {
		t.Fatal(one)
	}
	expire()
	next, ok, err := jobs.ClaimDue(ctx, "a")
	if !ok || err != nil || next.Version != 3 || next.Status != "unknown" {
		t.Fatal(next, err)
	}
	if err := finish(old, "settled"); !errors.Is(err, storage.ErrStaleLease) {
		t.Fatal("stale claim after owner returned", err)
	}
	if err := finish(next, "settled"); err == nil {
		t.Fatal("illegal workflow edge")
	}
	if err := finish(next, "resolved"); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := jobs.ClaimDue(ctx, "c"); ok || err != nil {
		t.Fatal("terminal row reclaimed", err)
	}
}
