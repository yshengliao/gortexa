package passkey

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Sessions manages opaque browser sessions. It never verifies assertions.
// Derive Binding from trusted RP configuration and server-side account state.
// Never pass client-supplied account or action fields through unchecked.
type Sessions struct {
	pool                *pgxpool.Pool
	table               string
	lifetime, elevation int64
}

// NewSessions uses a separate application-managed table. Pre-login sessions
// last at most five minutes. A proof authorises one operation at most once.
func NewSessions(pool *pgxpool.Pool, table pgx.Identifier, lifetime, elevation time.Duration) (*Sessions, error) {
	if lifetime < time.Microsecond || elevation < time.Microsecond || elevation > lifetime || elevation > 5*time.Minute {
		return nil, errors.New("passkey: invalid session or step-up lifetime")
	}
	if pool == nil || !validTable(table) {
		return nil, errors.New("passkey: pool and sessions table required")
	}
	return &Sessions{pool, table.Sanitize(), lifetime.Microseconds(), elevation.Microseconds()}, nil
}

// Schema returns migration DDL. Add indexes on subject and expires_at. Delete
// expired rows regularly and rate-limit Start and challenge issuance.
func (s *Sessions) Schema() string {
	return "CREATE TABLE " + s.table + ` (token bytea PRIMARY KEY, subject bytea NOT NULL,
 active boolean NOT NULL, expires_at timestamptz NOT NULL, proof bytea, proof_until timestamptz,
 CHECK ((proof IS NULL)=(proof_until IS NULL)), CHECK (active OR proof IS NULL))`
}

// Indexes returns two migration statements for invalidation and cleanup.
func (s *Sessions) Indexes() []string {
	return []string{"CREATE INDEX ON " + s.table + " (subject)", "CREATE INDEX ON " + s.table + " (expires_at)"}
}

// Prune deletes at most limit expired sessions.
func (s *Sessions) Prune(ctx context.Context, limit int) (int64, error) {
	return prune(ctx, s.pool, s.table, "token", limit)
}

// Scope includes the exact origin. Revocation covers all origins of the RP.
func sessionKeys(b Binding) (token, subject [32]byte, err error) {
	b.Purpose, b.Action = Login, ""
	token, err = b.digest()
	if err != nil {
		return
	}
	data, err := json.Marshal([3]string{b.RPID, b.Tenant, b.Account})
	if err == nil {
		subject = sha256.Sum256(data)
	}
	return
}

// Start returns an unauthenticated session token. Set it only in a Secure,
// HttpOnly cookie with an appropriate SameSite policy. Never log the token.
func (s *Sessions) Start(ctx context.Context, b Binding) (string, error) {
	b.Session = rand.Text()
	key, subject, err := sessionKeys(b)
	if err != nil {
		return "", err
	}
	tag, err := s.pool.Exec(ctx, "INSERT INTO "+s.table+` (token,subject,active,expires_at)
 VALUES ($1,$2,false,clock_timestamp()+$3::bigint * interval '1 microsecond')`, key[:], subject[:], min(s.lifetime, (5*time.Minute).Microseconds()))
	if err != nil || tag.RowsAffected() != 1 {
		return "", storeError(ctx)
	}
	return b.Session, nil
}

// Check gates reads. To authorise sensitive writes use Consume in the same transaction.
func (s *Sessions) Check(ctx context.Context, b Binding) error {
	token, _, err := sessionKeys(b)
	if err != nil {
		return err
	}
	var ok bool
	if err = s.pool.QueryRow(ctx, "SELECT EXISTS(SELECT FROM "+s.table+" WHERE token=$1 AND active AND expires_at>clock_timestamp())", token[:]).Scan(&ok); err != nil {
		return storeError(ctx)
	}
	if !ok {
		return ErrInvalid
	}
	return nil
}

