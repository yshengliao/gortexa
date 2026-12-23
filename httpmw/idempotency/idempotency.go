// Package idempotency suppresses duplicate HTTP commands within a lease.
// Use a domain key in the committing transaction for durable side effects.
// An expired lease cannot stop a previous handler or an external call.
package idempotency

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/yshengliao/gortexa/httpmw/internal/command"
	"golang.org/x/net/http/httpguts"
)

type Key struct{ Scope, Value string }

type Claim struct {
	Key     Key
	Owner   [16]byte
	Version int64
}

type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

type State uint8

const (
	New State = iota + 1
	InFlight
	Completed
	Mismatch
)

type Result struct {
	State    State
	Claim    Claim
	Response Response
}

var ErrStale = errors.New("idempotency: ownership expired or superseded")

// Store implementations must atomically compare fingerprints, acquire
// expiring claims and fence both completion and abandonment by live ownership.
type Store interface {
	Begin(context.Context, Key, [32]byte, time.Duration) (Result, error)
	Complete(context.Context, Claim, Response, time.Duration) error
	Abandon(context.Context, Claim) error
}

type Config struct {
	Store Store
	// Scope must derive the caller from authenticated state. An empty value fails closed.
	Scope                          func(*http.Request) string
	Header                         string
	Required                       bool
	MaxBodyBytes, MaxResponseBytes int64
	TTL, Lease                     time.Duration
	Fingerprint                    func(*http.Request, []byte) ([32]byte, error)
	Final                          func(status int) bool
}

func validField(v string) bool {
	return v != "" && len(v) <= 512 && utf8.ValidString(v) && !strings.ContainsAny(v, "\x00\r\n") && strings.TrimSpace(v) == v
}

// Fingerprint binds the concrete resource as well as the matched pattern.
// JSON whitespace is insignificant. Preserve duplicate members, number
// spellings and member order rather than merging distinct representations.
func Fingerprint(r *http.Request, b []byte) ([32]byte, error) {
	query, err := command.Query(r.URL)
	if err != nil {
		return [32]byte{}, err
	}
	ct, ok := command.Field(r.Header, "Content-Type")
	ce, valid := command.Field(r.Header, "Content-Encoding")
	if !ok || !valid {
		return [32]byte{}, command.ErrInput
	}
	media, _, _ := mime.ParseMediaType(ct)
	if ce == "" && (media == "application/json" || strings.HasSuffix(media, "+json")) {
		var compact bytes.Buffer
		if json.Compact(&compact, b) == nil {
			b = compact.Bytes()
		}
	}
	h := sha256.New()
	for _, s := range []string{"v1", r.Method, r.Pattern, r.URL.EscapedPath(), query, ct, ce} {
		h.Write(binary.BigEndian.AppendUint64(nil, uint64(len(s))))
		_, _ = io.WriteString(h, s)
	}
	h.Write(b)
	return [32]byte(h.Sum(nil)), nil
}

func final(status int) bool { return status >= 200 && status < 300 || status >= 400 && status < 500 }

// StatusHeader distinguishes a temporary in-flight response from an accepted
// handler receipt. Neither status confirms an external side effect.
const StatusHeader = "Idempotency-Status"

const ReplayHeader = "Idempotency-Replayed"

// ReplayHeaders filters credentials and other response-specific metadata on
// both storage and retrieval, even if the store supplies additional headers.
func ReplayHeaders(h http.Header) http.Header {
	out := make(http.Header)
	for _, key := range []string{"Content-Type", "Content-Language", "Etag"} {
		if v := h.Values(key); len(v) > 0 {
			out[key] = append([]string(nil), v...)
		}
	}
	return out
}

// Middleware is for bounded, non-streaming responses. Place it inside
// authentication and authorisation. Keep the handler deadline below Lease.
func Middleware(c Config) (func(http.Handler) http.Handler, error) {
	return middleware(c, false)
}

// ReceiptMiddleware maps InFlight to an empty 202 with Retry-After,
// Idempotency-Status: in-flight, and
// Mismatch to 409. A handler's own 202 is an accepted receipt, replayed
// for TTL even when Final would discard it. Include a stable identifier in
// its body and query progress separately. Commit the domain key and receipt
// with the state change: leases and replay entries can expire.
func ReceiptMiddleware(c Config) (func(http.Handler) http.Handler, error) {
	if final := c.Final; final != nil {
		c.Final = func(status int) bool { return status == http.StatusAccepted || final(status) }
	}
	return middleware(c, true)
}

