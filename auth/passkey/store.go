// Package passkey holds single-use server state for a WebAuthn library.
// Consuming state is not authentication. Verify the full ceremony, including
// challenge, origin, RP ID and user verification, before creating a session.
package passkey

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"golang.org/x/net/idna"
	"golang.org/x/net/publicsuffix"
)

type Purpose uint8

const (
	Register Purpose = iota + 1
	Login
	StepUp
)

// Binding comes from trusted configuration and server-side session state.
// Origin must be one exact allowed origin. Use a pre-login session for Login.
// Bind step-up to the operation and resource, not just the route.
type Binding struct {
	RPID, Origin             string
	Tenant, Account, Session string
	Purpose                  Purpose
	Action                   string
}

var (
	ErrInvalid     = errors.New("passkey: invalid, expired or consumed ceremony")
	ErrUnavailable = errors.New("passkey: challenge store unavailable")
)

// Store saves opaque WebAuthn ceremony data, never private keys or cookies.
// Take removes the exact matching state before verification. On any failure,
// restart with a fresh challenge. Never log the handle, binding or state.
type Store interface {
	Issue(context.Context, Binding, []byte) (string, error)
	Take(context.Context, Binding, string) ([]byte, error)
}

// ValidOrigin accepts a canonical HTTPS origin scoped to the RP ID, or
// loopback development on localhost. Configure an exact allow-list separately.
func ValidOrigin(rp, origin string) bool {
	u, err := url.Parse(origin)
	if err != nil || u.User != nil || u.Host == "" || origin != u.Scheme+"://"+u.Host || strings.HasSuffix(u.Host, ":") {
		return false
	}
	host := u.Hostname()
	ascii, err := idna.Lookup.ToASCII(host)
	if err != nil || ascii != host || strings.HasSuffix(host, ".") || host != rp && !strings.HasSuffix(host, "."+rp) {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 || strconv.FormatUint(n, 10) != port {
			return false
		}
	}
	if host == "localhost" && rp == "localhost" {
		return u.Scheme == "http" || u.Scheme == "https"
	}
	// A URL host ending in a number is parsed as IPv4, not a DNS suffix.
	// Check the whole host before applying the public suffix rule to the RP.
	last := host[strings.LastIndexByte(host, '.')+1:]
	if strings.Trim(last, "0123456789") == "" {
		return false
	}
	if hex, ok := strings.CutPrefix(last, "0x"); ok && strings.Trim(hex, "0123456789abcdef") == "" {
		return false
	}
	_, err = publicsuffix.EffectiveTLDPlusOne(rp)
	return err == nil && u.Scheme == "https"
}

// Validate checks the binding shape. It does not authenticate the caller.
func (b Binding) Validate() error {
	for _, s := range []string{b.RPID, b.Origin, b.Tenant, b.Account, b.Session, b.Action} {
		if len(s) > 1024 || !utf8.ValidString(s) || strings.TrimSpace(s) != s || strings.ContainsRune(s, 0) {
			return ErrInvalid
		}
	}
	if b.Account == "" || b.Tenant == "" || b.Session == "" || !ValidOrigin(b.RPID, b.Origin) ||
		b.Purpose < Register || b.Purpose > StepUp || (b.Purpose == StepUp) != (b.Action != "") {
		return ErrInvalid
	}
	return nil
}
func (b Binding) digest() ([32]byte, error) {
	if err := b.Validate(); err != nil {
		return [32]byte{}, err
	}
	data, err := json.Marshal(b)
	if err != nil {
		return [32]byte{}, ErrInvalid
	}
	return sha256.Sum256(data), nil
}

// PostgresStore uses database time and stores digests of handles and bindings.
type PostgresStore struct {
	pool  *pgxpool.Pool
	table string
	ttl   int64
}

var _ Store = (*PostgresStore)(nil)

