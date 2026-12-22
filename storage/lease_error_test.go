package storage

import (
	"context"
	"errors"
	"io"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc/codes"

	"github.com/yshengliao/gortexa/apperr"
)

type failedClaim struct {
	pgx.Tx
	err error
}

func (f failedClaim) Scan(...any) error { return f.err }
func (f failedClaim) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, f.err
}

func TestLeaseDatabaseErrors(t *testing.T) {
	for _, code := range []string{"08006", "57P01", "40001", "40P01", "23505"} {
		cause := &pgconn.PgError{Code: code, Message: "private detail"}
		f := failedClaim{err: cause}
		_, readErr := readLease(f)
		writeErr := new(LeaseStore).Finalize(t.Context(), f, Lease{}, "done")
		for _, err := range []error{readErr, writeErr} {
			got, ok := errors.AsType[*pgconn.PgError](err)
			if !ok || got != cause {
				t.Fatal("driver cause lost", code)
			}
			st, body := apperr.ToHTTP(err)
			if code == "23505" {
				if st != 500 || apperr.ToMCP(err).IsRetryable {
					t.Fatal("permanent failure", body)
				}
				continue
			}
			if st != 503 || !apperr.ToMCP(err).IsRetryable || body.Message != "unavailable" || apperr.ToGRPCStatus(err).Code() != codes.Unavailable {
				t.Fatal(code, st, body)
			}
		}
	}
	_, err := readLease(failedClaim{err: io.ErrUnexpectedEOF})
	if st, _ := apperr.ToHTTP(err); st != 503 || !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatal("lost connection not preserved")
	}
	for _, cause := range []error{apperr.New(apperr.CatInternal, "synthetic"), pgx.ErrNoRows, context.Canceled, context.DeadlineExceeded} {
		_, err := readLease(failedClaim{err: cause})
		if !errors.Is(err, cause) {
			t.Fatal("cause lost")
		}
		want, _ := apperr.ToHTTP(cause)
		if st, _ := apperr.ToHTTP(err); st != want {
			t.Fatal("category lost", st)
		}
	}
}

func TestRetryTxBeginFailure(t *testing.T) {
	cfg, err := pgxpool.ParseConfig("postgres://postgres@127.0.0.1/gortexa?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	cause := &pgconn.PgError{Code: "08006", Message: "private detail"}
	cfg.BeforeConnect = func(context.Context, *pgx.ConnConfig) error { return cause }
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	err = RetryTx(t.Context(), pool, func(pgx.Tx) error { t.Fatal("callback ran after failed BEGIN"); return nil })
	if st, body := apperr.ToHTTP(err); st != 503 || body.Message != "unavailable" || !errors.Is(err, cause) {
		t.Fatal(st, body)
	}
}
