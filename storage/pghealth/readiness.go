// Package pghealth adds optional PostgreSQL probes to the health registry.
package pghealth

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yshengliao/gortexa/health"
)

const roleQuery = "SELECT pg_catalog.pg_is_in_recovery(), pg_catalog.current_setting('transaction_read_only')::boolean"

type Options struct {
	Timeout       time.Duration
	RequireWriter bool
	// Saturation is the acquired fraction of pool capacity at which readiness
	// degrades. Zero defaults to 90 percent. The probe excludes its own slot.
	Saturation float64
}

// Querier is the part of a store needed to probe a PostgreSQL session.
// Use a concurrency-safe pool or store, never a shared pgx.Conn or pgx.Tx.
// Implementations must honour cancellation and release resources on Scan.
type Querier interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

// Readiness checks the session executing the probe, including on a
// transaction-mode pooler. A positive check cannot guarantee that a later
// transaction sees the same backend or has permission to write every table.
func Readiness(pool *pgxpool.Pool, opts Options) (health.Check, error) {
	return ReadinessFrom(pool, opts)
}

// ReadinessFrom accepts a store without requiring access to its pool.
// Saturation is available only when the store also offers pgxpool's Stat.
func ReadinessFrom(db Querier, opts Options) (health.Check, error) {
	return readiness(db, opts, false)
}

// ReplicaReadiness requires a read-only session on a server in recovery.
// A read-only primary is not a replica, even if the endpoint permits reads.
// This does not measure replay freshness. RequireWriter must be false.
func ReplicaReadiness(db Querier, opts Options) (health.Check, error) {
	return readiness(db, opts, true)
}

func readiness(db Querier, opts Options, replica bool) (health.Check, error) {
	pool, isPool := db.(*pgxpool.Pool)
	stats, canMeasure := db.(interface{ Stat() *pgxpool.Stat })
	if db == nil || isPool && pool == nil || opts.Timeout <= 0 || replica && opts.RequireWriter ||
		math.IsNaN(opts.Saturation) || opts.Saturation < 0 || opts.Saturation > 1 || opts.Saturation != 0 && !canMeasure {
		return nil, errors.New("pghealth: invalid source, role, timeout or saturation")
	}
	if opts.Saturation == 0 {
		opts.Saturation = 0.9
	}
	return func(parent context.Context) health.State {
		ctx, cancel := context.WithTimeout(parent, opts.Timeout)
		defer cancel()
		var busy bool
		if canMeasure {
			s := stats.Stat()
			if s == nil {
				return health.Unhealthy
			}
			busy = float64(s.AcquiredConns()) >= float64(s.MaxConns())*opts.Saturation
		}
		var recovery, readOnly bool
		err := db.QueryRow(ctx, roleQuery).Scan(&recovery, &readOnly)
		if err != nil || ctx.Err() != nil || replica && (!recovery || !readOnly) || opts.RequireWriter && (recovery || readOnly) {
			return health.Unhealthy
		}
		if busy {
			return health.Degraded
		}
		return health.Healthy
	}, nil
}

// PoolStats returns a local gauge source for sli.Config.Pool.
// It never acquires a connection, even when the pool is exhausted.
func PoolStats(pool *pgxpool.Pool) func() (int32, int32) {
	return func() (int32, int32) {
		s := pool.Stat()
		return s.AcquiredConns(), s.MaxConns()
	}
}
