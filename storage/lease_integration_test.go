//go:build integration

package storage_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yshengliao/gortexa/apperr"
	"github.com/yshengliao/gortexa/config"
	"github.com/yshengliao/gortexa/storage"
	"github.com/yshengliao/gortexa/testutil/pgtest"
)

func leasePool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return fixturePool(t, "PGBOUNCER_DSN")
}

func fixturePool(t *testing.T, source string) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv(source)
	if dsn == "" {
		t.Skipf("set %s for the isolated PostgreSQL 18 test stack", source)
	}
	cfg, err := storage.BuildPoolConfig(config.DBConfig{DSN: config.Secret(dsn), MaxConns: 4}, nil)
	if err != nil || cfg.ConnConfig.Host != "127.0.0.1" || len(cfg.ConnConfig.Fallbacks) != 0 || cfg.ConnConfig.Database != "gortexa" || cfg.ConnConfig.User != "postgres" {
		t.Fatal("unexpected database target")
	}
	if err := pgtest.Guard(cfg, "gortexa", "postgres", 18); err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal("test pool unavailable")
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestLeaseFencing(t *testing.T) {
	pool := leasePool(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	name := pgx.Identifier{fmt.Sprintf("lease_test_%d", time.Now().UnixNano())}
	table := name.Sanitize()
	s, err := storage.NewLeaseStore(pool, name, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string) {
		t.Helper()
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal("test statement failed", err)
		}
	}
	exec("CREATE TABLE " + table + " (id text PRIMARY KEY, status text NOT NULL DEFAULT 'pending', version bigint NOT NULL DEFAULT 0, due_at timestamptz NOT NULL DEFAULT clock_timestamp(), lease_until timestamptz)")
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		if _, err := pool.Exec(cleanup, "DROP TABLE "+table); err != nil {
			t.Error("fixture cleanup failed")
		}
	})
	var original storage.Lease
	insert := func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "INSERT INTO "+table+" (id) VALUES ('a')"); err != nil {
			return err
		}
		l, err := s.InitialClaim(ctx, tx, "a")
		original = l
		return err
	}
	rollback := errors.New("rollback")
	if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := insert(tx); err != nil {
			return err
		}
		return rollback
	}); !errors.Is(err, rollback) {
		t.Fatal(err)
	}
	if err := pgx.BeginFunc(ctx, pool, insert); err != nil || original.Version != 1 || original.Until.IsZero() {
		t.Fatal(original, err)
	}
	none := func() {
		t.Helper()
		if l, ok, err := s.ClaimDue(ctx); ok || err != nil {
			t.Fatal(l, ok, err)
		}
	}
	none()
	original.Until = time.Unix(0, 0)
	if l, err := s.Extend(ctx, original); err != nil || l.Version != 1 || !l.Until.After(original.Until) {
		t.Fatal(l, err)
	}
	expire := func() { exec("UPDATE " + table + " SET lease_until=clock_timestamp()-interval '1 second'") }
	expire()
	original.Until = time.Now().Add(24 * time.Hour)
	if _, err := s.Extend(ctx, original); !errors.Is(err, storage.ErrStaleLease) {
		t.Fatal(err)
	}
	exec("UPDATE " + table + " SET due_at=clock_timestamp()+interval '1 hour'")
	none()
	exec("UPDATE " + table + " SET due_at=clock_timestamp()")
	type result struct {
		l   storage.Lease
		ok  bool
		err error
	}
	start := make(chan struct{})
	results := make(chan result, 2)
	for range 2 {
		go func() { <-start; l, ok, err := s.ClaimDue(ctx); results <- result{l, ok, err} }()
	}
	close(start)
	a, b := <-results, <-results
	if a.err != nil || b.err != nil || a.ok == b.ok {
		t.Fatal(a, b)
	}
	if !a.ok {
		a = b
	}
	if a.l.Version != 2 || a.l.ID != "a" {
		t.Fatal(a)
	}
	finish := func(l storage.Lease) error {
		return storage.RetryTx(ctx, pool, func(tx pgx.Tx) error { return s.Finalize(ctx, tx, l, "done") })
	}
	if err := finish(original); !errors.Is(err, storage.ErrStaleLease) {
		t.Fatal(err)
	}
	expire()
	var takeover storage.Lease
	var lookups, stale int
	ran, err := s.VerifyNext(ctx, func(ctx context.Context, l storage.Lease) (string, error) {
		lookups++
		expire()
		var ok bool
		var err error
		takeover, ok, err = s.ClaimDue(ctx)
		if !ok || err != nil || takeover.Version != l.Version+1 {
			t.Fatal(takeover, err)
		}
		return "late", nil
	}, func(l storage.Lease, status string) {
		if l.Version != 3 || status != "late" {
			t.Error(l, status)
		}
		stale++
	})
	if !ran || !errors.Is(err, storage.ErrStaleLease) || stale != 1 || lookups != 1 {
		t.Fatal(ran, err, stale, lookups)
	}
	if err := finish(takeover); err != nil {
		t.Fatal(err)
	}
	if err := finish(takeover); !errors.Is(err, storage.ErrStaleLease) {
		t.Fatal(err)
	}
	none()

	// Sequence increments survive rollback. Fail the first finalisation with
	// a synthetic deadlock and count database attempts separately from lookups.
	seq := pgx.Identifier{name[0] + "_seq"}.Sanitize()
	fn := pgx.Identifier{name[0] + "_fail"}.Sanitize()
	exec("CREATE SEQUENCE " + seq + " OWNED BY " + table + ".version")
	exec("CREATE FUNCTION " + fn + "() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN IF nextval('" + seq + "')=1 THEN RAISE EXCEPTION 'synthetic' USING ERRCODE='40P01'; END IF; RETURN NEW; END $$")
	defer exec("DROP FUNCTION " + fn + "() CASCADE")
	exec("CREATE TRIGGER fail_once BEFORE UPDATE OF status ON " + table + " FOR EACH ROW EXECUTE FUNCTION " + fn + "()")
	exec("INSERT INTO " + table + " (id) VALUES ('b')")
	lookups = 0
	ran, err = s.VerifyNext(ctx, func(_ context.Context, l storage.Lease) (string, error) {
		lookups++
		return "verified", nil
	}, nil)
	var attempts int
	var state string
	if err != nil || !ran || lookups != 1 {
		t.Fatal(err, ran, lookups)
	}
	if err := pool.QueryRow(ctx, "SELECT last_value,status FROM "+seq+","+table+" WHERE id='b'").Scan(&attempts, &state); err != nil || attempts != 2 || state != "verified" {
		t.Fatal(attempts, state, err)
	}
}

