//go:build integration

package storage_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yshengliao/gortexa/httpmw/idempotency"
	"github.com/yshengliao/gortexa/httpmw/idempotency/pgstore"
	"github.com/yshengliao/gortexa/httpmw/signature"
	"github.com/yshengliao/gortexa/testutil/commandtest"
)

func commandStore(t *testing.T, ctx context.Context) (*pgstore.PostgresStore, *pgxpool.Pool, string) {
	t.Helper()
	pool := leasePool(t)
	name := pgx.Identifier{fmt.Sprintf("idem_test_%d", time.Now().UnixNano())}
	store, err := pgstore.New(pool, name)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, store.Schema()); err != nil {
		t.Fatal("could not create isolated command fixture", err)
	}
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		if _, err := pool.Exec(cleanup, "DROP TABLE "+name.Sanitize()); err != nil {
			t.Error("could not drop fixture")
		}
	})
	return store, pool, name.Sanitize()
}

func TestIdempotencyLease(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	store, pool, table := commandStore(t, ctx)
	key := idempotency.Key{Scope: "tenant", Value: "request"}
	begin := func(fp byte, want idempotency.State) idempotency.Result {
		t.Helper()
		result, err := store.Begin(ctx, key, [32]byte{fp}, time.Minute)
		if err != nil || result.State != want {
			t.Fatal(result.State, err)
		}
		return result
	}
	expire := func(field string) {
		t.Helper()
		if _, err := pool.Exec(ctx, "UPDATE "+table+" SET "+field+"=clock_timestamp()-interval '1 minute'"); err != nil {
			t.Fatal(err)
		}
	}
	first := begin(1, idempotency.New).Claim
	begin(1, idempotency.InFlight)
	begin(2, idempotency.Mismatch)
	expire("lease_until")
	complete := func(c idempotency.Claim) error {
		return store.Complete(ctx, c, idempotency.Response{Status: 204}, time.Hour)
	}
	if !errors.Is(complete(first), idempotency.ErrStale) {
		t.Fatal("expired claim completed")
	}
	newer := begin(1, idempotency.New).Claim
	if newer.Version != first.Version+1 || newer.Owner == first.Owner {
		t.Fatal("claim not fenced")
	}
	if !errors.Is(store.Abandon(ctx, first), idempotency.ErrStale) || !errors.Is(complete(first), idempotency.ErrStale) {
		t.Fatal("previous claimant changed record")
	}
	if err := complete(newer); err != nil {
		t.Fatal(err)
	}
	if got := begin(1, idempotency.Completed); got.Response.Status != 204 || len(got.Response.Body) != 0 {
		t.Fatal("empty response lost")
	}
	begin(2, idempotency.Mismatch)
	expire("expires_at")
	next := begin(2, idempotency.New).Claim
	if err := store.Abandon(ctx, next); err != nil {
		t.Fatal(err)
	}
	fresh := begin(2, idempotency.New).Claim
	if err := complete(first); !errors.Is(err, idempotency.ErrStale) {
		t.Fatal("stale owner matched reset version")
	}
	if err := complete(fresh); err != nil {
		t.Fatal(err)
	}
}

