// Package signature authenticates a tenant or a tenant-scoped operator on
// plain HTTP requests. Sign only after setting the idempotency key.
package signature

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/yshengliao/gortexa/httpmw/internal/command"
)

const (
	TenantHeader    = "X-Tenant-ID"
	OperatorHeader  = "X-Operator-ID"
	TimestampHeader = "X-Timestamp"
	SignatureHeader = "X-Signature"
)

// Principal identifies exactly one grant. An empty Operator denotes a tenant.
type Principal struct{ Tenant, Operator string }

func (p Principal) Actor() string {
	if p.Operator != "" {
		return p.Operator
	}
	return p.Tenant
}

func (p Principal) IsOperator() bool { return p.Operator != "" }

type principalKey struct{}

func FromContext(ctx context.Context) (Principal, bool) {
	p, ok := ctx.Value(principalKey{}).(Principal)
	return p, ok
}

// Scope is suitable for idempotency.Config.Scope. Neither identifier can contain ':'.
func Scope(r *http.Request) string {
	p, ok := FromContext(r.Context())
	if !ok {
		return ""
	}
	return p.Tenant + ":" + p.Operator
}

// Key contains exactly 32 random bytes provided by the application. Zero
// time bounds are open. Until is exclusive.
type Key struct {
	Secret      []byte `json:"-"`
	From, Until time.Time
}

func (Key) String() string { return "[redacted]" }

func (Key) GoString() string { return "[redacted]" }

type Config struct {
	Keys               map[Principal][]Key
	MaxAge, FutureSkew time.Duration
	MaxBodyBytes       int64
	Now                func() time.Time
}

func token(s string) bool {
	if len(s) == 0 || len(s) > 128 {
		return false
	}
	for i := range len(s) {
		b := s[i]
		if b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || strings.ContainsRune("-._~", rune(b)) {
			continue
		}
		return false
	}
	return true
}

func validKey(k []byte) bool {
	return len(k) == sha256.Size && !bytes.Equal(k, make([]byte, sha256.Size))
}

func validPrincipal(p Principal) bool {
	return token(p.Tenant) && (p.Operator == "" || token(p.Operator))
}

func (k Key) active(now time.Time) bool {
	return !now.Before(k.From) && (k.Until.IsZero() || now.Before(k.Until))
}

var errConfig = errors.New("signature: invalid key configuration or request limits")

// New snapshots the grants at startup. Keys cannot be reused across identities.
// Rotate by supplying overlapping validity windows for a single principal.
func New(cfg Config) (func(http.Handler) http.Handler, error) {
	return middleware(cfg, nil)
}

func middleware(cfg Config, replay *ReplayConfig) (func(http.Handler) http.Handler, error) {
	if cfg.MaxAge <= 0 || cfg.FutureSkew < 0 || !command.ValidLimit(cfg.MaxBodyBytes) || len(cfg.Keys) == 0 {
		return nil, errConfig
	}
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	at := now()
	seen := make(map[[32]byte]bool)
	keys := make(map[Principal][]Key, len(cfg.Keys))
	for p, list := range cfg.Keys {
		if !validPrincipal(p) {
			return nil, errConfig
		}
		live := false
		for _, k := range list {
			id := sha256.Sum256(k.Secret)
			if seen[id] || !validKey(k.Secret) || (!k.Until.IsZero() && !k.From.Before(k.Until)) {
				return nil, errConfig
			}
			seen[id] = true
			k.Secret = bytes.Clone(k.Secret)
			keys[p] = append(keys[p], k)
			live = live || k.active(at)
		}
		if !live {
			return nil, errConfig
		}
	}
	cfg.Keys = nil
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			deny := func() { replay.reject(w, r, 401, "invalid") }
			var nonce string
			if replay != nil {
				var valid bool
				nonce, valid = readNonce(r.Header)
				if !valid {
					deny()
					return
				}
			}
			p, stamp, idem, ok := fields(r)
			sig, valid := command.Field(r.Header, SignatureHeader)
			if !ok || !valid || len(sig) != sha256.Size*2 || len(keys[p]) == 0 {
				deny()
				return
			}
			mac, err := hex.DecodeString(sig)
			ts, parseErr := strconv.ParseInt(stamp, 10, 64)
			if err != nil || parseErr != nil || ts < 0 || stamp != strconv.FormatInt(ts, 10) {
				deny()
				return
			}
			outsideWindow := func(at time.Time) bool {
				return ts < at.Add(-cfg.MaxAge).Unix() || ts > at.Add(cfg.FutureSkew).Unix()
			}
			if outsideWindow(now()) {
				deny()
				return
			}
			data, err := canonical(r, p, stamp, idem, nonce, cfg.MaxBodyBytes)
			if errors.Is(err, command.ErrSize) {
				replay.reject(w, r, 413, "too_large")
				return
			}
			if err != nil {
				deny()
				return
			}
			// A slow body may outlive the acceptance window or a rotating key.
			matches := func(at time.Time) bool {
				if outsideWindow(at) {
					return false
				}
				matched := false
				for _, k := range keys[p] {
					if k.active(at) {
						matched = hmac.Equal(sum(k.Secret, data), mac) || matched
					}
				}
				return matched
			}
			if !matches(now()) {
				deny()
				return
			}
			if replay != nil {
				// Unix timestamps include the whole last second of the window.
				ok, err := replay.consume(r.Context(), p, nonce, cfg.MaxAge+cfg.FutureSkew+time.Second+replay.RetentionMargin)
				if err != nil {
					replay.reject(w, r, 503, "unavailable")
					return
				}
				if !ok {
					replay.reject(w, r, 401, "replay")
					return
				}
				// A blocked store can outlive the window or a rotating key.
				if !matches(now()) {
					deny()
					return
				}
			}
			serveVerified(next, w, r, p)
		})
	}, nil
}

