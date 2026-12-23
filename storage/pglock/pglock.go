// Package pglock coordinates PostgreSQL advisory locks. Use RunTx through
// transaction poolers. A SessionGroup requires a dedicated session pool.
package pglock

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

type LockKey struct{ Namespace, Name string }

var (
	ErrLockLost = errors.New("pglock: session lock lost")
	errInvalid  = errors.New("pglock: invalid key, callback or pool configuration")
)

func (k LockKey) id() (int64, error) {
	if k.Namespace == "" || k.Name == "" || strings.ContainsRune(k.Namespace, 0) || strings.ContainsRune(k.Name, 0) {
		return 0, errInvalid
	}
	digest := sha256.Sum256([]byte(k.Namespace + "\x00" + k.Name))
	return int64(binary.BigEndian.Uint64(digest[:8])), nil
}

// LockTx waits for the PostgreSQL bigint advisory lock in an existing
// transaction. The earlier of ctx's deadline and wait bounds the attempt.
// On contention, also bound the server wait with a transaction-local
// lock_timeout. Preserve a stricter setting and restore it on success.
// The caller owns the transaction and must roll it back on error. Cancellation
// can abort the statement or close the connection. A successful lock lasts
// until the transaction ends, not just until wait elapses.
func LockTx(ctx context.Context, tx pgx.Tx, id int64, wait time.Duration) error {
	if tx == nil || wait <= 0 {
		return errors.New("pglock: transaction and positive wait required")
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	var acquired bool
	if err := tx.QueryRow(ctx, "SELECT pg_catalog.pg_try_advisory_xact_lock($1::bigint)", id).Scan(&acquired); err != nil {
		return fmt.Errorf("pglock: try transaction lock: %w", err)
	}
	if acquired {
		return ctx.Err()
	}
	// pg_settings reports lock_timeout in milliseconds, including zero
	// (unlimited). Never set zero for a sub-millisecond remaining budget.
	var original int64
	if err := tx.QueryRow(ctx, "SELECT setting::bigint FROM pg_catalog.pg_settings WHERE name='lock_timeout'").Scan(&original); err != nil {
		return fmt.Errorf("pglock: read lock timeout: %w", err)
	}
	deadline, _ := ctx.Deadline()
	limit := min(time.Until(deadline).Milliseconds(), int64(math.MaxInt32))
	if limit < 1 {
		return context.DeadlineExceeded
	}
	changed := original == 0 || original > limit
	set := func(ms int64) error {
		_, err := tx.Exec(ctx, "SELECT pg_catalog.set_config('lock_timeout',$1,true)", strconv.FormatInt(ms, 10))
		return err
	}
	if changed {
		if err := set(limit); err != nil {
			return fmt.Errorf("pglock: set lock timeout: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, "SELECT pg_catalog.pg_advisory_xact_lock($1::bigint)", id); err != nil {
		if e, ok := errors.AsType[*pgconn.PgError](err); ok && e.Code == "55P03" {
			return fmt.Errorf("pglock: %w: %w", context.DeadlineExceeded, err)
		}
		return fmt.Errorf("pglock: wait for transaction lock: %w", err)
	}
	if changed {
		if err := set(original); err != nil {
			return fmt.Errorf("pglock: restore lock timeout: %w", err)
		}
	}
	return ctx.Err()
}

// RunTx attempts one transaction-scoped lock. A busy key returns false,nil.
// The transaction ends before the connection returns to the pool.
func RunTx(ctx context.Context, pool *pgxpool.Pool, key LockKey, fn func(pgx.Tx) error) (bool, error) {
	id, err := key.id()
	if err != nil || pool == nil || fn == nil {
		return false, errInvalid
	}
	var ran bool
	err = pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
		if err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock($1::bigint)", id).Scan(&ran); err != nil {
			return fmt.Errorf("pglock: acquire transaction lock: %w", err)
		}
		if !ran {
			return nil
		}
		return fn(tx)
	})
	return ran, err
}

