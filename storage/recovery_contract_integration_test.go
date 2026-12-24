//go:build integration

package storage_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yshengliao/gortexa/storage"
	"github.com/yshengliao/gortexa/storage/outbox"
)

// Use the same assertions with a legacy schema, a UUID-based ledger and a
// text-based review queue. Only the review queue accepts out-of-order redrive.
type recoveryCase struct {
	name, initial, verify, done, idType string
	events                              outbox.Mapping
}

var recoveryCases = []recoveryCase{
	{"default", "pending", "pending", "completed", "text", outbox.Mapping{Until: "lease_until", Version: "version", State: "state", Delivered: "delivered"}},
	{"ledger", "sending", "unknown", "settled", "uuid", outbox.Mapping{Sequence: "n", ID: "ticket", Key: "subject", State: "phase", Version: "rev", Attempts: "tries", DueAt: "due", Until: "expires", DeliveredAt: "sent", Payload: "data", Pending: "PENDING", Parked: "DEAD", Delivered: "PUBLISHED", JSONB: true}},
	{"review", "review", "reconcile", "closed", "text", outbox.Mapping{Sequence: "n", ID: "ticket", Key: "subject", State: "phase", Version: "rev", Attempts: "tries", DueAt: "due", Until: "expires", DeliveredAt: "sent", Payload: "data", Pending: "queued", Parked: "held", Delivered: "archived", SkipParked: true}},
}

const (
	workID = "82b4b57f-359d-4492-b50c-a6ed5287b713"
	nextID = "cf8d9691-5d90-4666-8f1a-6e52b7842180"
)

type recoveryDB struct {
	t      *testing.T
	ctx    context.Context
	pool   *pgxpool.Pool
	schema string
}

func (d recoveryDB) exec(q string, args ...any) {
	d.t.Helper()
	if _, err := d.pool.Exec(d.ctx, q, args...); err != nil {
		d.t.Fatal(err)
	}
}

func (d recoveryDB) count(q string, want int) {
	d.t.Helper()
	var got int
	if err := d.pool.QueryRow(d.ctx, q).Scan(&got); err != nil || got != want {
		d.t.Fatalf("got %d want %d: %v", got, want, err)
	}
}

func TestRecoveryContract(t *testing.T) {
	for _, source := range []string{"POSTGRES_TEST_DSN", "PGBOUNCER_DSN"} {
		for _, tc := range recoveryCases {
			t.Run(source+"/"+tc.name, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
				defer cancel()
				schema := fmt.Sprintf("recovery_%d", time.Now().UnixNano())
				d := recoveryDB{t, ctx, fixturePool(t, source), schema}
				d.exec("CREATE SCHEMA " + schema)
				defer func() {
					cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
					defer stop()
					if _, err := d.pool.Exec(cleanup, "DROP SCHEMA "+schema+" CASCADE"); err != nil {
						t.Error(err)
					}
				}()
				tc.lease(d)
				tc.relay(d, source)
			})
		}
	}
}

