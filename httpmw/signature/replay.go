package signature

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/yshengliao/gortexa/httpmw/internal/command"
	"github.com/yshengliao/gortexa/internal/requestid"
)

const NonceHeader = "X-Gortexa-Nonce"

// ReplayGuard must atomically admit a (principal, nonce) pair at most once
// across all replicas. Retain it for at least ttl from consumption, honour
// cancellation and return an error on any uncertainty. Preserve committed
// claims across failover. Include clock drift in RetentionMargin or extend
// retention in the store.
type ReplayGuard interface {
	Consume(ctx context.Context, p Principal, nonce string, ttl time.Duration) (bool, error)
}

// Failure contains no submitted credentials, raw URL or store errors.
// Pattern is the matched ServeMux pattern and may be empty.
type Failure struct {
	RequestID, Pattern string
	Reason             string // invalid, too_large, replay or unavailable
}

type ReplayConfig struct {
	Guard   ReplayGuard
	Timeout time.Duration
	// RetentionMargin covers the maximum difference between replica clocks
	// and clock adjustments during the acceptance window.
	RetentionMargin time.Duration
	// OnFailure runs synchronously once per rejection by this verifier.
	// It must be safe for concurrent use.
	OnFailure func(Failure)
}

// NewV2 accepts only Gortexa v2. Use a separate route for legacy New.
// All replicas must use the same policy, key grants and shared guard.
func NewV2(cfg Config, replay ReplayConfig) (func(http.Handler) http.Handler, error) {
	if replay.Guard == nil || replay.Timeout <= 0 || cfg.FutureSkew < 0 || cfg.MaxAge <= 0 || replay.RetentionMargin < 0 || cfg.MaxAge > math.MaxInt64-time.Second-cfg.FutureSkew {
		return nil, errors.New("signature: invalid replay configuration")
	}
	if replay.RetentionMargin > math.MaxInt64-cfg.MaxAge-cfg.FutureSkew-time.Second {
		return nil, errors.New("signature: invalid retention margin")
	}
	return middleware(cfg, &replay)
}

// SignV2 sets a fresh signed 128-bit nonce for every attempt. Set the
// idempotency key before calling and keep that key stable across retries.
// Construct a new request with the original body for each attempt.
func SignV2(r *http.Request, p Principal, key []byte, at time.Time, max int64) error {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return sign(r, p, key, at, max, hex.EncodeToString(b[:]))
}

func readNonce(h http.Header) (string, bool) {
	n, ok := command.Field(h, NonceHeader)
	if !ok || len(n) != 32 || strings.Trim(n, "0123456789abcdef") != "" {
		return "", false
	}
	return n, true
}

func (c *ReplayConfig) reject(w http.ResponseWriter, r *http.Request, status int, reason string) {
	if c != nil && c.OnFailure != nil {
		id, _ := requestid.From(r.Context())
		c.OnFailure(Failure{RequestID: id, Pattern: r.Pattern, Reason: reason})
	}
	command.Fail(w, r, status)
}

func (c *ReplayConfig) consume(ctx context.Context, p Principal, n string, ttl time.Duration) (bool, error) {
	ctx, cancel := context.WithTimeout(ctx, c.Timeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return false, err
	}
	ok, err := c.Guard.Consume(ctx, p, n, ttl)
	if err != nil {
		return false, err
	}
	return ok, ctx.Err()
}

// FromVerifier adapts a trusted application verifier. It must authenticate
// the request and enforce freshness, replay and body limits before returning
// success. Never return an identity based only on submitted headers.
func FromVerifier(verify func(*http.Request) (Principal, error)) (func(http.Handler) http.Handler, error) {
	if verify == nil {
		return nil, errors.New("signature: missing verifier")
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			p, err := verify(r)
			if err != nil || !validPrincipal(p) {
				command.Fail(w, r, 401)
				return
			}
			serveVerified(next, w, r, p)
		})
	}, nil
}