func TestIdempotencySignedConcurrency(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	store, _, _ := commandStore(t, ctx)
	keys := map[signature.Principal][]signature.Key{}
	for i, name := range []string{"north", "south"} {
		keys[signature.Principal{Tenant: name}] = []signature.Key{{Secret: bytes.Repeat([]byte{byte(i + 1)}, 32)}}
	}
	auth, err := signature.New(signature.Config{Keys: keys, MaxAge: time.Minute, MaxBodyBytes: 256})
	if err != nil {
		t.Fatal(err)
	}
	dedup, err := idempotency.Middleware(idempotency.Config{Store: store, Scope: signature.Scope, Required: true, MaxBodyBytes: 128, MaxResponseBytes: 128, TTL: time.Hour, Lease: time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	release := make(chan struct{})
	h := auth(dedup(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != "command" {
			t.Error("body not restored")
		}
		if calls.Add(1) == 1 {
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
		w.Header().Set("Set-Cookie", "private")
		w.Header().Set("Authorization", "private")
		w.Header().Set("Content-Type", "application/octet-stream")
		if r.URL.Path == "/retry" {
			w.WriteHeader(503)
			return
		}
		w.WriteHeader(201)
		_, _ = io.WriteString(w, signature.Scope(r)+"\x00exact")
	})))
	request := func(tenant, path, body, key string) *http.Request {
		p := signature.Principal{Tenant: tenant}
		r := httptest.NewRequestWithContext(ctx, "POST", path, strings.NewReader(body))
		r.Header.Set("Idempotency-Key", key)
		if err := signature.Sign(r, p, keys[p][0].Secret, time.Now(), 256); err != nil {
			t.Fatal(err)
		}
		return r
	}
	serve := func(r *http.Request) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	answers := make(chan *httptest.ResponseRecorder, 50)
	start := make(chan struct{})
	for range 50 {
		req := request("north", "/orders/1", "command", "id1")
		go func() { <-start; answers <- serve(req) }()
	}
	close(start)
	for range 49 {
		select {
		case w := <-answers:
			if w.Code != 409 || w.Header().Get("Retry-After") == "" {
				t.Fatalf("overlap got %d", w.Code)
			}
		case <-ctx.Done():
			t.Fatal("overlap timed out")
		}
	}
	close(release)
	first := <-answers
	replay := serve(request("north", "/orders/1", "command", "id1"))
	if calls.Load() != 1 || first.Code != 201 || first.Header().Get("Set-Cookie") == "" || replay.Code != 201 || replay.Body.String() != first.Body.String() || replay.Body.String() != "north:\x00exact" || replay.Header().Get(idempotency.ReplayHeader) != "true" || replay.Header().Get("Set-Cookie") != "" || replay.Header().Get("Authorization") != "" || replay.Header().Get("Content-Type") != "application/octet-stream" {
		t.Fatal("replay mismatch", first.Code, replay.Code, calls.Load())
	}
	for _, r := range []*http.Request{request("north", "/orders/1", "other", "id1"), request("north", "/orders/2", "command", "id1"), request("north", "/orders/1?a=b", "command", "id1")} {
		if w := serve(r); w.Code != 422 {
			t.Fatal("mismatch", w.Code)
		}
	}
	if w := serve(request("south", "/orders/1", "command", "id1")); w.Code != 201 || w.Body.String() != "south:\x00exact" || calls.Load() != 2 {
		t.Fatal("scope leaked")
	}
	for range 2 {
		if w := serve(request("north", "/retry", "command", "id2")); w.Code != 503 {
			t.Fatal(w.Code)
		}
	}
	if calls.Load() != 4 {
		t.Fatal("transient failure recorded")
	}
}

func TestSignedPhase(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	store, pool, table := commandStore(t, ctx)
	signers := []commandtest.Signer{
		{Principal: signature.Principal{Tenant: "first"}, Secret: bytes.Repeat([]byte("x"), 32)},
		{Principal: signature.Principal{Tenant: "second"}, Secret: bytes.Repeat([]byte("y"), 32)},
	}
	keys := map[signature.Principal][]signature.Key{}
	for _, s := range signers {
		keys[s.Principal] = []signature.Key{{Secret: s.Secret}}
	}
	auth, err := signature.New(signature.Config{Keys: keys, MaxAge: time.Minute, MaxBodyBytes: 256})
	if err != nil {
		t.Fatal(err)
	}
	mw, err := idempotency.Middleware(idempotency.Config{Store: store, Scope: signature.Scope, Required: true, Lease: time.Minute, TTL: time.Hour, MaxBodyBytes: 256, MaxResponseBytes: 256})
	if err != nil {
		t.Fatal(err)
	}
	var executed atomic.Int64
	commands := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		executed.Add(1)
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Set-Cookie", "private")
		_, _ = io.WriteString(w, signature.Scope(r)+"\x00"+r.Header.Get("Idempotency-Key"))
	}))
	var first, second atomic.Int64
	h := auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		commands.ServeHTTP(w, r)
		if w.Header().Get(idempotency.ReplayHeader) == "true" {
			principal, _ := signature.FromContext(r.Context())
			switch principal.Tenant {
			case "first":
				first.Add(1)
			case "second":
				second.Add(1)
			}
		}
	}))
	req := httptest.NewRequest("POST", "/commands", nil)
	req.Header.Set("Idempotency-Key", "one")
	if err := signers[0].Sign(req, time.Now(), 256); err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Idempotency-Key", "changed")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 401 {
		t.Fatal(w.Code)
	}
	report, err := (commandtest.Phase{Name: "normal", Signers: signers, Path: "/commands", Body: []byte("{}"), Count: 100, Concurrency: 8, ReplayPercent: 50}).Run(ctx, h)
	if err != nil || report.Requests != 150 || report.Replays != 50 || report.PerSecond <= 0 || report.P99 < report.P50 || executed.Load() != 100 {
		t.Fatal(report, err, executed.Load())
	}
	if first.Load() != 25 || second.Load() != 25 {
		t.Fatalf("replays per tenant: %d/%d", first.Load(), second.Load())
	}
	t.Logf("%+v replays per tenant: %d/%d", report, first.Load(), second.Load())
	if err := commandtest.AwaitRecovery(ctx, time.Millisecond, func(ctx context.Context) (bool, error) {
		var n, scopes int
		err := pool.QueryRow(ctx, "SELECT count(*),count(distinct scope) FROM "+table+" WHERE status=200").Scan(&n, &scopes)
		return n == 100 && scopes == 2, err
	}); err != nil {
		t.Fatal(err)
	}
}
