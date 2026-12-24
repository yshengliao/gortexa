package storage

import (
	"context"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yshengliao/gortexa/storage/internal/pgmapping"
)

// LeaseColumns maps the work table. ID is a unique text or UUID primary key.
// Owner (text) and Until (timestamptz) are NULL together on unclaimed rows.
// Status (text), Version (bigint starting at zero) and DueAt are required.
// Enforce CHECK (version >= 0) and CHECK ((owner IS NULL) = (until IS NULL))
// with the corresponding column names. Inconsistent rows cannot be claimed.
type LeaseColumns struct {
	ID, Owner, Status, Version, DueAt, Until string
}

// LeaseRule describes one claimable state. OnExpiry must be claimable and
// describe verification work, never permission to repeat an external call.
// A Next target with no rule is terminal.
type LeaseRule struct {
	OnExpiry string
	Next     []string
}

// OwnedLease identifies one generation. Pass the returned value unchanged.
type OwnedLease struct {
	Lease
	Owner, Status string
}

// LeaseWorkflow is for services with their own table and state transitions.
// All writers must advance the version on reassignment, even if an owner
// later returns. Never reset a version or reuse a ticket.
type LeaseWorkflow struct {
	pool                           *pgxpool.Pool
	micros                         int64
	states, expired                []string
	edges                          map[string][]string
	initial, claim, extend, finish string
}

// NewLeaseWorkflow snapshots rules and compiles identifiers once at startup.
func NewLeaseWorkflow(pool *pgxpool.Pool, table pgx.Identifier, ttl time.Duration, c LeaseColumns, rules map[string]LeaseRule) (*LeaseWorkflow, error) {
	base, err := NewLeaseStore(pool, table, ttl)
	if err != nil {
		return nil, err
	}
	names, err := pgmapping.Columns(base.table, map[string]string{"id": c.ID, "owner": c.Owner, "status": c.Status, "version": c.Version, "due": c.DueAt, "until": c.Until})
	if err != nil {
		return nil, err
	}
	if len(rules) == 0 {
		return nil, errors.New("lease rules required")
	}
	s := &LeaseWorkflow{pool: pool, micros: base.micros, edges: make(map[string][]string, len(rules))}
	for from, rule := range rules {
		if _, ok := rules[rule.OnExpiry]; !ok || !pgmapping.Valid(from) || len(rule.Next) == 0 {
			return nil, errors.New("invalid lease state or expiry target")
		}
		for i, to := range rule.Next {
			if !pgmapping.Valid(to) || slices.Contains(rule.Next[:i], to) {
				return nil, errors.New("invalid or duplicate lease transition")
			}
		}
		s.states = append(s.states, from)
		s.expired = append(s.expired, rule.OnExpiry)
		s.edges[from] = slices.Clone(rule.Next)
	}
	const returning = " RETURNING w.@id@::text,w.@version@,w.@until@,w.@owner@,w.@status@"
	const reserve = `UPDATE @table@ AS w SET @owner@=$1,@version@=w.@version@+1,
 @until@=clock_timestamp()+$2::bigint * interval '1 microsecond'`
	s.initial = names.Replace(reserve + `
 WHERE w.@status@=ANY($3::text[]) AND w.@id@=$4 AND w.@version@=0
 AND w.@owner@ IS NULL AND w.@until@ IS NULL AND w.@due@<=clock_timestamp()` + returning)
	s.claim = names.Replace(`WITH candidate AS (
 SELECT q.@id@ AS ticket,CASE WHEN q.@until@ IS NULL THEN q.@status@ ELSE r.expired END AS target
 FROM @table@ q JOIN unnest($3::text[],$4::text[]) AS r(state,expired) ON r.state=q.@status@
 WHERE q.@due@<=clock_timestamp() AND ((q.@until@ IS NULL AND q.@owner@ IS NULL)
 OR (q.@until@<=clock_timestamp() AND q.@owner@ IS NOT NULL))
 ORDER BY q.@due@,q.@id@ LIMIT 1 FOR UPDATE OF q SKIP LOCKED
 ) ` + reserve + `,@status@=candidate.target FROM candidate WHERE w.@id@=candidate.ticket` + returning)
	const locked = `WITH locked AS MATERIALIZED (
 SELECT @id@ AS ticket,@until@ AS expires FROM @table@
 WHERE @id@=$1 AND @version@=$2 AND @owner@=$3 AND @status@=$4 FOR UPDATE
 ) UPDATE @table@ w SET `
	const guard = " FROM locked WHERE w.@id@=locked.ticket AND locked.expires>clock_timestamp()"
	s.extend = names.Replace(locked + `@until@=GREATEST(w.@until@,clock_timestamp()+$5::bigint * interval '1 microsecond')` + guard + returning)
	s.finish = names.Replace(locked + "@status@=$5,@owner@=NULL,@until@=NULL" + guard)
	return s, nil
}

func scanOwned(row pgx.Row) (OwnedLease, error) {
	var l OwnedLease
	err := row.Scan(&l.ID, &l.Version, &l.Until, &l.Owner, &l.Status)
	if errors.Is(err, pgx.ErrNoRows) {
		return OwnedLease{}, ErrStaleLease
	}
	if err != nil {
		return OwnedLease{}, leaseError("read owned lease", err)
	}
	return l, nil
}

// InitialClaim runs in the inserting transaction. Commit before provider I/O.
func (s *LeaseWorkflow) InitialClaim(ctx context.Context, tx pgx.Tx, id, owner string) (OwnedLease, error) {
	if tx == nil || !pgmapping.Valid(id) || !pgmapping.Valid(owner) {
		return OwnedLease{}, errors.New("transaction, ticket and owner required")
	}
	return scanOwned(tx.QueryRow(ctx, s.initial, owner, s.micros, s.states, id))
}

// ClaimDue atomically changes expired work to its verification state.
func (s *LeaseWorkflow) ClaimDue(ctx context.Context, owner string) (OwnedLease, bool, error) {
	if !pgmapping.Valid(owner) {
		return OwnedLease{}, false, errors.New("lease owner required")
	}
	l, err := scanOwned(s.pool.QueryRow(ctx, s.claim, owner, s.micros, s.states, s.expired))
	if errors.Is(err, ErrStaleLease) {
		return OwnedLease{}, false, nil
	}
	return l, err == nil, err
}

// Extend renews a live claim without advancing its generation.
func (s *LeaseWorkflow) Extend(ctx context.Context, l OwnedLease) (OwnedLease, error) {
	if _, ok := s.edges[l.Status]; !ok || !pgmapping.Valid(l.Owner) || l.Version < 1 {
		return OwnedLease{}, ErrStaleLease
	}
	return scanOwned(s.pool.QueryRow(ctx, s.extend, l.ID, l.Version, l.Owner, l.Status, s.micros))
}

// Finalize releases ownership in the caller's transaction. Roll back all
// domain writes on failure. DueAt is unchanged. For backoff, update it
// in the same transaction before calling Finalize.
func (s *LeaseWorkflow) Finalize(ctx context.Context, tx pgx.Tx, l OwnedLease, to string) error {
	if tx == nil || !slices.Contains(s.edges[l.Status], to) {
		return errors.New("transaction and allowed lease transition required")
	}
	if !pgmapping.Valid(l.Owner) || l.Version < 1 {
		return ErrStaleLease
	}
	tag, err := tx.Exec(ctx, s.finish, l.ID, l.Version, l.Owner, l.Status, to)
	if err != nil {
		return leaseError("finish owned lease", err)
	}
	if tag.RowsAffected() != 1 {
		return ErrStaleLease
	}
	return nil
}
