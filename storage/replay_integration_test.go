//go:build integration

package storage_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/yshengliao/gortexa/httpmw/idempotency"
	"github.com/yshengliao/gortexa/httpmw/signature"
	"github.com/yshengliao/gortexa/httpmw/signature/pgreplay"
)

func TestReplayReplicas(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	name := pgx.Identifier{fmt.Sprintf("nonce_test_%d", time.Now().UnixNano())}
	pool := leasePool(t)
	a, err := pgreplay.New(pool, name)
	if err != nil {
		t.Fatal(err)
	}
	b, err := pgreplay.New(leasePool(t), name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = pool.Exec(ctx, a.Schema()); err != nil {
		t.Fatal("create nonce fixture")
	}
	t.Cleanup(func() {
		cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		if _, err := pool.Exec(cleanup, "DROP TABLE IF EXISTS "+name.Sanitize()); err != nil {
			t.Error("drop nonce fixture")
		}
	})
	principal := signature.Principal{Tenant: "north"}
	secret := []byte(strings.Repeat("a", 32))
	cfg := signature.Config{Keys: map[signature.Principal][]signature.Key{principal: {{Secret: secret}}}, MaxAge: time.Minute, FutureSkew: time.Second, MaxBodyBytes: 128}
	var calls atomic.Int32
	var handlers []http.Handler
	for _, store := range []*pgreplay.Store{a, b} {
		verify, err := signature.NewV2(cfg, signature.ReplayConfig{Guard: store, Timeout: 5 * time.Second})
		if err != nil {
			t.Fatal(err)
		}
		handlers = append(handlers, verify(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(204) })))
	}
	r := httptest.NewRequest("GET", "/demo", nil)
	if err := signature.SignV2(r, principal, secret, time.Now(), 128); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := range 50 {
		wg.Go(func() {
			<-start
			w := httptest.NewRecorder()
			handlers[i%2].ServeHTTP(w, r.Clone(ctx))
			if w.Code != 204 && w.Code != 401 {
				t.Errorf("unexpected response %d", w.Code)
			}
		})
	}
	close(start)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatal(calls.Load())
	}
	var retained bool
	if err := pool.QueryRow(ctx, "SELECT expires_at>clock_timestamp()+interval '45 seconds' FROM "+name.Sanitize()).Scan(&retained); err != nil || !retained {
		t.Fatal("missing retention")
	}
	for _, p := range []signature.Principal{{Tenant: "south"}, {Tenant: "north", Operator: "ops"}} {
		if ok, err := b.Consume(ctx, p, r.Header.Get(signature.NonceHeader), time.Minute); err != nil || !ok {
			t.Fatal("wrong scope")
		}
	}
	// Re-signing a command must reach the existing receipt, not repeat work.
	receipts, _, _ := commandStore(t, ctx)
	dedup, err := idempotency.Middleware(idempotency.Config{Store: receipts, Scope: signature.Scope, Required: true, MaxBodyBytes: 128, MaxResponseBytes: 128, Lease: time.Minute, TTL: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	commands := 0
	for i, g := range []*pgreplay.Store{a, b} {
		verify, err := signature.NewV2(cfg, signature.ReplayConfig{Guard: g, Timeout: time.Second})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequestWithContext(ctx, "POST", "/demo", strings.NewReader("command"))
		req.Header.Set("Idempotency-Key", "same-order")
		if err := signature.SignV2(req, principal, secret, time.Now(), 128); err != nil {
			t.Fatal(err)
		}
		w := httptest.NewRecorder()
		verify(dedup(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			commands++
			w.WriteHeader(201)
			_, _ = w.Write([]byte("receipt"))
		}))).ServeHTTP(w, req)
		if w.Code != 201 || w.Body.String() != "receipt" || commands != 1 || (w.Header().Get(idempotency.ReplayHeader) == "true") != (i == 1) {
			t.Fatal("unexpected command replay", w.Code, commands)
		}
	}
	if _, err := pool.Exec(ctx, "DROP TABLE "+name.Sanitize()); err != nil {
		t.Fatal("remove fixture")
	}
	w := httptest.NewRecorder()
	handlers[0].ServeHTTP(w, r)
	if w.Code != 503 || strings.Contains(w.Body.String(), name[0]) || calls.Load() != 1 {
		t.Fatal("did not fail closed")
	}
}
