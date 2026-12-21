package kernel

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yshengliao/gortexa/auth"
	"github.com/yshengliao/gortexa/config"
	"github.com/yshengliao/gortexa/interceptor"
)

// Give the external consumer test a pre-bound ephemeral port without racing
// another process for the address between close and Run.
var ServeForTest = (*App).serve

func TestHTTPHandlerConflicts(t *testing.T) {
	h := http.NotFoundHandler()
	for _, opts := range [][]Option{
		{WithHTTPHandler(nil)}, {WithHTTPHandler(h), WithHTTPHandler(h)},
		{WithGateway(h), WithHTTPHandler(h)}, {WithHTTPHandler(h), WithMCPHandler(h)},
		{WithConfig(&config.Config{Server: config.ServerConfig{MaxHeaderBytes: -1}})},
	} {
		if _, err := New(append(opts, WithoutInterceptors())...); err == nil {
			t.Error("accepted conflicting or invalid options")
		}
	}
	app, err := New(WithHTTPHandler(h), WithoutInterceptors())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = app.Shutdown(context.Background()) }()
	for _, set := range []func(http.Handler){app.SetGateway, app.SetMCPHandler} {
		func() {
			defer func() {
				if recover() == nil {
					t.Error("late setter silently ignored")
				}
			}()
			set(h)
		}()
	}
}

func TestHTTPHandlerPreservesGovernedGRPC(t *testing.T) {
	set, err := interceptor.NewSet(interceptor.Config{
		Logger: quiet(), Verifier: auth.MustNewVerifier([]byte(strings.Repeat("x", 32)), "test"),
	})
	if err != nil {
		t.Fatal(err)
	}
	app, err := New(WithInterceptors(set), WithHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = app.Shutdown(context.Background()) }()
	r := httptest.NewRequest("POST", "/grpc.health.v1.Health/Check", nil)
	r.ProtoMajor = 2
	r.Header.Set("Content-Type", "application/grpc")
	w := httptest.NewRecorder()
	app.handler().ServeHTTP(w, r)
	if !strings.HasPrefix(w.Header().Get("Content-Type"), "application/grpc") {
		t.Fatalf("missing gRPC response: %v", w.Header())
	}
}

func TestExtraListenerConfig(t *testing.T) {
	lis, err := listenTCP(t.Context(), "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = lis.Close() }()
	h := http.NotFoundHandler()
	for _, bad := range []HTTPServerConfig{{ReadTimeout: -1}, {WriteTimeout: -1}, {IdleTimeout: -1}, {ReadHeaderTimeout: -1}, {MaxHeaderBytes: -1}} {
		if _, err := New(WithoutInterceptors(), WithExtraListenerConfig(lis, h, bad)); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
	if _, err := New(WithoutInterceptors(), WithExtraListenerConfig(lis, nil, HTTPServerConfig{})); err == nil {
		t.Error("nil handler")
	}
	cfg := HTTPServerConfig{ReadTimeout: time.Second, WriteTimeout: 2 * time.Second, IdleTimeout: 3 * time.Second, ReadHeaderTimeout: 4 * time.Second, MaxHeaderBytes: 8192}
	app, err := New(WithoutInterceptors(), WithExtraListenerConfig(lis, h, cfg), WithAdminListener("127.0.0.1:0"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = app.Shutdown(context.Background()) }()
	srv := app.extraSrvs[0].srv
	if srv.ReadTimeout != cfg.ReadTimeout || srv.WriteTimeout != cfg.WriteTimeout || srv.IdleTimeout != cfg.IdleTimeout || srv.ReadHeaderTimeout != cfg.ReadHeaderTimeout || srv.MaxHeaderBytes != cfg.MaxHeaderBytes {
		t.Fatal("extra listener budgets not applied")
	}
	admin := app.extraSrvs[1].srv
	if admin.ReadTimeout != adminReadWriteTimeout || admin.MaxHeaderBytes != 0 || app.httpSrv.MaxHeaderBytes != 0 {
		t.Fatal("budgets leaked across listeners")
	}
}
