package storage

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yshengliao/gortexa/apperr"
)

var ErrStaleLease = errors.New("lease expired or ownership changed")

// Lease identifies one claim. Never reuse an ID with a reset version.
type Lease struct {
	ID      string
	Version int64
	Until   time.Time
}

// LeaseStore coordinates pending work in a caller-owned table. Required columns
// are id text primary key, status text, version bigint default 0, due_at
// timestamptz, and nullable lease_until timestamptz. Use NOT NULL on the
// first four columns. PostgreSQL is the only clock for claim decisions.
type LeaseStore struct {
	pool   *pgxpool.Pool
	table  string
	micros int64
}

// NewLeaseStore accepts a table or schema and table as separate identifiers.
func NewLeaseStore(pool *pgxpool.Pool, table pgx.Identifier, ttl time.Duration) (*LeaseStore, error) {
	if pool == nil || len(table) < 1 || len(table) > 2 || ttl < time.Microsecond {
		return nil, errors.New("lease requires a pool, table and positive duration of at least one microsecond")
	}
	for _, part := range table {
		if part == "" || len(part) > 63 || strings.ContainsRune(part, 0) {
			return nil, errors.New("invalid lease table identifier")
		}
	}
	return &LeaseStore{pool: pool, table: table.Sanitize(), micros: ttl.Microseconds()}, nil
}

// A transient database failure is not permission to retry an external call.
// Preserve the driver error for RetryTx and the caller's cancellation status.
func leaseError(op string, err error) error {
	if errors.Is(err, pgx.ErrNoRows) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	if _, ok := errors.AsType[*apperr.Error](err); ok {
		return err
	}
	cat := apperr.CatInternal
	if e, ok := errors.AsType[*pgconn.PgError](err); ok {
		if strings.HasPrefix(e.Code, "08") || strings.HasPrefix(e.Code, "53") ||
			e.Code == "57P01" || e.Code == "57P02" || e.Code == "57P03" ||
			e.Code == "40001" || e.Code == "40P01" {
			cat = apperr.CatUnavailable
		}
	} else if _, ok := errors.AsType[net.Error](err); ok || pgconn.SafeToRetry(err) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		cat = apperr.CatUnavailable
	}
	return apperr.Wrap(cat, op, err)
}

func readLease(row pgx.Row) (Lease, error) {
	var l Lease
	if err := row.Scan(&l.ID, &l.Version, &l.Until); err != nil {
		return Lease{}, leaseError("read claim", err)
	}
	return l, nil
}

// InitialClaim reserves a freshly inserted row in its inserting transaction.
// The transaction must commit before any external call.
func (s *LeaseStore) InitialClaim(ctx context.Context, tx pgx.Tx, id string) (Lease, error) {
	if tx == nil || id == "" {
		return Lease{}, errors.New("transaction and work ID required")
	}
	l, err := readLease(tx.QueryRow(ctx, `UPDATE `+s.table+`
		SET version=1, lease_until=clock_timestamp()+$2::bigint * interval '1 microsecond'
		WHERE id=$1 AND version=0 AND status='pending' AND lease_until IS NULL
		AND due_at<=clock_timestamp() RETURNING id, version, lease_until`, id, s.micros))
	if errors.Is(err, pgx.ErrNoRows) {
		return Lease{}, ErrStaleLease
	}
	return l, err
}

// ClaimDue reserves at most one eligible row and commits before returning.
// No eligible row yields a zero lease, false and a nil error.
func (s *LeaseStore) ClaimDue(ctx context.Context) (Lease, bool, error) {
	l, err := readLease(s.pool.QueryRow(ctx, `WITH candidate AS (
		SELECT id FROM `+s.table+`
		WHERE status='pending' AND due_at<=clock_timestamp()
		AND (lease_until IS NULL OR lease_until<=clock_timestamp())
		ORDER BY due_at,id LIMIT 1 FOR UPDATE SKIP LOCKED
	) UPDATE `+s.table+` AS w SET version=w.version+1,
		lease_until=clock_timestamp()+$1::bigint * interval '1 microsecond'
		FROM candidate WHERE w.id=candidate.id RETURNING w.id,w.version,w.lease_until`, s.micros))
	if errors.Is(err, pgx.ErrNoRows) {
		return Lease{}, false, nil
	}
	return l, err == nil, err
}

