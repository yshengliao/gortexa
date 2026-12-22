// Package pgstore implements idempotency.Store for PostgreSQL. The caller
// owns migrations and retention. No connection is held across the handler.
package pgstore

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yshengliao/gortexa/httpmw/idempotency"
)

type PostgresStore struct {
	pool  *pgxpool.Pool
	table string
}

var _ idempotency.Store = (*PostgresStore)(nil)

func New(pool *pgxpool.Pool, table pgx.Identifier) (*PostgresStore, error) {
	if pool == nil || len(table) < 1 || len(table) > 2 {
		return nil, errors.New("pgstore: pool and table required")
	}
	for _, s := range table {
		if s == "" || len(s) > 63 || strings.ContainsRune(s, 0) {
			return nil, errors.New("pgstore: invalid table")
		}
	}
	return &PostgresStore{pool, table.Sanitize()}, nil
}

// Schema returns DDL for the caller's migration. A null expiry means the
// reservation is still in flight. A completed record has no active owner.
func (s *PostgresStore) Schema() string {
	return `CREATE TABLE ` + s.table + ` (
 scope text NOT NULL, value text NOT NULL, fingerprint bytea NOT NULL,
 owner bytea, version bigint NOT NULL, lease_until timestamptz,
 status integer, headers jsonb, body bytea, expires_at timestamptz,
 PRIMARY KEY (scope,value),
 CHECK ((expires_at IS NULL AND owner IS NOT NULL AND lease_until IS NOT NULL
         AND status IS NULL AND headers IS NULL AND body IS NULL)
     OR (expires_at IS NOT NULL AND owner IS NULL AND lease_until IS NULL
         AND status IS NOT NULL AND headers IS NOT NULL AND body IS NOT NULL))
)`
}

func (s *PostgresStore) Begin(ctx context.Context, key idempotency.Key, fp [32]byte, lease time.Duration) (idempotency.Result, error) {
	if lease < time.Microsecond || key.Scope == "" || key.Value == "" {
		return idempotency.Result{}, errors.New("pgstore: invalid reservation")
	}
	claim := idempotency.Claim{Key: key}
	if _, err := rand.Read(claim.Owner[:]); err != nil {
		return idempotency.Result{}, err
	}
	var result idempotency.Result
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		// ON CONFLICT locks the existing row even when its WHERE predicate
		// rejects the update. Read that row under the same transaction.
		err := tx.QueryRow(ctx, `INSERT INTO `+s.table+` AS i
   (scope,value,fingerprint,owner,version,lease_until)
   VALUES ($1,$2,$3,$4,1,clock_timestamp()+$5::bigint * interval '1 microsecond')
   ON CONFLICT (scope,value) DO UPDATE SET
   fingerprint=EXCLUDED.fingerprint,owner=EXCLUDED.owner,version=i.version+1,
   lease_until=clock_timestamp()+$5::bigint * interval '1 microsecond',
   status=NULL,headers=NULL,body=NULL,expires_at=NULL
   WHERE i.expires_at<=clock_timestamp() OR
   (i.expires_at IS NULL AND i.fingerprint=EXCLUDED.fingerprint AND i.lease_until<=clock_timestamp())
   RETURNING version`, key.Scope, key.Value, fp[:], claim.Owner[:], lease.Microseconds()).Scan(&claim.Version)
		if err == nil {
			result = idempotency.Result{State: idempotency.New, Claim: claim}
			return nil
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		var same, done bool
		var headers []byte
		resp := &result.Response
		if err := tx.QueryRow(ctx, `SELECT fingerprint=$3,expires_at IS NOT NULL,COALESCE(status,0),
     CASE WHEN fingerprint=$3 THEN headers END,CASE WHEN fingerprint=$3 THEN body END
     FROM `+s.table+` WHERE scope=$1 AND value=$2`, key.Scope, key.Value, fp[:]).Scan(&same, &done, &resp.Status, &headers, &resp.Body); err != nil {
			return err
		}
		switch {
		case !same:
			result = idempotency.Result{State: idempotency.Mismatch}
		case !done:
			result.State = idempotency.InFlight
		default:
			result.State = idempotency.Completed
			if err := json.Unmarshal(headers, &resp.Header); err != nil {
				return err
			}
			resp.Header = idempotency.ReplayHeaders(resp.Header)
		}
		return nil
	})
	if err != nil {
		return idempotency.Result{}, fmt.Errorf("pgstore begin: %w", err)
	}
	return result, nil
}

// Lock first so a waiter cannot complete after expiry using a stale clock.
func (s *PostgresStore) finish(ctx context.Context, c idempotency.Claim, action string, values ...any) error {
	args := []any{c.Key.Scope, c.Key.Value, c.Owner[:], c.Version}
	tag, err := s.pool.Exec(ctx, `WITH held AS MATERIALIZED (
  SELECT scope,value,lease_until FROM `+s.table+`
  WHERE scope=$1 AND value=$2 AND owner=$3 AND version=$4 AND expires_at IS NULL FOR UPDATE
 ) `+action+` held WHERE i.scope=held.scope AND i.value=held.value AND held.lease_until>clock_timestamp()`, append(args, values...)...)
	if err != nil {
		return fmt.Errorf("pgstore finish: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return idempotency.ErrStale
	}
	return nil
}

func (s *PostgresStore) Complete(ctx context.Context, c idempotency.Claim, r idempotency.Response, ttl time.Duration) error {
	if ttl < time.Microsecond || r.Status < 200 || r.Status > 599 {
		return errors.New("pgstore: invalid response or TTL")
	}
	headers, err := json.Marshal(idempotency.ReplayHeaders(r.Header))
	if err != nil {
		return err
	}
	if r.Body == nil {
		r.Body = []byte{}
	}
	return s.finish(ctx, c, `UPDATE `+s.table+` AS i SET status=$5,headers=$6::jsonb,body=$7,
 expires_at=clock_timestamp()+$8::bigint * interval '1 microsecond',owner=NULL,lease_until=NULL FROM`,
		r.Status, string(headers), r.Body, ttl.Microseconds())
}

func (s *PostgresStore) Abandon(ctx context.Context, c idempotency.Claim) error {
	return s.finish(ctx, c, "DELETE FROM "+s.table+" AS i USING")
}
