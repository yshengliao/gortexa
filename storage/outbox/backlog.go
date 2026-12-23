package outbox

import (
	"context"
	"sync/atomic"
	"time"
)

// Backlog caches one store's counts for local scrapes. Use one refresher
// per Backlog. Do not copy a Backlog after first use.
type Backlog struct{ latest atomic.Pointer[sample] }
type sample struct {
	pending, parked int64
	at              time.Time
}

// Refresh runs outside the scrape path. A failed query preserves the last
// sample and its age. Supply a bounded context.
func (b *Backlog) Refresh(ctx context.Context, s *Store) error {
	at := time.Now()
	pending, parked, err := s.Counts(ctx)
	if err != nil {
		return err
	}
	b.latest.Store(&sample{pending, parked, at})
	return nil
}

// Snapshot reports the last successful counts, including stale ones.
// Fresh is false before the first refresh and after maxAge.
func (b *Backlog) Snapshot(maxAge time.Duration) (pending, parked int64, fresh bool) {
	v := b.latest.Load()
	if v == nil {
		return 0, 0, false
	}
	return v.pending, v.parked, time.Since(v.at) < maxAge
}