func middleware(c Config, receipts bool) (func(http.Handler) http.Handler, error) {
	if c.Header == "" {
		c.Header = "Idempotency-Key"
	}
	if c.Store == nil || c.Scope == nil || !httpguts.ValidHeaderFieldName(c.Header) || !command.ValidLimit(c.MaxBodyBytes) || !command.ValidLimit(c.MaxResponseBytes) || c.TTL < time.Microsecond || c.Lease < time.Microsecond {
		return nil, errors.New("idempotency: invalid configuration")
	}
	if c.Fingerprint == nil {
		c.Fingerprint = Fingerprint
	}
	if c.Final == nil {
		c.Final = final
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			value, ok := command.Field(r.Header, c.Header)
			if ok && value == "" && !c.Required {
				next.ServeHTTP(w, r)
				return
			}
			if !ok || !validField(value) {
				command.Fail(w, r, 400)
				return
			}
			key := Key{c.Scope(r), value}
			if !validField(key.Scope) {
				command.Fail(w, r, 401)
				return
			}
			b, err := command.Body(r, c.MaxBodyBytes)
			if errors.Is(err, command.ErrSize) {
				command.Fail(w, r, 413)
				return
			}
			if err != nil {
				command.Fail(w, r, 400)
				return
			}
			fp, err := c.Fingerprint(r, b)
			if err != nil {
				command.Fail(w, r, 400)
				return
			}
			res, err := c.Store.Begin(r.Context(), key, fp, c.Lease)
			if err != nil {
				command.Fail(w, r, 503)
				return
			}
			switch res.State {
			case InFlight:
				w.Header().Set("Retry-After", "1")
				if receipts {
					w.Header().Set("Cache-Control", "no-store")
					w.Header().Set(StatusHeader, "in-flight")
					w.WriteHeader(http.StatusAccepted)
				} else {
					command.Fail(w, r, 409)
				}
			case Mismatch:
				if receipts {
					command.Fail(w, r, 409)
				} else {
					command.Fail(w, r, 422)
				}
			case Completed:
				resp := res.Response
				if resp.Status < 200 || resp.Status > 599 || int64(len(resp.Body)) > c.MaxResponseBytes {
					command.Fail(w, r, 503)
					return
				}
				for k, v := range ReplayHeaders(resp.Header) {
					w.Header()[k] = v
				}
				if receipts {
					setReceiptStatus(w.Header(), resp.Status)
				}
				w.Header().Set(ReplayHeader, "true")
				w.WriteHeader(resp.Status)
				_, _ = w.Write(resp.Body)
			case New:
				if res.Claim.Key != key {
					command.Fail(w, r, 503)
					return
				}
				c.execute(w, r, next, res.Claim, receipts)
			default:
				command.Fail(w, r, 503)
			}
		})
	}, nil
}

// Buffer until ownership has been checked and the decision is durable.
// Panic and overflow leave the claim in flight until the lease expires.
func (c Config) execute(w http.ResponseWriter, r *http.Request, next http.Handler, claim Claim, receipts bool) {
	buf := &capture{header: w.Header().Clone(), remaining: c.MaxResponseBytes}
	next.ServeHTTP(buf, r)
	if buf.overflow {
		command.Fail(w, r, 500)
		return
	}
	if buf.status == 0 {
		buf.WriteHeader(200)
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), 5*time.Second)
	defer cancel()
	var err error
	if c.Final(buf.status) {
		err = c.Store.Complete(ctx, claim, Response{buf.status, ReplayHeaders(buf.sent), buf.body.Bytes()}, c.TTL)
	} else {
		err = c.Store.Abandon(ctx, claim)
	}
	if err != nil {
		command.Fail(w, r, 503)
		return
	}
	clear(w.Header())
	for k, v := range buf.sent {
		w.Header()[k] = v
	}
	if receipts {
		setReceiptStatus(w.Header(), buf.status)
	}
	w.Header().Del(ReplayHeader)
	w.WriteHeader(buf.status)
	_, _ = w.Write(buf.body.Bytes())
}

func setReceiptStatus(h http.Header, status int) {
	h.Del(StatusHeader)
	if status == http.StatusAccepted {
		h.Set(StatusHeader, "accepted")
	}
}

type capture struct {
	header, sent http.Header
	status       int
	body         bytes.Buffer
	remaining    int64
	overflow     bool
}

func (w *capture) Header() http.Header { return w.header }

func (w *capture) WriteHeader(code int) {
	if w.status != 0 {
		return
	}
	if code >= 100 && code < 200 && code != 101 {
		return
	}
	if code < 200 || code > 599 {
		w.overflow = true
		return
	}
	w.status = code
	w.sent = w.header.Clone()
}

func (w *capture) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(200)
	}
	if w.overflow || int64(len(p)) > w.remaining {
		w.overflow = true
		return 0, errors.New("idempotency: response too large")
	}
	w.remaining -= int64(len(p))
	return w.body.Write(p)
}
