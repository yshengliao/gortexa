package commandtest

import (
	"net/http"
	"slices"
	"sync"
	"time"
)

type Fault uint8

const (
	Healthy Fault = iota
	Timeout
	FailBeforeCommit
	DropAfterCommit
)

type Receipt struct {
	Key       string
	Fault     Fault
	Committed bool
}

// Provider is for synthetic fixtures only. It records every call, including
// repeated keys, without storing the payload or authorisation headers.
type Provider struct {
	mu    sync.Mutex
	mode  Fault
	calls []Receipt
}

func (p *Provider) Set(mode Fault) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.mode = mode
}

func (p *Provider) Calls() []Receipt {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.calls)
}

func (p *Provider) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	f := p.mode
	p.calls = append(p.calls, Receipt{Key: r.Header.Get("Idempotency-Key"), Fault: f, Committed: f == Healthy || f == DropAfterCommit})
	p.mu.Unlock()
	switch f {
	case Healthy:
		_, _ = w.Write([]byte("confirmed"))
	case Timeout:
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
			w.WriteHeader(http.StatusGatewayTimeout)
		}
	case DropAfterCommit:
		panic(http.ErrAbortHandler)
	default:
		w.WriteHeader(http.StatusServiceUnavailable)
	}
}