// Lock before checking expiry, so time spent waiting for the row lock
// cannot turn an expired claim into a successful write.
func (s *LeaseStore) owned() string {
	return `WITH locked AS MATERIALIZED (
		SELECT id, lease_until FROM ` + s.table + `
		WHERE id=$1 AND version=$2 AND status='pending' FOR UPDATE
	) UPDATE ` + s.table + ` AS w SET `
}

const ownershipGuard = ` FROM locked WHERE w.id=locked.id AND locked.lease_until>clock_timestamp()`

// Extend renews a live claim without changing its fencing version.
func (s *LeaseStore) Extend(ctx context.Context, l Lease) (Lease, error) {
	next, err := readLease(s.pool.QueryRow(ctx, s.owned()+`
		lease_until=GREATEST(w.lease_until,clock_timestamp()+$3::bigint * interval '1 microsecond')`+
		ownershipGuard+` RETURNING w.id,w.version,w.lease_until`, l.ID, l.Version, s.micros))
	if errors.Is(err, pgx.ErrNoRows) {
		return Lease{}, ErrStaleLease
	}
	return next, err
}

// Finalize guards a transition out of pending in the same transaction as
// the caller's domain writes. Roll back the transaction on every error.
func (s *LeaseStore) Finalize(ctx context.Context, tx pgx.Tx, l Lease, status string) error {
	if tx == nil || status == "" || status == "pending" {
		return errors.New("transaction and terminal status required")
	}
	tag, err := tx.Exec(ctx, s.owned()+"status=$3,lease_until=NULL"+ownershipGuard, l.ID, l.Version, status)
	if err != nil {
		return leaseError("finalize claim", err)
	}
	if tag.RowsAffected() != 1 {
		return ErrStaleLease
	}
	return nil
}

// RetryTx retries only database callbacks on a serialization failure or
// deadlock. Perform provider I/O once, outside fn. Ambiguous commit errors
// are never retried. The caller controls the total time budget via ctx.
func RetryTx(ctx context.Context, pool *pgxpool.Pool, fn func(pgx.Tx) error) error {
	if pool == nil || fn == nil {
		return errors.New("pool and transaction callback required")
	}
	for attempt := 0; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := pgx.BeginFunc(ctx, pool, fn)
		if err == nil {
			return nil
		}
		var pgerr *pgconn.PgError
		if attempt >= 2 || !errors.As(err, &pgerr) || (pgerr.Code != "40P01" && pgerr.Code != "40001") {
			return fmt.Errorf("transaction: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond << attempt):
		}
	}
}

// VerifyNext performs a single status lookup outside the transaction.
// An empty status leaves the outcome pending until expiry. Verification
// must never reissue the original side effect. The stale hook is advisory.
func (s *LeaseStore) VerifyNext(ctx context.Context, verify func(context.Context, Lease) (string, error), onStale func(Lease, string)) (bool, error) {
	if verify == nil {
		return false, errors.New("verification callback required")
	}
	l, ok, err := s.ClaimDue(ctx)
	if err != nil || !ok {
		return false, err
	}
	status, err := verify(ctx, l)
	if err != nil {
		return true, fmt.Errorf("verify work: %w", err)
	}
	if status == "" {
		return true, nil
	}
	err = RetryTx(ctx, s.pool, func(tx pgx.Tx) error { return s.Finalize(ctx, tx, l, status) })
	if errors.Is(err, ErrStaleLease) && onStale != nil {
		onStale(l, status)
	}
	return true, err
}
