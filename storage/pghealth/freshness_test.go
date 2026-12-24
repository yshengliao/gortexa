package pghealth_test

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yshengliao/gortexa/health"
	"github.com/yshengliao/gortexa/storage/pghealth"
)

type snapshot struct {
	pgx.Tx
	session
	committed, closed bool
}

func (s *snapshot) QueryRow(ctx context.Context, q string, args ...any) pgx.Row {
	return s.session.QueryRow(ctx, q, args...)
}
func (s *snapshot) Commit(context.Context) error   { s.committed = true; s.closed = true; return nil }
func (s *snapshot) Rollback(context.Context) error { s.closed = true; return nil }

type reader struct{ tx *snapshot }

func (r *reader) BeginTx(_ context.Context, o pgx.TxOptions) (pgx.Tx, error) {
	if o.IsoLevel != pgx.RepeatableRead || o.AccessMode != pgx.ReadOnly {
		return nil, errors.New("unsafe transaction")
	}
	return r.tx, nil
}

func TestReadReplica(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result pghealth.Freshness
		err    error
		want   pghealth.Freshness
	}{
		{"visible", pghealth.CaughtUp, nil, pghealth.CaughtUp},
		{"absent", pghealth.Behind, nil, pghealth.Behind},
		{"no measurement", pghealth.Unknown, nil, pghealth.Unknown},
		{"unsupported", pghealth.Unsupported, nil, pghealth.Unsupported},
		{"invalid result", 99, nil, pghealth.Unknown},
		{"ambiguous", pghealth.CaughtUp, errors.New("query failed"), pghealth.Unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pool := &reader{tx: &snapshot{session: session{recovery: true, readOnly: true}}}
			calls := 0
			verify := func(_ context.Context, q pghealth.Querier) (pghealth.Freshness, error) {
				if q != pool.tx {
					t.Fatal("marker read on different session")
				}
				return tc.result, tc.err
			}
			read := func(_ context.Context, tx pgx.Tx) error {
				calls++
				if tx != pool.tx {
					t.Fatal("snapshot mismatch")
				}
				return nil
			}
			result, err := pghealth.ReadReplica(t.Context(), pool, time.Second, verify, read)
			ok := tc.want == pghealth.CaughtUp
			if result != tc.want || (err == nil) != ok || (calls == 1) != ok || !pool.tx.closed || pool.tx.committed != ok {
				t.Fatal(result, err, calls, pool.tx)
			}
			check, err := pghealth.FreshReplicaReadiness(pool, time.Second, verify)
			if err != nil {
				t.Fatal(err)
			}
			pool.tx = &snapshot{session: session{recovery: true, readOnly: true}}
			if (check(t.Context()) == health.Healthy) != ok {
				t.Fatal("readiness mismatch")
			}
			pool.tx = &snapshot{session: session{readOnly: true}}
			if check(t.Context()).Serving() || !pool.tx.closed {
				t.Fatal("accepted promoted reader")
			}
		})
	}
}
func TestFreshnessRechecked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pool := &reader{tx: &snapshot{session: session{recovery: true, readOnly: true}}}
		start := time.Now()
		check, err := pghealth.FreshReplicaReadiness(pool, time.Second, func(ctx context.Context, q pghealth.Querier) (pghealth.Freshness, error) {
			if time.Since(start) > time.Minute {
				return pghealth.Unknown, nil
			}
			return pghealth.CaughtUp, nil
		})
		if err != nil || check(t.Context()) != health.Healthy {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Minute)
		pool.tx = &snapshot{session: session{recovery: true, readOnly: true}}
		if check(t.Context()).Serving() {
			t.Fatal("stale result")
		}
		for _, cancelEarly := range []bool{true, false} {
			ctx, cancel := context.WithCancel(t.Context())
			if cancelEarly {
				cancel()
			}
			pool.tx = &snapshot{session: session{recovery: true, readOnly: true}}
			state, err := pghealth.ReadReplica(ctx, pool, time.Second, func(ctx context.Context, _ pghealth.Querier) (pghealth.Freshness, error) {
				<-ctx.Done()
				return pghealth.CaughtUp, nil
			}, func(context.Context, pgx.Tx) error { t.Fatal("late admission"); return nil })
			cancel()
			if err == nil || state != pghealth.Unknown {
				t.Fatal(state, err)
			}
		}
	})
}
