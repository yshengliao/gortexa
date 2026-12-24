//go:build integration

package passkey_test

import (
	"context"
	"crypto/rand"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yshengliao/gortexa/auth/passkey"
)

// The browser drops its cookie on logout. Exercise the store with the old
// binding retained so rejection cannot be explained by cookie deletion alone.
func TestAccountScope(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	pool := challengeDB(t, ctx)
	expect := func(got, want error) {
		t.Helper()
		if !errors.Is(got, want) {
			t.Fatalf("unexpected error class: %T, expected %v", got, want)
		}
	}
	table := pgx.Identifier{"scope_" + strings.ToLower(rand.Text())}
	s, err := passkey.NewSessions(pool, table, time.Hour, time.Minute)
	expect(err, nil)
	_, err = pool.Exec(ctx, s.Schema())
	expect(err, nil)
	defer func() {
		_, err := pool.Exec(ctx, "DROP TABLE "+table.Sanitize())
		expect(err, nil)
	}()
	run := func(f func(pgx.Tx) error) error { return pgx.BeginFunc(ctx, pool, f) }
	primary := passkey.Binding{RPID: "example.org", Origin: "https://app.example.org", Tenant: "north", Account: "alice", Purpose: passkey.Login}
	secondary := primary
	secondary.Origin = "https://admin.example.org"
	pending := func(b passkey.Binding) passkey.Binding {
		var e error
		b.Session, e = s.Start(ctx, b)
		expect(e, nil)
		return b
	}
	issue := func(b passkey.Binding) passkey.Binding {
		p := pending(b)
		expect(run(func(tx pgx.Tx) error {
			var e error
			b.Session, e = s.Activate(ctx, tx, p)
			if e != nil {
				return e
			}
			b.Purpose = passkey.StepUp
			b.Action = "approve:one"
			return s.Elevate(ctx, tx, b)
		}), nil)
		return b
	}
	use := func(b passkey.Binding) error { return run(func(tx pgx.Tx) error { return s.Consume(ctx, tx, b) }) }
	activate := func(b passkey.Binding) error {
		return run(func(tx pgx.Tx) error { _, e := s.Activate(ctx, tx, b); return e })
	}
	l := pending(primary)
	expect(s.Logout(ctx, l), nil)
	expect(s.Logout(ctx, l), nil)
	expect(activate(l), passkey.ErrInvalid)
	a, b := issue(primary), issue(secondary)
	expect(s.Logout(ctx, a), nil)
	expect(run(func(tx pgx.Tx) error { return s.Elevate(ctx, tx, a) }), passkey.ErrInvalid)
	expect(use(a), passkey.ErrInvalid)
	expect(s.Check(ctx, b), nil)
	a = issue(primary)
	fresh := pending(secondary)
	tenant, account, rp := primary, primary, primary
	tenant.Tenant = "south"
	account.Account = "other"
	rp.RPID = "app.example.org"
	controls := []passkey.Binding{issue(tenant), issue(account), issue(rp)}
	abort := errors.New("test rollback")
	expect(run(func(tx pgx.Tx) error {
		if e := s.InvalidateAccount(ctx, tx, primary); e != nil {
			return e
		}
		return abort
	}), abort)
	expect(s.Check(ctx, a), nil)
	expect(use(b), nil)
	expect(run(func(tx pgx.Tx) error { return s.Elevate(ctx, tx, b) }), nil)
	tx, err := pool.Begin(ctx)
	expect(err, nil)
	defer tx.Rollback(ctx)
	expect(s.InvalidateAccount(ctx, tx, primary), nil)
	// A timed-out activation cannot mint a cookie or revive the account.
	bounded, err := pool.Begin(ctx)
	expect(err, nil)
	defer bounded.Rollback(ctx)
	_, err = bounded.Exec(ctx, "SET LOCAL lock_timeout = '60ms'")
	expect(err, nil)
	denied, err := s.Activate(ctx, bounded, fresh)
	expect(err, passkey.ErrUnavailable)
	if denied != "" {
		t.Fatal("lock timeout returned token")
	}
	aborted := bounded.Conn().PgConn().TxStatus() == 'E'
	expect(bounded.Rollback(ctx), nil)
	if !aborted {
		t.Fatal("expected aborted transaction")
	}
	t.Log("activation during account invalidation: lock timeout, no session token")
	late, err := pool.Begin(ctx)
	expect(err, nil)
	defer late.Rollback(ctx)
	result := make(chan error, 1)
	pid := late.Conn().PgConn().PID()
	go func() { _, e := s.Activate(ctx, late, fresh); result <- e }()
	// Commit only after the stale activation is proven to be waiting on this invalidation.
	for {
		var blocked bool
		err = pool.QueryRow(ctx, "SELECT $1::int=ANY(pg_catalog.pg_blocking_pids($2::int))", int(tx.Conn().PgConn().PID()), int(pid)).Scan(&blocked)
		if err != nil || blocked {
			break
		}
		select {
		case e := <-result:
			t.Fatalf("activation did not wait: %T", e)
		case <-time.After(5 * time.Millisecond):
		}
	}
	if err != nil {
		cancel()
		<-result
		t.Fatal("could not observe real lock wait")
	}
	expect(tx.Commit(ctx), nil)
	expect(<-result, passkey.ErrInvalid)
	expect(late.Rollback(ctx), nil)
	expect(activate(fresh), passkey.ErrInvalid)
	for _, old := range []passkey.Binding{a, b} {
		expect(s.Check(ctx, old), passkey.ErrInvalid)
		expect(use(old), passkey.ErrInvalid)
	}
	for _, control := range controls {
		expect(s.Check(ctx, control), nil)
		expect(use(control), nil)
		expect(use(control), passkey.ErrInvalid)
	}
	t.Log("old binding and pending activation denied; lock wait observed; rollback preserved proof; two origins invalidated; other tenant, account and RP unaffected")
}
