//go:build integration

package passkey_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yshengliao/gortexa/auth/passkey"
	"github.com/yshengliao/gortexa/testutil/pgtest"
)

func challengeDB(t *testing.T, ctx context.Context) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("POSTGRES_TEST_DSN")
	if dsn == "" {
		t.Skip("requires isolated PostgreSQL 18")
	}
	port, err := strconv.ParseUint(os.Getenv("POSTGRES_TEST_PORT"), 10, 16)
	if err != nil {
		t.Fatal("expected fixture port")
	}
	cfg, err := pgxpool.ParseConfig(dsn)
	target := pgtest.Target{Database: "gortexa", User: "postgres", Major: 18, Port: uint16(port), SystemID: os.Getenv("POSTGRES_TEST_SYSTEM_ID")}
	if err != nil || pgtest.GuardCluster(cfg, target) != nil {
		t.Fatal("invalid passkey fixture")
	}
	cfg.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil || pool.Ping(ctx) != nil {
		t.Fatal("passkey fixture unavailable")
	}
	t.Cleanup(pool.Close)
	return pool
}

func TestChallengeProcesses(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	db := challengeDB(t, ctx)
	table := os.Getenv("GORTEXA_CHALLENGE_CHILD")
	child := table != ""
	if !child {
		table = fmt.Sprintf("challenge_%d", time.Now().UnixNano())
	}
	name := pgx.Identifier{table}
	store, err := passkey.NewPostgresStore(db, name, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	b := passkey.Binding{RPID: "example.org", Origin: "https://example.org", Tenant: "north", Account: "alice", Session: "pre-login", Purpose: passkey.Login}
	compete := func(handle string) int32 {
		var won atomic.Int32
		var wg sync.WaitGroup
		for range 25 {
			wg.Go(func() {
				data, err := store.Take(ctx, b, handle)
				if err == nil && string(data) == "synthetic" {
					won.Add(1)
					return
				}
				if !errors.Is(err, passkey.ErrInvalid) || data != nil {
					t.Error("unexpected challenge result")
				}
			})
		}
		wg.Wait()
		return won.Load()
	}
	if child {
		fmt.Println("ready")
		var handle string
		if _, err := fmt.Fscanln(os.Stdin, &handle); err != nil {
			t.Fatal("missing handle")
		}
		fmt.Println(compete(handle))
		return
	}
	if _, err := db.Exec(ctx, store.Schema()); err != nil {
		t.Fatal(err)
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 3*time.Second)
		defer stop()
		if _, err := db.Exec(cleanup, "DROP TABLE "+name.Sanitize()); err != nil {
			t.Error(err)
		}
	}()
	handle, err := store.Issue(ctx, b, []byte("synthetic"))
	if err != nil {
		t.Fatal(err)
	}
	cancelled, stop := context.WithCancel(ctx)
	stop()
	if state, err := store.Take(cancelled, b, handle); state != nil || !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled challenge consumption")
	}
	wrong := b
	wrong.Account = "bob"
	if _, err := store.Take(ctx, wrong, handle); !errors.Is(err, passkey.ErrInvalid) {
		t.Fatal("cross-account")
	}
	wrong = b
	wrong.Purpose = passkey.Register
	if _, err := store.Take(ctx, wrong, handle); !errors.Is(err, passkey.ErrInvalid) {
		t.Fatal("cross-purpose")
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, exe, "-test.run=^TestChallengeProcesses$")
	cmd.Env = append(os.Environ(), "GORTEXA_CHALLENGE_CHILD="+table)
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	scan := bufio.NewScanner(out)
	if !scan.Scan() || scan.Text() != "ready" {
		cancel()
		_ = cmd.Wait()
		t.Fatal("second process not ready")
	}
	_, writeErr := fmt.Fprintln(in, handle)
	_ = in.Close()
	won := compete(handle)
	var result string
	if scan.Scan() {
		result = scan.Text()
	}
	for scan.Scan() {
	}
	other, parseErr := strconv.Atoi(result)
	if err := cmd.Wait(); err != nil || writeErr != nil || parseErr != nil || int(won)+other != 1 {
		t.Fatal("expected exactly one of 50 successful consumers")
	}
	t.Log("two processes, one successful consumption in 50 attempts")
	handle, err = store.Issue(ctx, b, []byte("synthetic"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(ctx, "UPDATE "+name.Sanitize()+" SET expires_at=clock_timestamp()"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Take(ctx, b, handle); !errors.Is(err, passkey.ErrInvalid) {
		t.Fatal("expired challenge accepted")
	}
	if n, err := store.Prune(ctx, 10); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	missing, err := passkey.NewPostgresStore(db, pgx.Identifier{table + "_missing"}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if data, err := missing.Take(ctx, b, handle); data != nil || !errors.Is(err, passkey.ErrUnavailable) || strings.Contains(err.Error(), table) {
		t.Fatal("unsafe store failure")
	}
}
