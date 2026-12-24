package pghealth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yshengliao/gortexa/health"
)

// Freshness describes evidence for one application watermark in one snapshot.
type Freshness uint8

const (
	Unknown     Freshness = iota // Missing, expired or ambiguous evidence.
	Behind                       // The required write is not yet visible.
	CaughtUp                     // The required write is visible.
	Unsupported                  // The source explicitly lacks the required capability.
)

// MarkerCheck must query the supplied snapshot for a unique marker committed
// with the data. Do not reuse cached results, probe a different connection,
// or infer progress from elapsed time since the last replayed transaction.
// A NULL measurement alone means Unknown, not Unsupported.
type MarkerCheck func(context.Context, Querier) (Freshness, error)

// SnapshotSource begins a transaction pinned to one backend, e.g. a pgxpool.Pool.
type SnapshotSource interface {
	BeginTx(context.Context, pgx.TxOptions) (pgx.Tx, error)
}

// ErrNotFresh indicates that a read was withheld for lack of positive evidence.
var ErrNotFresh = errors.New("replica freshness not established")

func validateSource(db SnapshotSource, timeout time.Duration, check MarkerCheck) error {
	pool, isPool := db.(*pgxpool.Pool)
	if db == nil || isPool && pool == nil || timeout <= 0 || check == nil {
		return errors.New("replica read requires source, timeout and marker check")
	}
	return nil
}

// ReadReplica checks role and marker and runs read in the same read-only,
// repeatable-read transaction. The callback must not end the transaction.
// Use its results only on a nil error. The timeout covers the whole operation.
func ReadReplica(parent context.Context, db SnapshotSource, timeout time.Duration, check MarkerCheck, read func(context.Context, pgx.Tx) error) (Freshness, error) {
	if err := validateSource(db, timeout, check); err != nil {
		return Unknown, err
	}
	if read == nil {
		return Unknown, errors.New("replica read callback required")
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return Unknown, err
	}
	tx, err := db.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return Unknown, fmt.Errorf("begin replica snapshot: %w", err)
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.WithoutCancel(ctx), min(timeout, time.Second))
		defer stop()
		_ = tx.Rollback(cleanup)
	}()
	// Recovery distinguishes a standby from a read-only primary. The second
	// check verifies that the source honoured the requested transaction mode.
	var recovery, readOnly bool
	if err := tx.QueryRow(ctx, roleQuery).Scan(&recovery, &readOnly); err != nil {
		return Unknown, fmt.Errorf("replica role: %w", err)
	}
	if !recovery || !readOnly {
		return Unknown, ErrNotFresh
	}
	result, err := check(ctx, tx)
	if err != nil {
		return Unknown, fmt.Errorf("replica marker: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return Unknown, err
	}
	switch result {
	case Behind, Unsupported:
		return result, ErrNotFresh
	case CaughtUp:
	default:
		return Unknown, ErrNotFresh
	}
	if err := read(ctx, tx); err != nil {
		return CaughtUp, fmt.Errorf("replica read: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return Unknown, err
	}
	if err := tx.Commit(ctx); err != nil {
		return Unknown, fmt.Errorf("finish replica snapshot: %w", err)
	}
	return CaughtUp, nil
}

// FreshReplicaReadiness reports Unhealthy on any uncertainty. It does not
// authorise future reads on another snapshot. Use ReadReplica for each read.
func FreshReplicaReadiness(db SnapshotSource, timeout time.Duration, check MarkerCheck) (health.Check, error) {
	if err := validateSource(db, timeout, check); err != nil {
		return nil, err
	}
	return func(ctx context.Context) health.State {
		_, err := ReadReplica(ctx, db, timeout, check, func(context.Context, pgx.Tx) error { return nil })
		if err != nil {
			return health.Unhealthy
		}
		return health.Healthy
	}, nil
}