func TestRetryTx(t *testing.T) {
	pool := leasePool(t)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	for _, tc := range []struct {
		code           string
		failures, want int
		success        bool
	}{{"40P01", 1, 2, true}, {"40001", 3, 3, false}, {"23505", 1, 1, false}, {"08006", 1, 1, false}} {
		attempts := 0
		err := storage.RetryTx(ctx, pool, func(tx pgx.Tx) error {
			attempts++
			if attempts <= tc.failures {
				_, err := tx.Exec(ctx, "DO $$ BEGIN RAISE EXCEPTION 'synthetic' USING ERRCODE='"+tc.code+"'; END $$")
				return err
			}
			_, err := tx.Exec(ctx, "SELECT 1")
			return err
		})
		if !tc.success {
			want := 503
			if tc.code == "23505" {
				want = 500
			}
			if st, _ := apperr.ToHTTP(err); st != want {
				t.Fatalf("SQLSTATE %s gave %d, want %d", tc.code, st, want)
			}
		}
		if (err == nil) != tc.success || attempts != tc.want {
			t.Fatal(tc, attempts, err)
		}
	}
}

func TestFixtureIdentityBeforeSetup(t *testing.T) {
	dsn := os.Getenv("POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("set POSTGRES_TEST_DSN")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal("bad fixture DSN")
	}
	setup := false
	cfg.AfterConnect = func(context.Context, *pgx.Conn) error { setup = true; return nil }
	if err := pgtest.Guard(cfg, "gortexa", "postgres", 999); err != nil {
		t.Fatal(err)
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal("pool config")
	}
	defer pool.Close()
	if err := pool.Ping(t.Context()); err == nil || err.Error() != "pgtest: unexpected database identity" || setup {
		t.Fatal("wrong server version passed guard or reached setup")
	}
}
