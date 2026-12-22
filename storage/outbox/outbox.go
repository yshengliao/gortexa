// Package outbox relays committed PostgreSQL messages at least once.
package outbox

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Config struct {
	Table                 pgx.Identifier
	Lease, PublishTimeout time.Duration
	MaxAttempts           int
	Backoff, MaxBackoff   time.Duration
}

type Message struct {
	ID string
	// Non-empty keys preserve enqueue order within that key. A parked message
	// blocks its successors until redriven. IDs must never be reused.
	Key     string
	Payload []byte
}

type Store struct {
	pool  *pgxpool.Pool
	table string
	cfg   Config
}

func New(pool *pgxpool.Pool, c Config) (*Store, error) {
	if pool == nil || len(c.Table) < 1 || len(c.Table) > 2 || c.PublishTimeout <= 0 || c.Lease.Microseconds() <= c.PublishTimeout.Microseconds() || c.MaxAttempts < 1 || c.MaxAttempts > 1_000_000 || c.Backoff < time.Microsecond || c.MaxBackoff < c.Backoff {
		return nil, errors.New("outbox: require pool, table, bounded retries and publish timeout shorter than lease")
	}
	for _, part := range c.Table {
		if part == "" || len(part) > 63 || strings.ContainsRune(part, 0) {
			return nil, errors.New("outbox: invalid table")
		}
	}
	return &Store{pool: pool, table: c.Table.Sanitize(), cfg: c}, nil
}

// Schema returns the table DDL for a caller-managed migration. Add indexes
// for pending due times and (ordering_key, seq) as the workload requires.
func (s *Store) Schema() string {
	return `CREATE TABLE ` + s.table + ` (
 seq bigint GENERATED ALWAYS AS IDENTITY UNIQUE,
 id text PRIMARY KEY, ordering_key text NOT NULL, payload bytea NOT NULL,
 state text NOT NULL DEFAULT 'pending' CHECK (state IN ('pending','parked','delivered')),
 attempts integer NOT NULL DEFAULT 0, version bigint NOT NULL DEFAULT 0,
 due_at timestamptz NOT NULL DEFAULT clock_timestamp(), lease_until timestamptz,
 delivered_at timestamptz,
 CHECK ((state='delivered')=(delivered_at IS NOT NULL)))`
}

// Enqueue belongs in the same transaction as the business write. Acquire
// multiple ordering keys in a consistent order to avoid deadlocks.
func (s *Store) Enqueue(ctx context.Context, tx pgx.Tx, m Message) error {
	if tx == nil || m.ID == "" || m.Payload == nil {
		return errors.New("outbox: transaction, ID and payload required")
	}
	if m.Key != "" {
		// Allocate the sequence only once the previous writer for this key has
		// committed. Hash collisions only serialise unrelated writers.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`, "gortexa.outbox/"+s.table+"/"+m.Key); err != nil {
			return fmt.Errorf("outbox order: %w", err)
		}
	}
	_, err := tx.Exec(ctx, "INSERT INTO "+s.table+" (id,ordering_key,payload) VALUES ($1,$2,$3)", m.ID, m.Key, m.Payload)
	if err != nil {
		return fmt.Errorf("enqueue: %w", err)
	}
	return nil
}

var ErrStale = errors.New("outbox: lost claim")

