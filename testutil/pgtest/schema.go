package pgtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// WithSchema verifies the target again inside a transaction, creates a fresh
// schema and sets a transaction-local search path. The transaction rolls back
// even on success. Use a pool configured with GuardCluster. The callback must
// use only tx and must not end the transaction or start independent work.
func WithSchema(ctx context.Context, pool *pgxpool.Pool, t Target, fn func(tx pgx.Tx, schema string) error) (err error) {
	if !t.valid() || pool == nil || fn == nil {
		return errIdentity
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("pgtest: begin fixture: %w", err)
	}
	defer func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if e := tx.Rollback(cleanup); e != nil {
			err = errors.Join(err, fmt.Errorf("pgtest: roll back fixture: %w", e))
		}
	}()
	if err := t.check(ctx, tx.Conn(), func(db string) bool { return db == t.Database }); err != nil {
		return err
	}
	var b [16]byte
	rand.Read(b[:])
	name := "pgtest_" + hex.EncodeToString(b[:])
	quoted := pgx.Identifier{name}.Sanitize()
	if _, err := tx.Exec(ctx, "CREATE SCHEMA "+quoted); err != nil {
		return fmt.Errorf("pgtest: create fixture schema: %w", err)
	}
	if _, err := tx.Exec(ctx, "SET LOCAL search_path TO "+quoted); err != nil {
		return fmt.Errorf("pgtest: set fixture schema: %w", err)
	}
	return fn(tx, name)
}
