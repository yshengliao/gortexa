//go:build integration

package storage_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yshengliao/gortexa/storage/outbox"
)

func TestTransactionalOutbox(t *testing.T) {
	for _, source := range []string{"POSTGRES_TEST_DSN", "PGBOUNCER_DSN"} {
		t.Run(source, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			pool := fixturePool(t, source)
			name := pgx.Identifier{fmt.Sprintf("outbox_test_%d", time.Now().UnixNano())}
			table := name.Sanitize()
			cfg := outbox.Config{Table: name, Lease: 10 * time.Second, PublishTimeout: 5 * time.Second, Backoff: time.Hour, MaxBackoff: 2 * time.Hour, MaxAttempts: 3}
			s, err := outbox.New(pool, cfg)
			if err != nil {
				t.Fatal(err)
			}
			exec := func(sql string) {
				t.Helper()
				if _, err := pool.Exec(ctx, sql); err != nil {
					t.Fatal(err)
				}
			}
			exec(s.Schema())
			defer exec("DROP TABLE " + table)
			offline := errors.New("offline")
			enqueue := func(id, key string, stop bool) {
				t.Helper()
				err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
					if err := s.Enqueue(ctx, tx, outbox.Message{ID: id, Key: key, Payload: []byte("payload")}); err != nil {
						return err
					}
					if stop {
						return offline
					}
					return nil
				})
				if stop && errors.Is(err, offline) {
					return
				}
				if err != nil || stop {
					t.Fatalf("enqueue: %v", err)
				}
			}
			counts := func(p, k int64) {
				t.Helper()
				pending, parked, err := s.Counts(ctx)
				if err != nil || pending != p || parked != k {
					t.Fatalf("got %d/%d, expected %d/%d: %v", pending, parked, p, k, err)
				}
			}
			dispatch := func(want string, failure error) {
				t.Helper()
				var got string
				ran, err := s.Dispatch(ctx, func(_ context.Context, m outbox.Message) error {
					got = m.ID
					if string(m.Payload) != "payload" {
						t.Error("corrupt payload")
					}
					return failure
				})
				if ran != (want != "") || got != want || !errors.Is(err, failure) {
					t.Fatalf("wanted %q, got %q, ran %v: %v", want, got, ran, err)
				}
			}
			enqueue("rolled-back", "", true)
			counts(0, 0)
			dispatch("", nil)
			enqueue("a", "group", false)
			enqueue("b", "group", false)
			enqueue("c", "other", false)
			started, release := make(chan struct{}), make(chan struct{})
			done := make(chan error, 1)
			go func() {
				_, err := s.Dispatch(ctx, func(send context.Context, m outbox.Message) error {
					if m.ID != "a" {
						return errors.New("wrong head")
					}
					close(started)
					select {
					case <-send.Done():
						return send.Err()
					case <-release:
						return offline
					}
				})
				done <- err
			}()
			select {
			case <-started:
			case err := <-done:
				t.Fatal(err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			// The claimed row is not locked while the sink is running.
			exec("SELECT id FROM " + table + " WHERE id='a' FOR UPDATE NOWAIT")
			dispatch("c", nil)
			dispatch("", nil)
			close(release)
			if err := <-done; !errors.Is(err, offline) {
				t.Fatal(err)
			}
			for attempt := 1; attempt <= 2; attempt++ {
				dispatch("", nil)
				var hours float64
				if err := pool.QueryRow(ctx, "SELECT extract(epoch from due_at-clock_timestamp())/3600 FROM "+table+" WHERE id='a'").Scan(&hours); err != nil || hours < float64(attempt)-0.1 || hours > float64(attempt) {
					t.Fatalf("delay=%v: %v", hours, err)
				}
				exec("UPDATE " + table + " SET due_at=clock_timestamp() WHERE id='a'")
				dispatch("a", offline)
			}
			counts(1, 1)
			var backlog outbox.Backlog
			if _, _, fresh := backlog.Snapshot(time.Minute); fresh {
				t.Fatal("empty sample marked fresh")
			}
			if err := backlog.Refresh(ctx, s); err != nil {
				t.Fatal(err)
			}
			if p, k, fresh := backlog.Snapshot(time.Minute); !fresh || p != 1 || k != 1 {
				t.Fatal("bad sample")
			}
			expired, cancelRefresh := context.WithCancel(ctx)
			cancelRefresh()
			if backlog.Refresh(expired, s) == nil {
				t.Fatal("cancelled refresh succeeded")
			}
			if p, k, fresh := backlog.Snapshot(0); fresh || p != 1 || k != 1 {
				t.Fatal("stale counts lost")
			}
			if ids, err := s.Parked(ctx, 10); err != nil || !slices.Equal(ids, []string{"a"}) {
				t.Fatal(ids, err)
			}
			exec("UPDATE " + table + " SET delivered_at=clock_timestamp()-interval '1 day' WHERE state='delivered'")
			if n, err := s.Prune(ctx, time.Hour, 10); n != 1 || err != nil {
				t.Fatal(n, err)
			}
			counts(1, 1)
			dispatch("", nil)
			if ok, err := s.Redrive(ctx, "a"); !ok || err != nil {
				t.Fatal(ok, err)
			}
			if ok, err := s.Redrive(ctx, "a"); ok || err != nil {
				t.Fatal(ok, err)
			}
			dispatch("a", nil)
			dispatch("b", nil)
			counts(0, 0)
			enqueue("stable", "", false)
			interrupted, stop := context.WithCancel(ctx)
			defer stop()
			ran, err := s.Dispatch(interrupted, func(_ context.Context, m outbox.Message) error {
				if m.ID != "stable" {
					t.Error(m.ID)
				}
				stop()
				return nil
			})
			if !ran || err == nil {
				t.Fatal("expected interrupted acknowledgement")
			}
			dispatch("", nil)
			expire := "UPDATE " + table + " SET lease_until=clock_timestamp()-interval '1 second' WHERE id='stable'"
			exec(expire)
			ran, err = s.Dispatch(ctx, func(_ context.Context, m outbox.Message) error {
				if m.ID != "stable" {
					t.Error(m.ID)
				}
				exec(expire)
				dispatch("stable", nil)
				return offline
			})
			if !ran || !errors.Is(err, outbox.ErrStale) {
				t.Fatal("late owner not fenced", err)
			}
			counts(0, 0)
			dispatch("", nil)
		})
	}
}
