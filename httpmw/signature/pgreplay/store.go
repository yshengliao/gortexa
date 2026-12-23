// Package pgreplay implements signature.ReplayGuard on a shared PostgreSQL
// writer. Use a dedicated table per verification domain.
package pgreplay

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yshengliao/gortexa/httpmw/signature"
)

type Store struct {
	pool  *pgxpool.Pool
	table string
}

var _ signature.ReplayGuard = (*Store)(nil)

func New(pool *pgxpool.Pool, table pgx.Identifier) (*Store, error) {
	if pool == nil || len(table) < 1 || len(table) > 2 {
		return nil, errors.New("pgreplay: pool and table required")
	}
	for _, s := range table {
		if s == "" || len(s) > 63 || strings.ContainsRune(s, 0) {
			return nil, errors.New("pgreplay: invalid table")
		}
	}
	return &Store{pool: pool, table: table.Sanitize()}, nil
}

// Schema returns DDL for an application-owned migration. Index expires_at
// for retention. Never delete unexpired rows, including during key rotation.
func (s *Store) Schema() string {
	return "CREATE TABLE " + s.table + ` (
 tenant text NOT NULL, operator_id text NOT NULL, nonce text NOT NULL,
 expires_at timestamptz NOT NULL, PRIMARY KEY (tenant, operator_id, nonce)
)`
}

// Consume uses one autocommitted insert. A duplicate remains denied until
// the caller's cleanup job deletes it. Use database time for cleanup and
// allow additional margin for clock drift across application replicas.
func (s *Store) Consume(ctx context.Context, p signature.Principal, nonce string, ttl time.Duration) (bool, error) {
	if s == nil || s.pool == nil || ttl <= 0 {
		return false, errors.New("pgreplay: invalid store or retention")
	}
	seconds := int64((ttl-1)/time.Second) + 1
	tag, err := s.pool.Exec(ctx, "INSERT INTO "+s.table+`
 (tenant,operator_id,nonce,expires_at)
 VALUES ($1,$2,$3,clock_timestamp()+$4::bigint * interval '1 second')
 ON CONFLICT (tenant,operator_id,nonce) DO NOTHING`, p.Tenant, p.Operator, nonce, seconds)
	if err != nil {
		return false, errors.New("pgreplay: nonce store unavailable")
	}
	return tag.RowsAffected() == 1, nil
}
