package storage_test

import (
	"context"
	stderrors "errors"
	"net"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"

	apperr "github.com/yshengliao/gortexa/apperr"
	"github.com/yshengliao/gortexa/config"
	"github.com/yshengliao/gortexa/storage"
)

// fakeTracer is a non-DBTracer pgx.QueryTracer used to exercise the plain
// tracer-wiring branch of BuildPoolConfig.
type fakeTracer struct{}

func (fakeTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return ctx
}
func (fakeTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func TestBuildPoolConfigTracerWiring(t *testing.T) {
	cfg := config.DBConfig{DSN: config.Secret("postgres://u:p@db.example.com:5432/app")}

	cases := []struct {
		name   string
		tracer pgx.QueryTracer
		check  func(t *testing.T, got pgx.QueryTracer)
	}{
		{
			name:   "nil tracer leaves conn tracer unset",
			tracer: nil,
			check: func(t *testing.T, got pgx.QueryTracer) {
				if got != nil {
					t.Errorf("tracer = %v, want nil", got)
				}
			},
		},
		{
			name:   "plain QueryTracer wired as-is",
			tracer: fakeTracer{},
			check: func(t *testing.T, got pgx.QueryTracer) {
				if _, ok := got.(fakeTracer); !ok {
					t.Errorf("tracer = %T, want fakeTracer", got)
				}
			},
		},
		{
			name:   "DBTracer specialized with server address",
			tracer: storage.NewDBTracer(nil),
			check: func(t *testing.T, got pgx.QueryTracer) {
				if _, ok := got.(*storage.DBTracer); !ok {
					t.Errorf("tracer = %T, want *storage.DBTracer", got)
				}
			},
		},
		{
			// A typed-nil *DBTracer used to be wired into pgx as a non-nil
			// interface (pgx only nil-checks the interface), so the first query
			// dereferenced it and panicked; the pool was unusable from then on.
			name:   "typed-nil DBTracer is dropped, not wired",
			tracer: (*storage.DBTracer)(nil),
			check: func(t *testing.T, got pgx.QueryTracer) {
				if got != nil {
					t.Errorf("tracer = %T (typed nil), want nil interface", got)
				}
			},
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			pc, err := storage.BuildPoolConfig(cfg, c.tracer)
			if err != nil {
				t.Fatal(err)
			}
			c.check(t, pc.ConnConfig.Tracer)
		})
	}
}

func TestBuildPoolConfigDefaultMaxConns(t *testing.T) {
	cfg := config.DBConfig{DSN: config.Secret("postgres://u:p@localhost:5432/db")} // MaxConns unset
	pc, err := storage.BuildPoolConfig(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	if pc.MaxConns <= 0 {
		t.Errorf("default MaxConns = %d, want pgxpool default > 0", pc.MaxConns)
	}
}

func TestBuildPoolConfigBadDSNCategory(t *testing.T) {
	_, err := storage.BuildPoolConfig(config.DBConfig{DSN: config.Secret("::not a dsn::")}, nil)
	var e *apperr.Error
	if !stderrors.As(err, &e) || e.Category != apperr.CatInternal {
		t.Fatalf("err = %v, want *errors.Error with CatInternal (operator misconfiguration)", err)
	}
}

func TestDBTracerRecordsServerAddress(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))

	cfg := config.DBConfig{DSN: config.Secret("postgres://u:p@db.example.com:5432/app")}
	pc, err := storage.BuildPoolConfig(cfg, storage.NewDBTracer(tp))
	if err != nil {
		t.Fatal(err)
	}
	tr := pc.ConnConfig.Tracer
	ctx := tr.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
	tr.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{})

	spans := sr.Ended()
	if len(spans) != 1 {
		t.Fatalf("spans = %d, want 1", len(spans))
	}
	var addr string
	for _, a := range spans[0].Attributes() {
		if a.Key == "server.address" {
			addr = a.Value.AsString()
		}
	}
	if addr != "db.example.com" {
		t.Errorf("server.address = %q, want %q", addr, "db.example.com")
	}
}