func serveVerified(next http.Handler, w http.ResponseWriter, r *http.Request, p Principal) {
	inner := r.WithContext(context.WithValue(r.Context(), principalKey{}, p))
	defer func() {
		if inner.MultipartForm != nil {
			r.MultipartForm = inner.MultipartForm
		}
	}()
	next.ServeHTTP(w, inner)
}

// OperatorOnly must run after New. Resolve the resource's tenant from the
// route or trusted application state. Hide a scope mismatch with a 404 if requested.
func OperatorOnly(tenant func(*http.Request) string, hide bool) func(http.Handler) http.Handler {
	return OperatorOnlyWithDenial(tenant, hide, nil)
}

// OperatorOnlyWithDenial calls denied once, synchronously, on a rejected
// operator check. The context has a principal only after authentication.
// Do not use the requested resource as a verified identity.
func OperatorOnlyWithDenial(tenant func(*http.Request) string, hide bool, denied func(context.Context, int)) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reject := func(status int) {
				if denied != nil {
					denied(r.Context(), status)
				}
				command.Fail(w, r, status)
			}
			p, ok := FromContext(r.Context())
			if !ok {
				reject(401)
				return
			}
			if !p.IsOperator() || tenant == nil {
				reject(403)
				return
			}
			if tenant(r) != p.Tenant {
				status := 403
				if hide {
					status = 404
				}
				reject(status)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func fields(r *http.Request) (Principal, string, string, bool) {
	tenant, a := command.Field(r.Header, TenantHeader)
	op, b := command.Field(r.Header, OperatorHeader)
	stamp, c := command.Field(r.Header, TimestampHeader)
	idem, d := command.Field(r.Header, "Idempotency-Key")
	p := Principal{tenant, op}
	return p, stamp, idem, a && b && c && d && validPrincipal(p) && (idem == "" || token(idem))
}

func canonical(r *http.Request, p Principal, stamp, idem, nonce string, max int64) ([]byte, error) {
	if r.URL == nil || r.Method == "" || strings.ContainsAny(r.Method, "\r\n") {
		return nil, command.ErrInput
	}
	query, err := command.Query(r.URL)
	if err != nil {
		return nil, err
	}
	path := r.URL.EscapedPath()
	if path == "" {
		path = "/"
	}
	b, err := command.Body(r, max)
	if err != nil {
		return nil, err
	}
	digest := sha256.Sum256(b)
	if nonce != "" {
		return []byte(strings.Join([]string{"gortexa-v2", r.Method, path, query, p.Tenant, p.Operator, stamp, idem, nonce, hex.EncodeToString(digest[:])}, "\n")), nil
	}
	return []byte(strings.Join([]string{"v1", r.Method, path, query, p.Tenant, p.Operator, stamp, idem, hex.EncodeToString(digest[:])}, "\n")), nil
}

func sum(key, data []byte) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write(data)
	return mac.Sum(nil)
}

// Sign sets the identity, timestamp and signature on an outgoing request.
// Do not mutate the URL, signed headers or body after signing.
func Sign(r *http.Request, p Principal, key []byte, at time.Time, max int64) error {
	return sign(r, p, key, at, max, "")
}

func sign(r *http.Request, p Principal, key []byte, at time.Time, max int64, nonce string) error {
	if r == nil || !validPrincipal(p) || !validKey(key) || at.Unix() < 0 {
		return command.ErrInput
	}
	if r.Header == nil {
		r.Header = make(http.Header)
	}
	r.Header.Del(SignatureHeader)
	if nonce != "" {
		r.Header.Set(NonceHeader, nonce)
	}
	r.Header.Set(TenantHeader, p.Tenant)
	r.Header.Del(OperatorHeader)
	if p.IsOperator() {
		r.Header.Set(OperatorHeader, p.Operator)
	}
	r.Header.Set(TimestampHeader, strconv.FormatInt(at.Unix(), 10))
	_, stamp, idem, ok := fields(r)
	if !ok {
		return command.ErrInput
	}
	data, err := canonical(r, p, stamp, idem, nonce, max)
	if err != nil {
		return err
	}
	r.Header.Set(SignatureHeader, hex.EncodeToString(sum(key, data)))
	return nil
}
