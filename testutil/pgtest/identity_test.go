package pgtest_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/yshengliao/gortexa/testutil/pgtest"
)

func TestFixtureTarget(t *testing.T) {
	for _, dsn := range []string{
		"postgres://fixture@192.0.2.1/test_3?sslmode=disable",
		"postgres://fixture@localhost/test_3?sslmode=disable",
		"postgres://fixture@127.0.0.1/other_test_3?sslmode=disable",
		"postgres://other@127.0.0.1/test_3?sslmode=disable",
	} {
		cfg, err := pgxpool.ParseConfig(dsn)
		if err != nil {
			t.Fatal(err)
		}
		if pgtest.Guard(cfg, "test_[0-9]+", "fixture", 18) == nil {
			t.Fatal("unexpected host, role or database accepted")
		}
	}
}

func TestClusterConfiguration(t *testing.T) {
	good := pgtest.Target{Database: "test.1", User: "fixture", Major: 18, Port: 6432, SystemID: "123"}
	parse := func() *pgxpool.Config {
		cfg, err := pgxpool.ParseConfig("postgres://fixture@127.0.0.1:6432/test.1?sslmode=disable")
		if err != nil {
			t.Fatal(err)
		}
		return cfg
	}
	for _, modify := range []func(*pgtest.Target){
		func(t *pgtest.Target) { t.Port = 0 },
		func(t *pgtest.Target) { t.Port = 5432 },
		func(t *pgtest.Target) { t.Database = "test.*" },
		func(t *pgtest.Target) { t.User = "other" },
		func(t *pgtest.Target) { t.Major = 0 },
		func(t *pgtest.Target) { t.SystemID = "" },
		func(t *pgtest.Target) { t.SystemID = "0" },
		func(t *pgtest.Target) { t.SystemID = "not-an-id" },
	} {
		bad := good
		modify(&bad)
		cfg := parse()
		if pgtest.GuardCluster(cfg, bad) == nil || cfg.BeforeConnect != nil || cfg.AfterConnect != nil {
			t.Fatal("invalid target installed")
		}
	}
	early := parse()
	early.ConnConfig.AfterConnect = func(context.Context, *pgconn.PgConn) error { return nil }
	if pgtest.GuardCluster(early, good) == nil {
		t.Fatal("accepted setup preceding the guard")
	}
	cfg := parse()
	cfg.BeforeConnect = func(ctx context.Context, c *pgx.ConnConfig) error { c.Port++; return nil }
	if err := pgtest.GuardCluster(cfg, good); err != nil {
		t.Fatal(err)
	}
	if err := cfg.BeforeConnect(t.Context(), cfg.ConnConfig.Copy()); err == nil {
		t.Fatal("port changed by before hook")
	}
}

func TestGuardRequiresCompletePatternAndName(t *testing.T) {
	for _, tc := range []struct {
		pattern, db string
		accept      bool
	}{
		{"test_one)|(test_two", "test_one", false},
		{"test_one|test_two", "test_one", true},
		{"test_one|test_two", "test_two", true},
		{"test_one|test_two", "test_one_more", false},
		{"test_one|test_two", "other_test_two", false},
		{"test|test_one", "test_one", true},
		{"test.*|", "test_one", false},
	} {
		cfg, err := pgxpool.ParseConfig("postgres://fixture@127.0.0.1/" + tc.db + "?sslmode=disable")
		if err != nil {
			t.Fatal(err)
		}
		err = pgtest.Guard(cfg, tc.pattern, "fixture", 18)
		if (err == nil) != tc.accept {
			t.Errorf("pattern %q db %q accepted=%v", tc.pattern, tc.db, err == nil)
		}
		if err != nil && (cfg.BeforeConnect != nil || cfg.AfterConnect != nil) {
			t.Fatal("guard modified callbacks on error")
		}
	}
}