// Lock before evaluating expiry. A concurrent logout or recovery cancels a
// pending ceremony, even if its cryptographic checks have already succeeded.
func (s *Sessions) change(ctx context.Context, tx pgx.Tx, b Binding, set, guard string, args ...any) error {
	key, _, err := sessionKeys(b)
	if err != nil || tx == nil {
		return ErrInvalid
	}
	tag, err := tx.Exec(ctx, `WITH locked AS MATERIALIZED (
 SELECT token,active,expires_at,proof,proof_until FROM `+s.table+` WHERE token=$1 FOR UPDATE
 ) UPDATE `+s.table+" AS target SET "+set+` FROM locked
 WHERE target.token=locked.token AND locked.expires_at>clock_timestamp() AND `+guard, append([]any{key[:]}, args...)...)
	if err != nil {
		return storeError(ctx)
	}
	if tag.RowsAffected() != 1 {
		return ErrInvalid
	}
	return nil
}

// Activate rotates the pre-login token. Call only after a successful WebAuthn
// login, in the transaction that rechecks the credential is still active and
// persists its updated counter. Discard the new token if the commit fails.
func (s *Sessions) Activate(ctx context.Context, tx pgx.Tx, b Binding) (string, error) {
	if b.Purpose != Login || b.Action != "" {
		return "", ErrInvalid
	}
	next := b
	next.Session = rand.Text()
	key, _, err := sessionKeys(next)
	if err != nil {
		return "", err
	}
	if err = s.change(ctx, tx, b, "token=$2,active=true,expires_at=clock_timestamp()+$3::bigint * interval '1 microsecond'", "NOT locked.active", key[:], s.lifetime); err != nil {
		return "", err
	}
	return next.Session, nil
}

// Elevate records a verified step-up for the bound operation and resource.
// Persist the verified credential update in tx. A new proof replaces the old one.
func (s *Sessions) Elevate(ctx context.Context, tx pgx.Tx, b Binding) error {
	proof, err := b.digest()
	if err != nil || b.Purpose != StepUp {
		return ErrInvalid
	}
	return s.change(ctx, tx, b, "proof=$2,proof_until=LEAST(locked.expires_at,clock_timestamp()+$3::bigint * interval '1 microsecond')", "locked.active", proof[:], s.elevation)
}

// Consume authorises a single domain change in tx. A rollback also rolls back
// consumption. Commit before performing any external side effect.
func (s *Sessions) Consume(ctx context.Context, tx pgx.Tx, b Binding) error {
	proof, err := b.digest()
	if err != nil || b.Purpose != StepUp {
		return ErrInvalid
	}
	return s.change(ctx, tx, b, "proof=NULL,proof_until=NULL", "locked.active AND locked.proof=$2 AND locked.proof_until>clock_timestamp()", proof[:])
}

// Logout is idempotent. Clear the browser cookie even if the store fails.
func (s *Sessions) Logout(ctx context.Context, b Binding) error {
	key, _, err := sessionKeys(b)
	if err != nil {
		return err
	}
	if _, err = s.pool.Exec(ctx, "DELETE FROM "+s.table+" WHERE token=$1", key[:]); err != nil {
		return storeError(ctx)
	}
	return nil
}

// InvalidateAccount signs out every device, including pending logins. Use it
// in the same transaction as credential revocation or verified account recovery.
// The caller must authorise that operation independently and serialise credential
// changes with assertion checks. Cancel enrolment grants in the same transaction.
// Outstanding ceremony tickets expire separately and cannot replace a grant.
// Neither an origin nor a cookie proves ownership.
func (s *Sessions) InvalidateAccount(ctx context.Context, tx pgx.Tx, b Binding) error {
	b.Session = "account"
	_, subject, err := sessionKeys(b)
	if err != nil || tx == nil {
		return ErrInvalid
	}
	if _, err := tx.Exec(ctx, "DELETE FROM "+s.table+" WHERE subject=$1", subject[:]); err != nil {
		return storeError(ctx)
	}
	return nil
}
