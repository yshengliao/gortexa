package kernel_test

import (
	"context"
	"crypto/subtle"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/yshengliao/gortexa/config"
	"github.com/yshengliao/gortexa/httpmw"
	"github.com/yshengliao/gortexa/kernel"
)

// Exercise a plain HTTP consumer over real TCP without external services.
// Keep this in the default suite so both normal and integration CI run it.
func TestPureHTTPConsumer(t *testing.T) {
	cfg, err := config.BuildForExternalAuth(config.WithEnviron(func() []string {
		return []string{"GORTEXA_SERVER__MAX_HEADER_BYTES=8192", "GORTEXA_SERVER__TRUSTED_PROXIES=127.0.0.1/32"}
	}))
	if err != nil {
		t.Fatal(err)
	}
	allow, err := httpmw.AllowCIDRs(httpmw.CIDRConfig{
		Allowed: []string{"192.0.2.0/24"}, TrustedProxies: cfg.Server.TrustedProxies,
	})
	if err != nil {
		t.Fatal(err)
	}
	const token = "Bearer consumer-test"
	api := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte(token)) != 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	})
	var lc net.ListenConfig
	lc.SetMultipathTCP(false)
	ln, err := lc.Listen(t.Context(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	log := quietLogger()
	observed := httpmw.RequestID(httpmw.Tracing(httpmw.AccessLog(log)(httpmw.Recover(log)(allow(api)))))
	app, err := kernel.New(kernel.WithConfig(cfg), kernel.WithLogger(log),
		kernel.WithoutInterceptors(), kernel.WithHTTPHandler(observed),
		kernel.WithHTTPWrap(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Wrapped", "yes")
				next.ServeHTTP(w, r)
			})
		}), kernel.WithAdminListener("127.0.0.1:0"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	done := make(chan error, 1)
	go func() { done <- kernel.ServeForTest(app, ctx, ln) }()
	defer func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Error(err)
			}
		case <-time.After(5 * time.Second):
			t.Error("shutdown timed out")
		}
	}()
	for _, h2 := range []bool{false, true} {
		proto := new(http.Protocols)
		proto.SetHTTP1(!h2)
		proto.SetUnencryptedHTTP2(h2)
		client := &http.Client{Transport: &http.Transport{Protocols: proto}, Timeout: 3 * time.Second}
		defer client.CloseIdleConnections()
		check := func(path, xff, auth string, want int) {
			t.Helper()
			req, err := http.NewRequestWithContext(ctx, "GET", "http://"+ln.Addr().String()+path, nil)
			if err != nil {
				t.Fatal(err)
			}
			if strings.HasPrefix(path, "/grpc.") {
				req.Method = "POST"
				req.Header.Set("Content-Type", "application/grpc")
			}
			if xff != "" {
				req.Header.Set("X-Forwarded-For", xff)
			}
			req.Header.Set("Authorization", auth)
			resp, err := client.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _, _ = io.Copy(io.Discard, resp.Body); _ = resp.Body.Close() }()
			if (resp.ProtoMajor == 2) != h2 || resp.StatusCode != want || resp.Header.Get("X-Wrapped") != "yes" || resp.Header.Get("X-Request-ID") == "" {
				t.Errorf("%s h2=%v: got %s %d, want %d via wrapper", path, h2, resp.Proto, resp.StatusCode, want)
			}
		}
		for _, path := range []string{"/", "/healthz", "/readyz", "/mcp", "/grpc.health.v1.Health/Check"} {
			check(path, "192.0.2.8", "", 401)
			check(path, "192.0.2.8", token, 204)
		}
		check("/", "", token, 403)
		check("/", "192.0.2.8, 198.51.100.1", token, 403)
		req, err := http.NewRequestWithContext(ctx, "GET", "http://"+ln.Addr().String()+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("X-Large", strings.Repeat("x", 32768))
		resp, err := client.Do(req)
		if err != nil {
			// HTTP/2 clients may reject the request locally after SETTINGS.
			if !h2 || !strings.Contains(err.Error(), "header list") {
				t.Fatal(err)
			}
		} else {
			_ = resp.Body.Close()
			if resp.StatusCode != http.StatusRequestHeaderFieldsTooLarge {
				t.Errorf("oversized header: %s", resp.Status)
			}
		}
	}
	admin := app.AdminAddr()
	if admin == nil {
		t.Fatal("missing admin listener")
	}
	for path, want := range map[string]int{"/healthz": 200, "/readyz": 200, "/mcp": 404, "/": 404} {
		if got := getStatus(t, "http://"+admin.String()+path); got != want {
			t.Errorf("admin %s: got %d want %d", path, got, want)
		}
	}
}
