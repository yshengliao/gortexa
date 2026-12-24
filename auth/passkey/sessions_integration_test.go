//go:build integration

package passkey_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/yshengliao/gortexa/auth/passkey"
)

func TestSessionLifecycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	pool := challengeDB(t, ctx)
	table := pgx.Identifier{fmt.Sprintf("sessions_%d", time.Now().UnixNano())}
	s, err := passkey.NewSessions(pool, table, time.Hour, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	exec := func(q string) {
		t.Helper()
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
	exec(s.Schema())
	for _, q := range s.Indexes() {
		exec(q)
	}
	defer exec("DROP TABLE " + table.Sanitize())
	expect := func(err, want error) {
		t.Helper()
		if !errors.Is(err, want) {
			t.Fatalf("got %v want %v", err, want)
		}
	}
	tx := func(fn func(pgx.Tx) error) error { return pgx.BeginFunc(ctx, pool, fn) }
	base := passkey.Binding{RPID: "example.org", Origin: "https://auth.example.org", Tenant: "north", Account: "alice", Purpose: passkey.Login}
	start := func(b passkey.Binding) passkey.Binding {
		var err error
		b.Session, err = s.Start(ctx, b)
		expect(err, nil)
		expect(s.Check(ctx, b), passkey.ErrInvalid)
		return b
	}
	login := func(b passkey.Binding) passkey.Binding {
		pending := start(b)
		var token string
		expect(tx(func(tr pgx.Tx) error { var err error; token, err = s.Activate(ctx, tr, pending); return err }), nil)
		if token == "" || token == pending.Session {
			t.Fatal("login failed to rotate")
		}
		expect(tx(func(tr pgx.Tx) error { _, err := s.Activate(ctx, tr, pending); return err }), passkey.ErrInvalid)
		b.Session = token
		expect(s.Check(ctx, b), nil)
		b.Purpose = passkey.StepUp
		b.Action = "approve:item-1"
		return b
	}
	grant := func(b passkey.Binding) error { return tx(func(tr pgx.Tx) error { return s.Elevate(ctx, tr, b) }) }
	use := func(b passkey.Binding) error { return tx(func(tr pgx.Tx) error { return s.Consume(ctx, tr, b) }) }
	early := start(base)
	premature := early
	premature.Purpose = passkey.StepUp
	premature.Action = "approve:item-1"
	expect(grant(premature), passkey.ErrInvalid)
	exec("UPDATE " + table.Sanitize() + " SET expires_at=clock_timestamp()")
	expect(tx(func(tr pgx.Tx) error { _, err := s.Activate(ctx, tr, early); return err }), passkey.ErrInvalid)
	if n, err := s.Prune(ctx, 1); err != nil || n != 1 {
		t.Fatal("expired login not removed", err)
	}
	early = start(base)
	abort := errors.New("domain rollback")
	discarded := base
	expect(tx(func(tr pgx.Tx) error {
		var err error
		discarded.Session, err = s.Activate(ctx, tr, early)
		if err != nil {
			return err
		}
		return abort
	}), abort)
	if discarded.Session == "" {
		t.Fatal("missing discarded token")
	}
	expect(s.Check(ctx, discarded), passkey.ErrInvalid)
	activated := make(chan error, 2)
	for range 2 {
		go func() { activated <- tx(func(tr pgx.Tx) error { _, err := s.Activate(ctx, tr, early); return err }) }()
	}
	left, right := <-activated, <-activated
	if left != nil {
		left, right = right, left
	}
	expect(left, nil)
	expect(right, passkey.ErrInvalid)
	a, other := login(base), login(base)
	expect(tx(func(tr pgx.Tx) error {
		if err := s.Elevate(ctx, tr, a); err != nil {
			return err
		}
		return abort
	}), abort)
	expect(use(a), passkey.ErrInvalid)
	replacement := a
	replacement.Action = "approve:item-2"
	expect(grant(replacement), nil)
	expect(grant(a), nil)
	expect(use(replacement), passkey.ErrInvalid)
	expect(grant(a), nil)
	expect(use(other), passkey.ErrInvalid)
	for _, change := range []func(*passkey.Binding){
		func(b *passkey.Binding) { b.Tenant = "south" }, func(b *passkey.Binding) { b.Account = "bob" },
		func(b *passkey.Binding) { b.Origin = "https://example.org" }, func(b *passkey.Binding) { b.Action = "approve:item-2" },
		func(b *passkey.Binding) { b.Purpose = passkey.Login },
	} {
		wrong := a
		change(&wrong)
		expect(use(wrong), passkey.ErrInvalid)
	}

	expect(tx(func(tr pgx.Tx) error {
		if err := s.Consume(ctx, tr, a); err != nil {
			return err
		}
		return abort
	}), abort)
	ch := make(chan error, 2)
	for range 2 {
		go func() { ch <- use(a) }()
	}
	one, two := <-ch, <-ch
	if one != nil {
		one, two = two, one
	}
	expect(one, nil)
	expect(two, passkey.ErrInvalid)
	expect(grant(a), nil)
	exec("UPDATE " + table.Sanitize() + " SET proof_until=clock_timestamp() WHERE proof IS NOT NULL")
	expect(use(a), passkey.ErrInvalid)
	expect(s.Check(ctx, a), nil)
	expect(grant(a), nil)
	untouched := base
	untouched.Tenant = "south"
	untouched = login(untouched)
	pending := start(base)
	expect(tx(func(tr pgx.Tx) error {
		if err := s.InvalidateAccount(ctx, tr, base); err != nil {
			return err
		}
		return abort
	}), abort)
	expect(s.Check(ctx, a), nil)
	expect(tx(func(tr pgx.Tx) error { return s.InvalidateAccount(ctx, tr, base) }), nil)
	expect(s.Check(ctx, a), passkey.ErrInvalid)
	expect(s.Check(ctx, other), passkey.ErrInvalid)
	expect(use(a), passkey.ErrInvalid)
	expect(tx(func(tr pgx.Tx) error { _, err := s.Activate(ctx, tr, pending); return err }), passkey.ErrInvalid)
	expect(s.Check(ctx, untouched), nil)
	expect(s.Logout(ctx, untouched), nil)
	expect(s.Logout(ctx, untouched), nil)
	expect(s.Check(ctx, untouched), passkey.ErrInvalid)
	b := login(base)
	expect(grant(b), nil)
	exec("UPDATE " + table.Sanitize() + " SET expires_at=clock_timestamp()")
	expect(s.Check(ctx, b), passkey.ErrInvalid)
	expect(use(b), passkey.ErrInvalid)
	if n, err := s.Prune(ctx, 100); err != nil || n != 1 {
		t.Fatal("prune count", n, err)
	}
	for _, iso := range []pgx.TxIsoLevel{pgx.ReadCommitted, pgx.RepeatableRead} {
		for _, logout := range []bool{false, true} {
			user := login(base)
			expect(grant(user), nil)
			stale, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: iso})
			expect(err, nil)
			if _, err := stale.Exec(ctx, "SELECT 1 FROM "+table.Sanitize()); err != nil {
				t.Fatal(err)
			}
			if logout {
				expect(s.Logout(ctx, user), nil)
			} else {
				expect(tx(func(tr pgx.Tx) error { return s.InvalidateAccount(ctx, tr, base) }), nil)
			}
			var rejected error
			if logout {
				rejected = s.Elevate(ctx, stale, user)
			} else {
				rejected = s.Consume(ctx, stale, user)
			}
			expect(stale.Rollback(ctx), nil)
			if iso == pgx.ReadCommitted {
				expect(rejected, passkey.ErrInvalid)
			} else {
				expect(rejected, passkey.ErrUnavailable)
			}
			expect(s.Check(ctx, user), passkey.ErrInvalid)
		}
	}
	t.Log("rotation, operation scope, single consumption, expiry, invalidation, tenant isolation, logout passed")
}
