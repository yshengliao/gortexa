// Package pghealth adds optional PostgreSQL probes to the health registry.
package pghealth

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yshengliao/gortexa/health"
)

type Options struct {
	Timeout       time.Duration
	RequireWriter bool
	// Saturation is the acquired fraction of pool capacity at which readiness
	// degrades. Zero defaults to 90 percent. The probe excludes its own slot.
	Saturation float64
}

// Readiness checks the session executing the probe, including on a
// transaction-mode pooler. A positive check cannot guarantee that a later
// transaction sees the same backend or has permission to write every table.
func Readiness(pool *pgxpool.Pool, opts Options) (health.Check, error) {
	if opts.Saturation == 0 {
		opts.Saturation = 0.9
	}
	if pool == nil || opts.Timeout <= 0 || math.IsNaN(opts.Saturation) || opts.Saturation <= 0 || opts.Saturation > 1 {
		return nil, errors.New("pghealth: invalid pool, timeout or saturation")
	}
	return func(parent context.Context) health.State {
		ctx, cancel := context.WithTimeout(parent, opts.Timeout)
		defer cancel()
		stats := pool.Stat()
		busy := float64(stats.AcquiredConns()) >= float64(stats.MaxConns())*opts.Saturation
		conn, err := pool.Acquire(ctx)
		if err != nil {
			return health.Unhealthy
		}
		defer conn.Release()
		var writable bool
		err = conn.QueryRow(ctx, "SELECT NOT pg_is_in_recovery() AND NOT current_setting('transaction_read_only')::boolean").Scan(&writable)
		if err != nil || ctx.Err() != nil || opts.RequireWriter && !writable {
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