type Options struct {
	// Confirm only for direct PostgreSQL or a session-affine pooler. Never
	// opt in on a transaction-pooled connection.
	SessionAffinity            bool
	WorkTimeout, CheckInterval time.Duration
}

type flight struct {
	done chan struct{}
	ran  bool
	err  error
}

// SessionGroup coalesces callers within this instance. Use one group per
// dedicated pool and one operation per key. No other code may manipulate
// advisory locks on the group's sessions.
type SessionGroup struct {
	pool   *pgxpool.Pool
	opts   Options
	mu     sync.Mutex
	active map[LockKey]*flight
}

func NewSessionGroup(pool *pgxpool.Pool, opts Options) (*SessionGroup, error) {
	if pool == nil || !opts.SessionAffinity || opts.WorkTimeout <= 0 || opts.CheckInterval <= 0 || opts.CheckInterval >= opts.WorkTimeout {
		return nil, errInvalid
	}
	return &SessionGroup{pool: pool, opts: opts, active: make(map[LockKey]*flight)}, nil
}

// TryRun waits for the shared execution or the caller's own cancellation.
// A cancelled waiter learns nothing about whether work ran. Only false,nil
// means the database lock was busy. Work must honour its own context.
// Lock loss is detected by polling, so protect durable writes with fencing.
func (g *SessionGroup) TryRun(ctx context.Context, key LockKey, fn func(context.Context) error) (bool, error) {
	id, err := key.id()
	if err != nil || fn == nil {
		return false, errInvalid
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	g.mu.Lock()
	f := g.active[key]
	if f == nil {
		f = &flight{done: make(chan struct{})}
		g.active[key] = f
		go func() {
			defer func() {
				if recover() != nil {
					f.err = errors.New("pglock: worker panic")
				}
				g.mu.Lock()
				delete(g.active, key)
				close(f.done)
				g.mu.Unlock()
			}()
			f.err = g.run(id, fn, &f.ran)
		}()
	}
	g.mu.Unlock()
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-f.done:
		return f.ran, f.err
	}
}

func (g *SessionGroup) run(id int64, fn func(context.Context) error, ran *bool) (err error) {
	ctx, stop := context.WithTimeout(context.Background(), g.opts.WorkTimeout)
	defer stop()
	conn, err := g.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("pglock: acquire connection: %w", err)
	}
	safe := false
	defer func() {
		if safe {
			conn.Release()
			return
		}
		// The server may have taken the lock even if the client missed its reply.
		cleanup, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_ = conn.Hijack().Close(cleanup)
	}()
	var held bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1::bigint)", id).Scan(&held); err != nil {
		return fmt.Errorf("pglock: acquire session lock: %w", err)
	}
	if !held {
		safe = true
		return nil
	}
	work, cancel := context.WithCancelCause(ctx)
	done := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		ticker := time.NewTicker(g.opts.CheckInterval)
		defer ticker.Stop()
		for {
			select {
			case <-done:
				return
			case <-work.Done():
				return
			case <-ticker.C:
				ping, finish := context.WithTimeout(work, g.opts.CheckInterval)
				e := conn.Ping(ping)
				finish()
				if e != nil {
					cancel(ErrLockLost)
					return
				}
			}
		}
	}()
	defer func() {
		close(done)
		<-stopped
		cause := context.Cause(work)
		cancel(nil)
		if cause != nil {
			err = errors.Join(err, cause)
		}
		if errors.Is(cause, ErrLockLost) {
			return
		}
		cleanup, finish := context.WithTimeout(context.Background(), time.Second)
		defer finish()
		var released bool
		if e := conn.QueryRow(cleanup, "SELECT pg_advisory_unlock($1::bigint)", id).Scan(&released); e != nil || !released {
			err = errors.Join(err, ErrLockLost)
			return
		}
		safe = true
	}()
	if work.Err() != nil {
		return work.Err()
	}
	*ran = true
	return fn(work)
}