func validTable(table pgx.Identifier) bool {
	if len(table) < 1 || len(table) > 2 {
		return false
	}
	for _, s := range table {
		if len(s) == 0 || len(s) > 63 || strings.ContainsRune(s, 0) || !utf8.ValidString(s) {
			return false
		}
	}
	return true
}

func NewPostgresStore(pool *pgxpool.Pool, table pgx.Identifier, ttl time.Duration) (*PostgresStore, error) {
	if pool == nil || ttl < time.Microsecond || ttl > 5*time.Minute {
		return nil, errors.New("passkey: require pool, table and expiry between one microsecond and five minutes")
	}
	if !validTable(table) {
		return nil, errors.New("passkey: invalid table")
	}
	return &PostgresStore{pool: pool, table: table.Sanitize(), ttl: ttl.Microseconds()}, nil
}

// Schema returns DDL for an application-managed migration. Index expires_at
// for periodic cleanup and restrict access to the authentication service.
func (s *PostgresStore) Schema() string {
	return "CREATE TABLE " + s.table + ` (handle bytea PRIMARY KEY, binding bytea NOT NULL,
 state bytea NOT NULL CHECK (octet_length(state) BETWEEN 1 AND 65536), expires_at timestamptz NOT NULL)`
}

func storeError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return ErrUnavailable
}

// Issue returns an opaque handle, distinct from the WebAuthn challenge.
func (s *PostgresStore) Issue(ctx context.Context, b Binding, state []byte) (string, error) {
	binding, err := b.digest()
	if err != nil || len(state) == 0 || len(state) > 65536 {
		return "", ErrInvalid
	}
	var token [32]byte
	rand.Read(token[:])
	key := sha256.Sum256(token[:])
	_, err = s.pool.Exec(ctx, "INSERT INTO "+s.table+` (handle,binding,state,expires_at)
 VALUES ($1,$2,$3,clock_timestamp()+$4::bigint * interval '1 microsecond')`, key[:], binding[:], state, s.ttl)
	if err != nil {
		return "", storeError(ctx)
	}
	return base64.RawURLEncoding.EncodeToString(token[:]), nil
}

func (s *PostgresStore) Take(ctx context.Context, b Binding, handle string) ([]byte, error) {
	binding, err := b.digest()
	if err != nil || len(handle) != 43 {
		return nil, ErrInvalid
	}
	token, err := base64.RawURLEncoding.Strict().DecodeString(handle)
	if err != nil || len(token) != 32 {
		return nil, ErrInvalid
	}
	key := sha256.Sum256(token)
	var state []byte
	err = s.pool.QueryRow(ctx, `WITH locked AS MATERIALIZED (
 SELECT handle,expires_at FROM `+s.table+` WHERE handle=$1 AND binding=$2 FOR UPDATE
 ) DELETE FROM `+s.table+` AS c USING locked
 WHERE c.handle=locked.handle AND locked.expires_at>clock_timestamp() RETURNING c.state`, key[:], binding[:]).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrInvalid
	}
	if err != nil || ctx.Err() != nil {
		return nil, storeError(ctx)
	}
	return state, nil
}

// Prune deletes only expired rows in bounded batches.
func (s *PostgresStore) Prune(ctx context.Context, limit int) (int64, error) {
	return prune(ctx, s.pool, s.table, "handle", limit)
}
func prune(ctx context.Context, pool *pgxpool.Pool, table, key string, limit int) (int64, error) {
	if limit < 1 || limit > 10000 {
		return 0, ErrInvalid
	}
	tag, err := pool.Exec(ctx, `DELETE FROM `+table+` WHERE `+key+` IN (
 SELECT `+key+` FROM `+table+` WHERE expires_at<=clock_timestamp()
 ORDER BY expires_at LIMIT $1 FOR UPDATE SKIP LOCKED)`, limit)
	if err != nil {
		return 0, storeError(ctx)
	}
	return tag.RowsAffected(), nil
}