// Wait for a real row lock conflict, then expire the same generation before
// releasing the lock. The waiting transaction must roll back its domain write.
func (d recoveryDB) expireWhileBlocked(table, until string, finish func() error) {
	t, ctx := d.t, d.ctx
	t.Helper()
	tx, err := d.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SELECT 1 FROM "+table+" FOR UPDATE"); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- finish() }()
	for {
		var blocked bool
		if err := tx.QueryRow(ctx, "SELECT EXISTS (SELECT FROM pg_stat_activity WHERE datname=current_database() AND pg_backend_pid()=ANY(pg_blocking_pids(pid)))").Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		// Refresh pg_stat_activity in case the pool opened another connection.
		if _, err := tx.Exec(ctx, "SELECT pg_stat_clear_snapshot()"); err != nil {
			t.Fatal(err)
		}
		select {
		case err := <-done:
			t.Fatal("finalised without acquiring lock", err)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	if _, err := tx.Exec(ctx, "UPDATE "+table+" SET "+until+"=clock_timestamp()"); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, storage.ErrStaleLease) {
		t.Fatal("expired during lock wait", err)
	}
}

func (c recoveryCase) lease(d recoveryDB) {
	t, ctx, pool := d.t, d.ctx, d.pool
	table := pgx.Identifier{d.schema, "jobs"}
	q := table.Sanitize()
	cols := storage.LeaseColumns{ID: "ticket", Owner: "actor", Status: "phase", Version: "rev", DueAt: "due", Until: "expires"}
	if c.name == "default" {
		cols = storage.LeaseColumns{ID: "id", Status: "status", Version: "version", DueAt: "due_at", Until: "lease_until"}
	}
	extra := ""
	if cols.Owner != "" {
		extra = ",actor text, CHECK ((actor IS NULL)=(expires IS NULL))"
	}
	d.exec(fmt.Sprintf("CREATE TABLE %s (%s %s PRIMARY KEY,%s text NOT NULL,%s bigint NOT NULL DEFAULT 0 CHECK (%s>=0),%s timestamptz NOT NULL DEFAULT now(),%s timestamptz%s)", q, cols.ID, c.idType, cols.Status, cols.Version, cols.Version, cols.DueAt, cols.Until, extra))
	d.exec("CREATE TABLE " + d.schema + ".committed (version bigint PRIMARY KEY)")
	d.exec("INSERT INTO "+q+" ("+cols.ID+","+cols.Status+") VALUES ($1,$2)", workID, c.initial)
	var claim func(string) (storage.OwnedLease, bool, error)
	var finish func(pgx.Tx, storage.OwnedLease) error
	var extend func(storage.OwnedLease) error
	if c.name == "default" {
		s, err := storage.NewLeaseStore(pool, table, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		claim = func(owner string) (storage.OwnedLease, bool, error) {
			l, ok, err := s.ClaimDue(ctx)
			return storage.OwnedLease{Lease: l, Owner: owner, Status: c.initial}, ok, err
		}
		finish = func(tx pgx.Tx, l storage.OwnedLease) error { return s.Finalize(ctx, tx, l.Lease, c.done) }
		extend = func(l storage.OwnedLease) error { _, err := s.Extend(ctx, l.Lease); return err }
	} else {
		rules := map[string]storage.LeaseRule{
			c.initial: {OnExpiry: c.verify, Next: []string{c.verify, c.done}},
			c.verify:  {OnExpiry: c.verify, Next: []string{c.done}},
		}
		if c.name == "review" {
			rules[c.verify] = storage.LeaseRule{OnExpiry: c.verify, Next: []string{c.initial, c.done}}
		}
		s, err := storage.NewLeaseWorkflow(pool, table, time.Minute, cols, rules)
		if err != nil {
			t.Fatal(err)
		}
		claim = func(owner string) (storage.OwnedLease, bool, error) { return s.ClaimDue(ctx, owner) }
		finish = func(tx pgx.Tx, l storage.OwnedLease) error { return s.Finalize(ctx, tx, l, c.done) }
		extend = func(l storage.OwnedLease) error { _, err := s.Extend(ctx, l); return err }
	}
	type result struct {
		l   storage.OwnedLease
		ok  bool
		err error
	}
	race := func(want int64, status string) storage.OwnedLease {
		t.Helper()
		start := make(chan struct{})
		ch := make(chan result, 2)
		for _, worker := range []string{"alpha", "beta"} {
			go func() { <-start; l, ok, err := claim(worker); ch <- result{l, ok, err} }()
		}
		close(start)
		a, b := <-ch, <-ch
		if a.err != nil || b.err != nil || a.ok == b.ok {
			t.Fatal("non-exclusive claim", a, b)
		}
		if !a.ok {
			a = b
		}
		if a.l.ID != workID || a.l.Version != want || a.l.Status != status {
			t.Fatal("wrong generation", a.l)
		}
		return a.l
	}
	commit := func(l storage.OwnedLease) error {
		return pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, "INSERT INTO "+d.schema+".committed VALUES ($1)", l.Version); err != nil {
				return err
			}
			return finish(tx, l)
		})
	}
	first := race(1, c.initial)
	if c.name != "default" {
		wrong := first
		wrong.Owner = "another-owner"
		if !errors.Is(extend(wrong), storage.ErrStaleLease) || !errors.Is(commit(wrong), storage.ErrStaleLease) {
			t.Fatal("wrong owner wrote at current version")
		}
	}
	d.expireWhileBlocked(q, cols.Until, func() error { return commit(first) })
	if !errors.Is(extend(first), storage.ErrStaleLease) || !errors.Is(commit(first), storage.ErrStaleLease) {
		t.Fatal("expired owner wrote")
	}
	second := race(2, c.verify)
	stale := second
	stale.Version = first.Version
	if !errors.Is(extend(stale), storage.ErrStaleLease) {
		t.Fatal("stale extension")
	}
	// Race the late result against the current transaction, including domain writes.
	ch := make(chan error, 1)
	go func() { ch <- commit(stale) }()
	current := commit(second)
	if old := <-ch; !errors.Is(old, storage.ErrStaleLease) || current != nil {
		t.Fatalf("stale=%v current=%v", old, current)
	}
	d.count("SELECT count(*) FROM "+d.schema+".committed WHERE version=1", 0)
	d.count("SELECT count(*) FROM "+d.schema+".committed WHERE version=2", 1)
	if _, ok, err := claim("gamma"); ok || err != nil {
		t.Fatal("reclaimed terminal work", err)
	}
}