func TestDBTracerQueryEndBranches(t *testing.T) {
	t.Run("error recorded on span", func(t *testing.T) {
		sr := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
		tr := storage.NewDBTracer(tp)

		ctx := tr.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
		tr.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{Err: stderrors.New("boom")})

		spans := sr.Ended()
		if len(spans) != 1 {
			t.Fatalf("spans = %d, want 1", len(spans))
		}
		if spans[0].Status().Code.String() != "Error" {
			t.Errorf("status = %v, want Error", spans[0].Status().Code)
		}
		if len(spans[0].Events()) != 0 || spans[0].Status().Description != "database query failed" {
			t.Error("driver error exported to telemetry")
		}
		for _, attr := range spans[0].Attributes() {
			if attr.Key == "db.statement" {
				t.Fatal("SQL recorded without explicit opt-in")
			}
		}
	})

	t.Run("no span in ctx is a no-op", func(t *testing.T) {
		sr := tracetest.NewSpanRecorder()
		tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
		tr := storage.NewDBTracer(tp)

		// Must not panic and must not end any span.
		tr.TraceQueryEnd(context.Background(), nil, pgx.TraceQueryEndData{})
		if n := len(sr.Ended()); n != 0 {
			t.Errorf("spans = %d, want 0", n)
		}
	})
}

func TestDBTracerNilReceiverWithServerAddress(t *testing.T) {
	var tr *storage.DBTracer
	if got := tr.WithServerAddress("db.example.com"); got != nil {
		t.Errorf("nil receiver WithServerAddress = %v, want nil", got)
	}
}

// spanAttr returns the string value of key on s, or "" when absent.
func spanAttr(s sdktrace.ReadOnlySpan, key string) string {
	for _, a := range s.Attributes() {
		if string(a.Key) == key {
			return a.Value.AsString()
		}
	}
	return ""
}

// TestDBTracerWithServerAddressReturnsCopy pins the documented non-mutation
// guarantee: WithServerAddress specializes a copy while the receiver stays
// address-free, so one tracer can back several pools (read vs write) without
// cross-contamination.
func TestDBTracerWithServerAddressReturnsCopy(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	orig := storage.NewDBTracer(tp)

	spec := orig.WithServerAddress("db.example.com")
	if spec == orig {
		t.Fatal("WithServerAddress returned the receiver, want a distinct copy")
	}

	ctx := orig.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
	orig.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{})
	ctx = spec.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
	spec.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{})

	spans := sr.Ended()
	if len(spans) != 2 {
		t.Fatalf("spans = %d, want 2", len(spans))
	}
	if addr := spanAttr(spans[0], "server.address"); addr != "" {
		t.Errorf("original tracer emitted server.address = %q, want unset (receiver was mutated)", addr)
	}
	if addr := spanAttr(spans[1], "server.address"); addr != "db.example.com" {
		t.Errorf("specialized tracer server.address = %q, want db.example.com", addr)
	}
}

// TestDBTracerSpanAttributes covers the remaining span metadata: db.system on
// query start and the command tag recorded at query end.
func TestDBTracerSpanAttributes(t *testing.T) {
	sr := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(sr))
	tr := storage.NewDBTracer(tp)

	ctx := tr.TraceQueryStart(context.Background(), nil, pgx.TraceQueryStartData{SQL: "SELECT 1"})
	tr.TraceQueryEnd(ctx, nil, pgx.TraceQueryEndData{CommandTag: pgconn.NewCommandTag("SELECT 1")})

	spans := sr.Ended()
	if len(spans) != 1 {
		t.Fatalf("spans = %d, want 1", len(spans))
	}
	if got := spanAttr(spans[0], "db.system"); got != "postgresql" {
		t.Errorf("db.system = %q, want postgresql", got)
	}
	if got := spanAttr(spans[0], "db.command_tag"); got != "SELECT 1" {
		t.Errorf("db.command_tag = %q, want SELECT 1", got)
	}
}

func TestNewPool(t *testing.T) {
	t.Run("unreachable server fails with unavailable", func(t *testing.T) {
		lis, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		addr := lis.Addr().String()
		_ = lis.Close() // nothing listens here any more
		cfg := config.DBConfig{DSN: config.Secret("postgres://u:p@" + addr + "/db?connect_timeout=5"), MaxConns: 2}
		pool, err := storage.NewPool(context.Background(), cfg, storage.NewDBTracer(nil))
		var e *apperr.Error
		if pool != nil || !stderrors.As(err, &e) || e.Category != apperr.CatUnavailable {
			t.Fatalf("pool = %v, err = %v, want nil pool and CatUnavailable", pool, err)
		}
	})

	t.Run("invalid dsn propagates internal", func(t *testing.T) {
		_, err := storage.NewPool(context.Background(), config.DBConfig{DSN: config.Secret("::not a dsn::")}, nil)
		var e *apperr.Error
		if !stderrors.As(err, &e) || e.Category != apperr.CatInternal {
			t.Fatalf("err = %v, want *errors.Error with CatInternal", err)
		}
	})
}
