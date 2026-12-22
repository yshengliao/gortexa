package pgtest_test

import (
	"testing"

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
