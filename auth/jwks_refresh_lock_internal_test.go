package auth

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

// TestKeySetKnownKidDoesNotBlockOnRefresh pins that a refresh runs outside the
// key-set lock. A refresh is triggered on the request path by any token naming
// an unknown kid, which an unauthenticated caller can send once per
// jwksMinRefreshGap; if the fetch (up to jwksFetchTimeout) ran under the
// mutex, every other verification on the server would stall behind it
// whenever the issuer is slow, and the code's own promise that an outage never
// locks out tokens signed by known keys would not hold. Real time, not
// synctest: a goroutine blocked on a mutex is not durably blocked, so a fake
// clock could not advance past the stub's sleep.
func TestKeySetKnownKidDoesNotBlockOnRefresh(t *testing.T) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]crypto.PublicKey{"k1": &k.PublicKey}
	const fetchDelay = 500 * time.Millisecond
	fetchStarted := make(chan struct{})
	var startOnce sync.Once
	ks := &KeySet{
		keys:        keys,
		fetchedAt:   time.Now(),
		attemptedAt: time.Now().Add(-time.Hour),
		fetch: func(context.Context) (map[string]crypto.PublicKey, error) {
			startOnce.Do(func() { close(fetchStarted) })
			time.Sleep(fetchDelay)
			return keys, nil
		},
	}

	refreshDone := make(chan struct{})
	go func() {
		defer close(refreshDone)
		ks.key(context.Background(), "made-up") // attacker-chosen kid triggers a refresh
	}()
	<-fetchStarted

	start := time.Now()
	if _, ok := ks.key(context.Background(), "k1"); !ok {
		t.Fatal("known kid lost while a refresh was in flight")
	}
	if d := time.Since(start); d > fetchDelay/4 {
		t.Fatalf("known-kid lookup blocked %v behind an in-flight refresh (fetch takes %v)", d, fetchDelay)
	}
	<-refreshDone
}

// TestKeySetConcurrentUnknownKidsFetchOnce pins the companion property: with
// the fetch outside the lock, a burst of unknown-kid lookups still produces
// one fetch, not one per caller — the refresh gap is claimed under the lock
// before the fetch starts.
func TestKeySetConcurrentUnknownKidsFetchOnce(t *testing.T) {
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	keys := map[string]crypto.PublicKey{"k1": &k.PublicKey}
	var fetches atomic.Int32
	ks := &KeySet{
		keys:        keys,
		fetchedAt:   time.Now(),
		attemptedAt: time.Now().Add(-time.Hour),
		fetch: func(context.Context) (map[string]crypto.PublicKey, error) {
			fetches.Add(1)
			time.Sleep(100 * time.Millisecond)
			return keys, nil
		},
	}
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() { ks.key(context.Background(), "made-up") })
	}
	wg.Wait()
	if n := fetches.Load(); n != 1 {
		t.Fatalf("fetches = %d, want 1", n)
	}
	// The refreshed set is what later lookups see.
	if _, ok := ks.key(context.Background(), "k1"); !ok {
		t.Fatal("known kid missing after refresh")
	}
}

func TestKeySetWaitsForRotatedKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rotated := &ecdsa.PublicKey{}
		release := make(chan struct{})
		var calls atomic.Int32
		ks := &KeySet{
			fetch: func(context.Context) (map[string]crypto.PublicKey, error) {
				calls.Add(1)
				<-release
				return map[string]crypto.PublicKey{"new": rotated}, nil
			},
		}
		lookup := func(ctx context.Context, results chan<- bool) {
			k, ok := ks.key(ctx, "new")
			results <- ok && k == rotated
		}
		const count = 9
		results := make(chan bool, count)
		go lookup(t.Context(), results)
		synctest.Wait()
		for i := 1; i < count; i++ {
			go lookup(t.Context(), results)
		}
		ctx, cancel := context.WithCancel(t.Context())
		cancelled := make(chan bool, 1)
		go lookup(ctx, cancelled)
		synctest.Wait()
		if len(results) != 0 || len(cancelled) != 0 {
			t.Error("lookup returned before rotation finished")
		}
		cancel()
		synctest.Wait()
		select {
		case ok := <-cancelled:
			if ok {
				t.Error("cancelled lookup succeeded")
			}
		default:
			t.Error("cancelled lookup still waiting for refresh")
		}
		close(release)
		hits := 0
		for range count {
			if <-results {
				hits++
			}
		}
		if hits != count || calls.Load() != 1 {
			t.Fatalf("hits=%d fetches=%d, want %d/1", hits, calls.Load(), count)
		}
	})
}

func TestKeySetFailedRefreshWakesWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var calls atomic.Int32
		ks := &KeySet{
			keys: map[string]crypto.PublicKey{"known": &ecdsa.PublicKey{}},
			fetch: func(context.Context) (map[string]crypto.PublicKey, error) {
				calls.Add(1)
				<-release
				return nil, context.DeadlineExceeded
			},
		}
		results := make(chan bool, 2)
		for range 2 {
			go func() {
				_, ok := ks.key(t.Context(), "unknown")
				results <- ok
			}()
		}
		synctest.Wait()
		close(release)
		for range 2 {
			if <-results {
				t.Error("unknown key resolved after failure")
			}
		}
		if _, ok := ks.key(t.Context(), "known"); !ok {
			t.Error("cached key lost after failure")
		}
		if _, ok := ks.key(t.Context(), "unknown"); ok || calls.Load() != 1 {
			t.Error("failed refresh did not respect the gap")
		}
	})
}

func TestKeySetRefreshPanicReleasesWaiters(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		ks := &KeySet{fetch: func(context.Context) (map[string]crypto.PublicKey, error) {
			<-release
			panic("transport failed")
		}}
		go func() {
			defer func() {
				if recover() != "transport failed" {
					t.Error("expected transport panic")
				}
			}()
			ks.key(t.Context(), "new")
		}()
		synctest.Wait()
		done := make(chan bool, 1)
		go func() {
			_, ok := ks.key(t.Context(), "new")
			done <- ok
		}()
		synctest.Wait()
		close(release)
		if <-done {
			t.Error("unexpected key after transport panic")
		}
		synctest.Wait()
		if ks.refreshing != nil {
			t.Error("refresh still in progress")
		}
	})
}
