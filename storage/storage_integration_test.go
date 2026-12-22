//go:build integration

package storage_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	apperr "github.com/yshengliao/gortexa/apperr"
	"github.com/yshengliao/gortexa/config"
	"github.com/yshengliao/gortexa/internal/storage/db"
	"github.com/yshengliao/gortexa/storage"
)

// TestPgBouncerPoolCRUD proves the pool's PgBouncer-safety claim against a
// real PgBouncer in transaction-pooling mode (deploy/docker-compose.yaml):
// QueryExecModeExec with disabled statement/description caches must survive
// pooled-transaction connection switching — exactly where server-side named
// prepared statements break. It also applies db/migrations/0001_init.sql to a
// real PostgreSQL, catching migration/sqlc schema drift.
//
// Set PGBOUNCER_DSN to force the test (a connection failure then fails rather
// than skips). Only a refused connection to the default local broker skips.
func TestPgBouncerPoolCRUD(t *testing.T) {
	dsn := os.Getenv("PGBOUNCER_DSN")
	forced := dsn != ""
	if dsn == "" {
		dsn = "postgres://postgres@127.0.0.1:6432/gortexa?sslmode=disable"
	}

	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()

	pool, err := storage.NewPool(ctx, config.DBConfig{DSN: config.Secret(dsn), MaxConns: 4}, nil)
	if err != nil {
		if !forced && errors.Is(err, syscall.ECONNREFUSED) {
			t.Skip("local PgBouncer is offline (start it with: docker compose -f deploy/docker-compose.yaml up -d postgres pgbouncer)")
		}
		// Both the DSN and the wrapped driver error can contain credentials.
		_, body := apperr.ToHTTP(err)
		t.Fatalf("PgBouncer pool setup failed (%s). Check the DSN and broker configuration.", body.Code)
	}
	t.Cleanup(pool.Close)

	// Apply the real migration to a clean slate: schema drift between
	// db/migrations and the sqlc-generated queries fails here.
	migration, err := os.ReadFile(filepath.Join("..", "db", "migrations", "0001_init.sql"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, "DROP TABLE IF EXISTS resources CASCADE"); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(migration)); err != nil {
		t.Fatalf("apply migration: %v", err)
	}

	q := db.New(pool)

	// Loop enough times to cycle through the pool and PgBouncer's
	// transaction-mode connection multiplexing.
	for i := range 25 {
		id := fmt.Sprintf("it-%02d", i)
		created, err := q.CreateResource(ctx, db.CreateResourceParams{ID: id, Name: "n" + id, Owner: "it", Status: "STATUS_ACTIVE"})
		if err != nil {
			t.Fatalf("create %s: %v", id, err)
		}
		got, err := q.GetResource(ctx, created.ID)
		if err != nil || got.Name != "n"+id {
			t.Fatalf("get %s: %+v, %v", id, got, err)
		}
	}

	listed, err := q.ListResources(ctx, db.ListResourcesParams{Owner: "it", PageLimit: 100})
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(listed) != 25 {
		t.Fatalf("list returned %d rows, want 25", len(listed))
	}
	page2, err := q.ListResources(ctx, db.ListResourcesParams{Owner: "it", PageToken: "it-09", PageLimit: 5})
	if err != nil || len(page2) != 5 || page2[0].ID != "it-10" {
		t.Fatalf("list after cursor it-09: %+v, %v; want 5 rows starting at it-10", page2, err)
	}

	upd, err := q.UpdateResource(ctx, db.UpdateResourceParams{ID: "it-00", Name: pgtype.Text{String: "renamed", Valid: true}})
	if err != nil || upd.Name != "renamed" || upd.Owner != "it" || upd.Status != "STATUS_ACTIVE" {
		t.Fatalf("partial update must keep omitted owner/status: %+v, %v", upd, err)
	}
	if err := q.DeleteResource(ctx, "it-01"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if _, err := q.GetResource(ctx, "it-01"); err == nil {
		t.Fatal("get after delete should fail")
	}
}
