package client

import (
	"context"
	"errors"
	"io"
	"math"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.opentelemetry.io/otel/propagation"
	"golang.org/x/net/http/httpguts"
)

// Outcome describes evidence for a side effect. A zero value never confirms one.
type Outcome uint8

const (
	Unknown Outcome = iota
	NotSent
	Confirmed
	Rejected
)

var (
	ErrCircuitOpen      = errors.New("outbound circuit open")
	ErrInvalidAttempt   = errors.New("invalid outbound request")
	ErrAttemptFailed    = errors.New("outbound request failed")
	ErrResponseTooLarge = errors.New("outbound response exceeds limit")
)

type AttemptResult struct {
	Outcome    Outcome
	StatusCode int
	Header     http.Header
	Body       []byte
}

// AttemptConfig is scoped to one provider. Classify sees only complete replies.
// It must be concurrency-safe and explicitly recognise a confirmation or rejection.
// Set both breaker fields to zero to disable the circuit.
type AttemptConfig struct {
	Timeout          time.Duration
	MaxResponseBytes int64
	Classify         func(status int, header http.Header, body []byte) Outcome
	FailureThreshold int
	Cooldown         time.Duration
}

// SingleAttemptClient sends requests over fresh HTTP/1 connections. Use a
// separate client for each provider to isolate failure counts.
type SingleAttemptClient struct {
	transport *http.Transport
	config    AttemptConfig
	breaker   attemptBreaker
}

func NewSingleAttemptClient(cfg AttemptConfig) (*SingleAttemptClient, error) {
	if cfg.Timeout <= 0 || cfg.MaxResponseBytes <= 0 || cfg.MaxResponseBytes == math.MaxInt64 {
		return nil, errors.New("positive timeout and bounded response size required")
	}
	if cfg.FailureThreshold < 0 || cfg.Cooldown < 0 || (cfg.FailureThreshold == 0) != (cfg.Cooldown == 0) {
		return nil, errors.New("configure both failure threshold and cooldown")
	}
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	// No pooled connection, HTTP/2 stream replay, environment proxy, redirect
	// handling or transparent decompression. An Idempotency-Key must not cause
	// the transport to repeat a request after a lost response.
	tr := &http.Transport{Protocols: protocols, DisableKeepAlives: true, DisableCompression: true,
		DialContext:         (&net.Dialer{Timeout: cfg.Timeout}).DialContext,
		TLSHandshakeTimeout: cfg.Timeout, MaxResponseHeaderBytes: 1 << 20}
	return &SingleAttemptClient{config: cfg, transport: tr}, nil
}

func validAttempt(r *http.Request) bool {
	if r == nil || r.URL == nil || r.URL.Hostname() == "" || r.URL.User != nil || r.URL.Opaque != "" || r.RequestURI != "" ||
		(r.URL.Scheme != "http" && r.URL.Scheme != "https") || !httpguts.ValidHostHeader(r.URL.Host) ||
		(r.Method != "" && !httpguts.ValidHeaderFieldName(r.Method)) || r.Method == "CONNECT" ||
		(r.ContentLength > 0 && r.Body == nil) {
		return false
	}
	if r.Host != "" && r.Host != r.URL.Host {
		return false
	}
	if port := r.URL.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return false
		}
	}
	for name, values := range r.Header {
		if strings.EqualFold(name, "Upgrade") || !httpguts.ValidHeaderFieldName(name) {
			return false
		}
		for _, v := range values {
			if !httpguts.ValidHeaderFieldValue(v) {
				return false
			}
		}
	}
	return true
}

// Do takes ownership of the request body, including on early rejection.
// A lost reply stays Unknown even if the call timed out. Reconcile it with
// the provider before deciding whether a new call is safe.
func (c *SingleAttemptClient) Do(req *http.Request) (AttemptResult, error) {
	res := AttemptResult{Outcome: NotSent}
	reject := func(err error) (AttemptResult, error) {
		if req != nil && req.Body != nil {
			_ = req.Body.Close()
		}
		return res, err
	}
	if !validAttempt(req) {
		return reject(ErrInvalidAttempt)
	}
	parent := req.Context()
	if err := parent.Err(); err != nil {
		return reject(err)
	}
	gen, ok := c.breaker.begin(c.config)
	if !ok {
		return reject(ErrCircuitOpen)
	}
	result := neutral
	defer func() { c.breaker.finish(c.config, gen, result) }()
	ctx, cancel := context.WithTimeout(parent, c.config.Timeout)
	defer cancel()
	r := req.Clone(ctx)
	if r.Header == nil {
		r.Header = make(http.Header)
	}
	r.GetBody = nil
	// Never forward caller-supplied tracing headers or baggage.
	for key := range r.Header {
		if strings.EqualFold(key, "traceparent") || strings.EqualFold(key, "tracestate") || strings.EqualFold(key, "baggage") {
			delete(r.Header, key)
		}
	}
	propagation.TraceContext{}.Inject(ctx, propagation.HeaderCarrier(r.Header))
	res.Outcome = Unknown
	resp, err := c.transport.RoundTrip(r)
	if err == nil {
		defer func() { _ = resp.Body.Close() }()
		res.StatusCode = resp.StatusCode
		res.Header = resp.Header
		res.Body, err = io.ReadAll(io.LimitReader(resp.Body, c.config.MaxResponseBytes+1))
	}
	if err != nil {
		res.Body = nil
		if parent.Err() != nil {
			return res, parent.Err()
		}
		result = failed
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		return res, ErrAttemptFailed
	}
	result = healthy
	if res.StatusCode == http.StatusTooManyRequests || res.StatusCode >= 500 {
		result = failed
	}
	if int64(len(res.Body)) > c.config.MaxResponseBytes {
		res.Body = nil
		result = failed
		return res, ErrResponseTooLarge
	}
	if c.config.Classify != nil {
		switch o := c.config.Classify(res.StatusCode, res.Header, res.Body); o {
		case Confirmed, Rejected:
			res.Outcome = o
		}
	}
	return res, nil
}

type attemptHealth uint8

const (
	neutral attemptHealth = iota
	healthy
	failed
)

type attemptBreaker struct {
	mu         sync.Mutex
	generation uint64
	failures   int
	until      time.Time
	probing    bool
}

func (b *attemptBreaker) begin(cfg AttemptConfig) (uint64, bool) {
	if cfg.FailureThreshold == 0 {
		return 0, true
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.until.IsZero() {
		if b.probing || time.Now().Before(b.until) {
			return 0, false
		}
		b.probing = true
	}
	return b.generation, true
}

func (b *attemptBreaker) finish(cfg AttemptConfig, gen uint64, result attemptHealth) {
	if cfg.FailureThreshold == 0 {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if gen != b.generation {
		return
	}
	probe := b.probing
	b.probing = false
	switch result {
	case neutral:
		return
	case healthy:
		b.failures = 0
		if probe {
			b.generation++
			b.until = time.Time{}
		}
	case failed:
		b.failures++
		if probe || b.failures >= cfg.FailureThreshold {
			b.generation++
			b.until = time.Now().Add(cfg.Cooldown)
		}
	}
}
