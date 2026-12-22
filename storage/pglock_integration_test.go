//go:build integration

package storage_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/yshengliao/gortexa/storage/pglock"
)

func TestTransactionLock(t *testing.T) {
	for _, source := range []string{"POSTGRES_TEST_DSN", "PGBOUNCER_DSN"} {
		t.Run(source, func(t *testing.T) {
			pool := fixturePool(t, source)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			key := pglock.LockKey{Namespace: "tx", Name: "orders"}
			rollback := errors.New("rollback")
			fn := func(pgx.Tx) error { return nil }
			ran, err := pglock.RunTx(ctx, pool, key, func(tx pgx.Tx) error {
				if ok, e := pglock.RunTx(ctx, pool, key, fn); ok || e != nil {
					return errors.New("overlapping transaction lock")
				}
				return rollback
			})
			if !ran || !errors.Is(err, rollback) {
				t.Fatal("rollback failed", err)
			}
			if ran, err = pglock.RunTx(ctx, pool, key, fn); !ran || err != nil {
				t.Fatal("transaction lock leaked")
			}
		})
	}
}

// Signal when TryRun selects on the second waiter's context, after joining.
type observedWaiter struct {
	context.Context
	once   sync.Once
	joined chan struct{}
}

func (w *observedWaiter) Done() <-chan struct{} {
	w.once.Do(func() { close(w.joined) })
	return w.Context.Done()
}

func TestSessionLock(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
	defer cancel()
	pool := fixturePool(t, "POSTGRES_TEST_DSN")
	opts := pglock.Options{WorkTimeout: 5 * time.Second, CheckInterval: 200 * time.Millisecond}
	if _, err := pglock.NewSessionGroup(pool, opts); err == nil {
		t.Fatal("missing affinity accepted")
	}
	opts.SessionAffinity = true
	group, err := pglock.NewSessionGroup(pool, opts)
	if err != nil {
		t.Fatal(err)
	}
	rival, err := pglock.NewSessionGroup(fixturePool(t, "POSTGRES_TEST_DSN"), opts)
	if err != nil {
		t.Fatal(err)
	}
	key := pglock.LockKey{Namespace: "reports", Name: "daily"}
	first, disconnect := context.WithCancel(ctx)
	defer disconnect()
	entered := make(chan struct{})
	release := make(chan struct{})
	firstDone := make(chan error, 1)
	expected := errors.New("shared callback result")
	go func() {
		_, err := group.TryRun(first, key, func(work context.Context) error {
			close(entered)
			select {
			case <-release:
				return expected
			case <-work.Done():
				return work.Err()
			}
		})
		firstDone <- err
	}()
	select {
	case <-ctx.Done():
		t.Fatal("no claim")
	case <-entered:
	}
	disconnect()
	if !errors.Is(<-firstDone, context.Canceled) {
		t.Fatal("caller did not disconnect")
	}
	noop := func(context.Context) error { return nil }
	if ran, err := rival.TryRun(ctx, key, noop); ran || err != nil {
		t.Fatal("concurrent owner", ran, err)
	}
	if ran, err := rival.TryRun(ctx, pglock.LockKey{Namespace: "other", Name: key.Name}, noop); !ran || err != nil {
		t.Fatal("namespace collision", err)
	}
	second := &observedWaiter{Context: ctx, joined: make(chan struct{})}
	result := make(chan error, 1)
	go func() {
		ran, err := group.TryRun(second, key, noop)
		if !ran {
			err = errors.New("waiter missed shared execution")
		}
		result <- err
	}()
	select {
	case <-ctx.Done():
		t.Fatal("waiter did not join")
	case <-second.joined:
	}
	close(release)
	if err := <-result; !errors.Is(err, expected) {
		t.Fatal(err)
	}
	if ran, err := rival.TryRun(ctx, key, noop); !ran || err != nil {
		t.Fatal("lock remained after callback", err)
	}
}

func TestSessionLockLost(t *testing.T) {
	for _, mode := range []string{"running", "unlock"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			control := fixturePool(t, "POSTGRES_TEST_DSN")
			cfg := control.Config()
			cfg.MaxConns = 1
			// Only terminate a freshly created backend belonging to this fixture.
			name := fmt.Sprintf("gortexa-test-%d", time.Now().UnixNano())
			cfg.ConnConfig.RuntimeParams["application_name"] = name
			pool, err := pgxpool.NewWithConfig(ctx, cfg)
			if err != nil {
				t.Fatal("fixture pool unavailable")
			}
			defer pool.Close()
			var pid int32
			if err := pool.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
				t.Fatal("no fixture backend")
			}
			opts := pglock.Options{SessionAffinity: true, WorkTimeout: 5 * time.Second, CheckInterval: 100 * time.Millisecond}
			if mode == "unlock" {
				opts.CheckInterval = 4 * time.Second
			}
			group, err := pglock.NewSessionGroup(pool, opts)
			if err != nil {
				t.Fatal(err)
			}
			key := pglock.LockKey{Namespace: "loss", Name: mode}
			ran, err := group.TryRun(ctx, key, func(work context.Context) error {
				var killed bool
				err := control.QueryRow(ctx, "SELECT pg_terminate_backend(pid, 1000) FROM pg_stat_activity WHERE pid=$1 AND application_name=$2 AND datname=current_database() AND usename=current_user", pid, name).Scan(&killed)
				if err != nil || !killed {
					return errors.New("test backend not terminated")
				}
				if mode == "running" {
					<-work.Done()
					if !errors.Is(context.Cause(work), pglock.ErrLockLost) {
						return errors.New("no loss notification")
					}
				}
				return nil
			})
			if !ran || !errors.Is(err, pglock.ErrLockLost) {
				t.Fatal("loss not reported", err)
			}
			if pool.Stat().TotalConns() != 0 {
				t.Fatal("lost connection returned to pool")
			}
			if ran, err := group.TryRun(ctx, key, func(context.Context) error { return nil }); !ran || err != nil {
				t.Fatal("fresh lock unavailable", err)
			}
		})
	}
}

func TestSessionLockAcrossProcesses(t *testing.T) {
	pool := fixturePool(t, "POSTGRES_TEST_DSN")
	group, err := pglock.NewSessionGroup(pool, pglock.Options{SessionAffinity: true, WorkTimeout: 20 * time.Second, CheckInterval: time.Second})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	const flag = "GORTEXA_TEST_LOCK_CHILD"
	key := pglock.LockKey{Namespace: "integration", Name: os.Getenv(flag)}
	if key.Name != "" {
		ran, e := group.TryRun(ctx, key, func(context.Context) error { return errors.New("duplicate execution") })
		if ran || e != nil {
			t.Fatal("child obtained a busy lock or could not contact database")
		}
		return
	}
	key.Name = fmt.Sprintf("pid-%d", os.Getpid())
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ran, err := group.TryRun(ctx, key, func(work context.Context) error {
		child := exec.CommandContext(work, exe, "-test.run=^TestSessionLockAcrossProcesses$", "-test.count=1")
		child.Env = append(os.Environ(), flag+"="+key.Name)
		return child.Run()
	})
	if !ran || err != nil {
		t.Fatal("cross-process lock failed", err)
	}
}