func (c recoveryCase) open(d recoveryDB) *outbox.Store {
	cfg := outbox.Config{Table: pgx.Identifier{d.schema, "events"}, Lease: time.Minute, PublishTimeout: 40 * time.Second, Backoff: time.Second, MaxBackoff: time.Minute, MaxAttempts: 1}
	var s *outbox.Store
	var err error
	if c.name == "default" {
		s, err = outbox.New(d.pool, cfg)
	} else {
		s, err = outbox.NewMapped(d.pool, cfg, c.events)
	}
	if err != nil {
		d.t.Fatal(err)
	}
	return s
}

// Leave a durable consumer receipt, then terminate without allowing the
// relay to mark delivery. This subprocess is never handed a production DSN.
func TestRecoveryPublisherExit(t *testing.T) {
	schema := os.Getenv("GORTEXA_RECOVERY_FIXTURE")
	if schema == "" {
		return
	}
	source := os.Getenv("GORTEXA_RECOVERY_SOURCE")
	if !regexp.MustCompile("^recovery_[0-9]+$").MatchString(schema) || (source != "PGBOUNCER_DSN" && source != "POSTGRES_TEST_DSN") {
		t.Fatal("invalid fixture")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	d := recoveryDB{t, ctx, fixturePool(t, source), schema}
	for _, tc := range recoveryCases {
		if tc.name != os.Getenv("GORTEXA_RECOVERY_CASE") {
			continue
		}
		_, err := tc.open(d).Dispatch(ctx, func(ctx context.Context, m outbox.Message) error {
			if m.ID != workID || m.Key != "group" || string(m.Payload) != "{}" {
				return errors.New("unexpected message")
			}
			d.exec("INSERT INTO "+schema+".receipts VALUES ($1)", m.ID)
			os.Exit(73)
			return nil
		})
		t.Fatal("publish did not interrupt process", err)
	}
	t.Fatal("unknown fixture")
}

func (c recoveryCase) relay(d recoveryDB, source string) {
	t, ctx, pool := d.t, d.ctx, d.pool
	s := c.open(d)
	q := d.schema + ".events"
	if c.name == "default" {
		d.exec(s.Schema())
	} else {
		payload := "bytea"
		if c.events.JSONB {
			payload = "jsonb"
		}
		d.exec("CREATE TABLE " + q + " (n bigint GENERATED ALWAYS AS IDENTITY UNIQUE,ticket " + c.idType + " PRIMARY KEY,subject text NOT NULL,data " + payload + " NOT NULL,phase text NOT NULL,tries int NOT NULL DEFAULT 0,rev bigint NOT NULL DEFAULT 0,due timestamptz NOT NULL DEFAULT now(),expires timestamptz,sent timestamptz)")
	}
	d.exec("CREATE TABLE " + d.schema + ".receipts (id text PRIMARY KEY)")
	enqueue := func(id string) {
		t.Helper()
		if err := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			return s.Enqueue(ctx, tx, outbox.Message{ID: id, Key: "group", Payload: []byte("{}")})
		}); err != nil {
			t.Fatal(err)
		}
	}
	enqueue(workID)
	enqueue(nextID)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestRecoveryPublisherExit$")
	cmd.Env = append(os.Environ(), "GORTEXA_RECOVERY_FIXTURE="+d.schema, "GORTEXA_RECOVERY_CASE="+c.name, "GORTEXA_RECOVERY_SOURCE="+source)
	var exit *exec.ExitError
	if err := cmd.Run(); !errors.As(err, &exit) || exit.ExitCode() != 73 {
		t.Fatal("expected exit after publishing", err)
	}
	d.count("SELECT count(*) FROM "+d.schema+".receipts", 1)
	offline := errors.New("offline")
	check := func(want string, failure error) {
		t.Helper()
		var got string
		ran, err := s.Dispatch(ctx, func(ctx context.Context, m outbox.Message) error {
			got = m.ID
			if got != want || string(m.Payload) != "{}" {
				t.Fatal("unexpected replay", got)
			}
			if failure != nil {
				return failure
			}
			tag, err := pool.Exec(ctx, "INSERT INTO "+d.schema+".receipts VALUES ($1) ON CONFLICT DO NOTHING", m.ID)
			if err != nil || ((tag.RowsAffected() == 0) != (m.ID == workID)) {
				t.Fatal("deduplication", err)
			}
			return nil
		})
		if ran != (want != "") || got != want || !errors.Is(err, failure) {
			t.Fatalf("dispatch %q want %q: %v", got, want, err)
		}
	}
	check("", nil)
	expire := func() {
		d.exec("UPDATE " + q + " SET " + c.events.Until + "=clock_timestamp()-interval '1 second' WHERE " + c.events.Until + " IS NOT NULL")
	}
	expire()
	// An older relay finishes after takeover. Its failure cannot park a
	// successor's generation, even if the state has returned to pending.
	start, release := make(chan struct{}), make(chan struct{})
	started := make(chan string, 2)
	type outcome struct {
		ran bool
		err error
	}
	results := make(chan outcome, 2)
	for range 2 {
		go func() {
			<-start
			ran, err := s.Dispatch(ctx, func(send context.Context, m outbox.Message) error {
				started <- m.ID
				select {
				case <-send.Done():
					return send.Err()
				case <-release:
					return offline
				}
			})
			results <- outcome{ran, err}
		}()
	}
	close(start)
	select {
	case id := <-started:
		if id != workID {
			t.Fatal("wrong lease")
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	select {
	case id := <-started:
		t.Fatal("concurrent publication", id)
	case r := <-results:
		if r.ran || r.err != nil {
			t.Fatal("losing relay", r)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	check("", nil)
	expire()
	check(workID, offline)
	if p, k, err := s.Counts(ctx); p != 1 || k != 1 || err != nil {
		t.Fatal(p, k, err)
	}
	if c.events.SkipParked {
		check(nextID, nil)
	} else {
		check("", nil)
	}
	if ok, err := s.Redrive(ctx, workID); !ok || err != nil {
		t.Fatal("redrive", err)
	}
	close(release)
	r := <-results
	if err := r.err; !r.ran || !errors.Is(err, outbox.ErrStale) || !errors.Is(err, offline) {
		t.Fatal("old publisher overwrote redrive", err)
	}
	check(workID, nil)
	if !c.events.SkipParked {
		check(nextID, nil)
	}
	check("", nil)
	d.count("SELECT count(*) FROM "+d.schema+".receipts", 2)
	d.count("SELECT count(*) FROM "+q+" WHERE "+c.events.Version+"=4", 1)
	if p, k, err := s.Counts(ctx); p != 0 || k != 0 || err != nil {
		t.Fatal("cannot drain", p, k, err)
	}
	var drained int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+q+" WHERE "+c.events.State+" IS DISTINCT FROM $1", c.events.Delivered).Scan(&drained); err != nil || drained != 0 {
		t.Fatal("unsafe rollback", err)
	}
	t.Log("late writes=0, two distinct consumer receipts, queue drained")
}
