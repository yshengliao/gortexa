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
	"github.com/yshengliao/gortexa/storage/internal/pgmapping"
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
	pool    *pgxpool.Pool
	table   string
	cfg     Config
	mapping Mapping
	sql     statements
	mapped  bool
}

func New(pool *pgxpool.Pool, c Config) (*Store, error) {
	return newStore(pool, c, defaultMapping, false)
}

func newStore(pool *pgxpool.Pool, c Config, m Mapping, mapped bool) (*Store, error) {
	if pool == nil || len(c.Table) < 1 || len(c.Table) > 2 || c.PublishTimeout <= 0 || c.Lease.Microseconds() <= c.PublishTimeout.Microseconds() || c.MaxAttempts < 1 || c.MaxAttempts > 1_000_000 || c.Backoff < time.Microsecond || c.MaxBackoff < c.Backoff {
		return nil, errors.New("outbox: require pool, table, bounded retries and publish timeout shorter than lease")
	}
	for _, part := range c.Table {
		if part == "" || len(part) > 63 || strings.ContainsRune(part, 0) {
			return nil, errors.New("outbox: invalid table")
		}
	}
	table := c.Table.Sanitize()
	queries, err := compile(table, m)
	if err != nil {
		return nil, err
	}
	if !mapped {
		// Preserve legacy state defaults, column grants and domains over bytea.
		queries.enqueue = "INSERT INTO " + table + " (id,ordering_key,payload) VALUES ($1,$2,$3)"
	}
	return &Store{pool: pool, table: table, cfg: c, mapping: m, sql: queries, mapped: mapped}, nil
}

// Schema returns the table DDL for a caller-managed migration. Add indexes
// for pending due times and (ordering_key, seq) as the workload requires.
// A store opened with NewMapped returns an empty string.
func (s *Store) Schema() string {
	if s.mapped {
		return ""
	}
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
	return s.EnqueueEvent(ctx, tx, Event{Message: m})
}

// EnqueueEvent binds metadata and payload in the caller's transaction.
func (s *Store) EnqueueEvent(ctx context.Context, tx pgx.Tx, m Event) error {
	// QueryExecModeExec cannot infer a JSONB target from []byte. A plain
	// string sends JSON text without a bytea hex prefix.
	var payload any = m.Payload
	if s.mapping.JSONB {
		payload = string(m.Payload)
	}
	args := []any{m.ID, m.Key, payload}
	if s.mapped {
		args = append(args, s.mapping.Pending)
	}
	if s.mapping.EventType != "" {
		if !pgmapping.Valid(m.EventType) || !pgmapping.Valid(m.AggregateType) || !pgmapping.Valid(m.Key) {
			return errors.New("outbox: aggregate key, type and event type required")
		}
		args = append(args, m.AggregateType, m.EventType)
	} else if m.EventType != "" || m.AggregateType != "" {
		return errors.New("outbox: metadata columns not mapped")
	}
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
	tag, err := tx.Exec(ctx, s.sql.enqueue, args...)
	if err != nil {
		return fmt.Errorf("enqueue: %w", err)
	}
	if s.mapped && tag.RowsAffected() != 1 {
		return errors.New("outbox: check payload mapping and insert policy")
	}
	return nil
}

var ErrStale = errors.New("outbox: lost claim")

// Dispatch claims at most one row and releases the connection before I/O.
// It returns false when nothing was claimed. A failed publish is recorded
// with backoff or parked and returned to the caller. Continue polling for
// unrelated keys. Publishers must honour ctx and deduplicate by message ID.
func (s *Store) Dispatch(ctx context.Context, publish func(context.Context, Message) error) (bool, error) {
	if publish == nil || s.mapping.EventType != "" {
		return false, errors.New("outbox: compatible message publisher required")
	}
	return s.DispatchEvent(ctx, func(ctx context.Context, e Event) error { return publish(ctx, e.Message) })
}

// DispatchEvent includes metadata and uses the same lease and retry path as Dispatch.
func (s *Store) DispatchEvent(ctx context.Context, publish func(context.Context, Event) error) (bool, error) {
	if publish == nil {
		return false, errors.New("outbox: publisher required")
	}
	deadline := time.Now().Add(s.cfg.PublishTimeout)
	var m Event
	var seq, version int64
	var attempts int
	fields := []any{&m.ID, &m.Key, &m.Payload, &seq, &version, &attempts}
	if s.mapping.EventType != "" {
		fields = append(fields, &m.AggregateType, &m.EventType)
	}
	err := s.pool.QueryRow(ctx, s.sql.claim, s.cfg.Lease.Microseconds(), s.mapping.Pending, s.mapping.Delivered, s.mapping.SkipParked, s.mapping.Parked).Scan(fields...)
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
	state := s.mapping.Delivered
	var delay time.Duration
	if failure != nil {
		state = s.mapping.Parked
		if attempts+1 < s.cfg.MaxAttempts {
			state = s.mapping.Pending
			delay = s.cfg.Backoff
			for i := 0; i < attempts && delay < s.cfg.MaxBackoff; i++ {
				delay += min(delay, s.cfg.MaxBackoff-delay)
			}
		}
	}
	tag, err := s.pool.Exec(ctx, s.sql.finish, seq, version, state, delay.Microseconds(), s.mapping.Pending, s.mapping.Delivered)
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
	err = s.pool.QueryRow(ctx, s.sql.counts, s.mapping.Pending, s.mapping.Parked, s.mapping.Delivered).Scan(&pending, &parked)
	return
}

// Parked returns IDs without exposing stored payloads.
func (s *Store) Parked(ctx context.Context, limit int) ([]string, error) {
	if limit < 1 || limit > 1000 {
		return nil, errors.New("outbox: limit outside 1..1000")
	}
	rows, err := s.pool.Query(ctx, s.sql.parked, limit, s.mapping.Parked)
	if err != nil {
		return nil, fmt.Errorf("list parked: %w", err)
	}
	return pgx.CollectRows(rows, pgx.RowTo[string])
}

func (s *Store) Redrive(ctx context.Context, id string) (bool, error) {
	tag, err := s.pool.Exec(ctx, s.sql.redrive, id, s.mapping.Pending, s.mapping.Parked)
	return tag.RowsAffected() == 1, err
}

// Prune deletes a bounded number of delivered rows only.
func (s *Store) Prune(ctx context.Context, age time.Duration, limit int) (int64, error) {
	if age < time.Microsecond || limit < 1 || limit > 10000 {
		return 0, errors.New("outbox: positive retention and limit within 1..10000 required")
	}
	tag, err := s.pool.Exec(ctx, s.sql.prune, age.Microseconds(), limit, s.mapping.Delivered)
	return tag.RowsAffected(), err
}