// Dispatch claims at most one row and releases the connection before I/O.
// It returns false when nothing was claimed. A failed publish is recorded
// with backoff or parked and returned to the caller. Continue polling for
// unrelated keys. Publishers must honour ctx and deduplicate by message ID.
func (s *Store) Dispatch(ctx context.Context, publish func(context.Context, Message) error) (bool, error) {
	if publish == nil {
		return false, errors.New("outbox: publisher required")
	}
	deadline := time.Now().Add(s.cfg.PublishTimeout)
	var m Message
	var seq, version int64
	var attempts int
	err := s.pool.QueryRow(ctx, `WITH candidate AS (
  SELECT q.seq FROM `+s.table+` q
  WHERE q.state='pending' AND q.due_at<=clock_timestamp()
   AND (q.lease_until IS NULL OR q.lease_until<=clock_timestamp())
   AND (q.ordering_key='' OR NOT EXISTS (
    SELECT 1 FROM `+s.table+` prior WHERE prior.ordering_key=q.ordering_key
     AND prior.seq<q.seq AND prior.state<>'delivered'))
  ORDER BY q.due_at,q.seq LIMIT 1 FOR UPDATE OF q SKIP LOCKED
 ) UPDATE `+s.table+` w SET version=w.version+1,
 lease_until=clock_timestamp()+$1::bigint * interval '1 microsecond'
 FROM candidate WHERE w.seq=candidate.seq
 RETURNING w.id,w.ordering_key,w.payload,w.seq,w.version,w.attempts`, s.cfg.Lease.Microseconds()).Scan(&m.ID, &m.Key, &m.Payload, &seq, &version, &attempts)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("outbox claim: %w", err)
	}
	send, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	if err := send.Err(); err != nil {
		return true, err
	}
	failure := publish(send, m)
	cancel()
	state := "delivered"
	var delay time.Duration
	if failure != nil {
		state = "parked"
		if attempts+1 < s.cfg.MaxAttempts {
			state = "pending"
			delay = s.cfg.Backoff
			for i := 0; i < attempts && delay < s.cfg.MaxBackoff; i++ {
				delay += min(delay, s.cfg.MaxBackoff-delay)
			}
		}
	}
	tag, err := s.pool.Exec(ctx, `WITH locked AS MATERIALIZED (
 SELECT seq,lease_until FROM `+s.table+` WHERE seq=$1 AND version=$2 AND state='pending' FOR UPDATE
 ) UPDATE `+s.table+` w SET state=$3,lease_until=NULL,attempts=w.attempts+1,
 due_at=clock_timestamp()+$4::bigint * interval '1 microsecond',
 delivered_at=CASE WHEN $3='delivered' THEN clock_timestamp() END
 FROM locked WHERE w.seq=locked.seq AND locked.lease_until>clock_timestamp()`, seq, version, state, delay.Microseconds())
	if err != nil {
		return true, errors.Join(failure, fmt.Errorf("outbox finish: %w", err))
	}
	if tag.RowsAffected() != 1 {
		return true, errors.Join(failure, ErrStale)
	}
	return true, failure
}

// Counts is for a periodic background refresh, outside the scrape path.
func (s *Store) Counts(ctx context.Context) (pending, parked int64, err error) {
	err = s.pool.QueryRow(ctx, "SELECT count(*) FILTER (WHERE state='pending'),count(*) FILTER (WHERE state='parked') FROM "+s.table+" WHERE state<>'delivered'").Scan(&pending, &parked)
	return
}

// Parked returns IDs without exposing stored payloads.
func (s *Store) Parked(ctx context.Context, limit int) ([]string, error) {
	if limit < 1 || limit > 1000 {
		return nil, errors.New("outbox: limit outside 1..1000")
	}
	rows, err := s.pool.Query(ctx, "SELECT id FROM "+s.table+" WHERE state='parked' ORDER BY seq LIMIT $1", limit)
	if err != nil {
		return nil, fmt.Errorf("list parked: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (s *Store) Redrive(ctx context.Context, id string) (bool, error) {
	tag, err := s.pool.Exec(ctx, "UPDATE "+s.table+" SET state='pending',attempts=0,due_at=clock_timestamp() WHERE state='parked' AND id=$1", id)
	return tag.RowsAffected() == 1, err
}

// Prune deletes a bounded number of delivered rows only.
func (s *Store) Prune(ctx context.Context, age time.Duration, limit int) (int64, error) {
	if age < time.Microsecond || limit < 1 || limit > 10000 {
		return 0, errors.New("outbox: positive retention and limit within 1..10000 required")
	}
	tag, err := s.pool.Exec(ctx, `DELETE FROM `+s.table+` WHERE seq IN (
 SELECT seq FROM `+s.table+` WHERE state='delivered'
 AND delivered_at<=clock_timestamp()-$1::bigint * interval '1 microsecond'
 ORDER BY delivered_at,seq LIMIT $2 FOR UPDATE SKIP LOCKED)`, age.Microseconds(), limit)
	return tag.RowsAffected(), err
}
