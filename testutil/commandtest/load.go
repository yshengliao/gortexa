// Package commandtest drives isolated, in-process signed HTTP fixtures.
package commandtest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yshengliao/gortexa/httpmw/idempotency"
	"github.com/yshengliao/gortexa/httpmw/signature"
)

// Signer uses test-only keys. Apply it after all headers are final.
type Signer struct {
	Principal signature.Principal
	Secret    []byte
}

func (s Signer) Sign(req *http.Request, at time.Time, limit int64) error {
	return signature.Sign(req, s.Principal, s.Secret, at, limit)
}

func (Signer) String() string   { return "[test signer]" }
func (Signer) GoString() string { return "[test signer]" }

// CompareReplay ignores per-attempt metadata but rejects leaked credentials.
func CompareReplay(first, again *httptest.ResponseRecorder) error {
	if first == nil || again == nil || first.Code != again.Code || !bytes.Equal(first.Body.Bytes(), again.Body.Bytes()) {
		return errors.New("commandtest: replay status or body mismatch")
	}
	a, b := first.Result(), again.Result()
	_ = a.Body.Close()
	_ = b.Body.Close()
	if a.Header.Get(idempotency.ReplayHeader) != "" || b.Header.Get(idempotency.ReplayHeader) != "true" ||
		!reflect.DeepEqual(idempotency.ReplayHeaders(a.Header), idempotency.ReplayHeaders(b.Header)) ||
		len(b.Header.Values("Set-Cookie")) > 0 || len(b.Header.Values("Authorization")) > 0 {
		return errors.New("commandtest: replay headers mismatch")
	}
	return nil
}

type Phase struct {
	// Use a distinct name per phase. Repeating a signer weights the mix.
	Name                              string
	Signers                           []Signer
	Path                              string
	Body                              []byte
	Count, Concurrency, ReplayPercent int
	// WantStatus defaults to any 2xx. Set it for expected fault responses.
	WantStatus int
}

type Report struct {
	Name              string
	Requests, Replays int
	PerSecond         float64
	P50, P95, P99     time.Duration
}

// Run measures handler time including middleware. A replay follows its
// original response on the same worker. Unexpected statuses stop the phase.
func (p Phase) Run(ctx context.Context, h http.Handler) (Report, error) {
	out := Report{Name: p.Name}
	if h == nil || p.Name == "" || len(p.Signers) == 0 || p.Count < 1 || p.Count > 1_000_000 || p.Concurrency < 1 || p.Concurrency > 1024 || p.ReplayPercent < 0 || p.ReplayPercent > 100 || len(p.Path) == 0 || p.Path[0] != '/' {
		return out, errors.New("commandtest: invalid phase")
	}
	if _, err := url.ParseRequestURI(p.Path); err != nil || strings.ContainsAny(p.Path, " #") {
		return out, errors.New("commandtest: invalid path")
	}
	call := func(ctx context.Context, i int) (*httptest.ResponseRecorder, time.Duration, error) {
		req := httptest.NewRequestWithContext(ctx, "POST", p.Path, bytes.NewReader(p.Body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Idempotency-Key", p.Name+"-"+strconv.Itoa(i))
		if err := p.Signers[i%len(p.Signers)].Sign(req, time.Now(), int64(len(p.Body))+1); err != nil {
			return nil, 0, err
		}
		w := httptest.NewRecorder()
		start := time.Now()
		h.ServeHTTP(w, req)
		return w, time.Since(start), nil
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	// Number originals in signer order for sampling only. Sampling the
	// round-robin request index would select just one of two signers at 50%.
	slots := len(p.Signers)
	perSlot, extra := p.Count/slots, p.Count%slots
	replayCount := p.Count * p.ReplayPercent / 100
	times := make([]time.Duration, p.Count+replayCount)
	var next atomic.Int64
	var group sync.WaitGroup
	start := time.Now()
	for range min(p.Concurrency, p.Count) {
		group.Go(func() {
			for ctx.Err() == nil {
				i := int(next.Add(1)) - 1
				if i >= p.Count {
					return
				}
				w, d, err := call(ctx, i)
				if err != nil {
					cancel(err)
					return
				}
				ok := w.Code >= 200 && w.Code < 300
				if p.WantStatus != 0 {
					ok = w.Code == p.WantStatus
				}
				if !ok || w.Header().Get(idempotency.ReplayHeader) != "" {
					cancel(fmt.Errorf("commandtest: unexpected original response %d", w.Code))
					return
				}
				times[i] = d
				slot := i % slots
				rank := slot*perSlot + min(slot, extra) + i/slots
				index := rank * p.ReplayPercent / 100
				if (rank+1)*p.ReplayPercent/100 > index {
					again, d, err := call(ctx, i)
					if err == nil {
						err = CompareReplay(w, again)
					}
					if err != nil {
						cancel(err)
						return
					}
					times[p.Count+index] = d
				}
			}
		})
	}
	group.Wait()
	if err := context.Cause(ctx); err != nil {
		return out, err
	}
	out.Requests = len(times)
	out.Replays = replayCount
	out.PerSecond = float64(len(times)) / time.Since(start).Seconds()
	slices.Sort(times)
	percentile := func(p int) time.Duration { return times[(len(times)*p-1)/100] }
	out.P50, out.P95, out.P99 = percentile(50), percentile(95), percentile(99)
	return out, nil
}

// AwaitRecovery checks live invariants on every poll until the backlog drains.
// The callback must check unknown outcomes too and honour the deadline.
func AwaitRecovery(ctx context.Context, interval time.Duration, check func(context.Context) (bool, error)) error {
	if _, ok := ctx.Deadline(); !ok || interval <= 0 || check == nil {
		return errors.New("commandtest: deadline, interval and check required")
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		ok, err := check(ctx)
		if err != nil {
			return err
		}
		if ok {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
	return ctx.Err()
}
