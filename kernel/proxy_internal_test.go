package kernel

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/yshengliao/gortexa/apperr"
	"github.com/yshengliao/gortexa/auth"
	"github.com/yshengliao/gortexa/config"
	resourcev1 "github.com/yshengliao/gortexa/gen/resource/v1"
	"github.com/yshengliao/gortexa/httpcompat"
	"github.com/yshengliao/gortexa/interceptor"
	"github.com/yshengliao/gortexa/internal/logic"
	"github.com/yshengliao/gortexa/mcp"
	"github.com/yshengliao/gortexa/observability"
)

// With one token per client, the first call reaches auth and the second hits
// the same limiter even when it crosses the bufconn boundary.
func TestProxyBucketsAcrossTransports(t *testing.T) {
	cfg := &config.Config{Server: config.ServerConfig{
		TrustedProxies:  []string{"127.0.0.1/32"},
		ShutdownTimeout: 2 * time.Second,
	}}
	set, err := interceptor.NewSet(interceptor.Config{
		Logger:    quiet(),
		Verifier:  auth.MustNewVerifier([]byte(strings.Repeat("x", 32)), "test"),
		RateLimit: interceptor.RateLimitConfig{RPS: 0.001, Burst: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	app, err := New(WithConfig(cfg), WithLogger(quiet()), WithInterceptors(set), WithStatsHandler(observability.ServerStatsHandler()))
	if err != nil {
		t.Fatal(err)
	}
	resourcev1.RegisterResourceServiceServer(app.GRPCServer(), logic.NewResourceService())
	loop, err := app.Loopback()
	if err != nil {
		t.Fatal(err)
	}
	gw := httpcompat.NewServeMux(apperr.Default)
	if err := resourcev1.RegisterResourceServiceHandler(t.Context(), gw, loop); err != nil {
		t.Fatal(err)
	}
	app.SetGateway(httpcompat.MaxBodyBytes(gw))
	svcs, err := mcp.ServiceDescriptors("resource.v1.ResourceService")
	if err != nil {
		t.Fatal(err)
	}
	bridge, err := mcp.NewBridge(loop, svcs, apperr.Default)
	if err != nil {
		t.Fatal(err)
	}
	app.SetMCPHandler(bridge.Handler())

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	done := make(chan error, 1)
	go func() { done <- app.serve(ctx, ln) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	}()
	addr := ln.Addr().String()
	conn, err := grpc.NewClient("passthrough:///"+addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	native := func(ip string, want codes.Code) {
		t.Helper()
		outgoing := metadata.AppendToOutgoingContext(ctx, "x-forwarded-for", "198.51.100.88, "+ip, interceptor.PeerIPMetaKey, "192.0.2.77")
		_, err := resourcev1.NewResourceServiceClient(conn).GetResource(outgoing, &resourcev1.GetResourceRequest{Id: "abc"})
		if status.Code(err) != want {
			t.Fatalf("gRPC %s: %v, want %v", ip, err, want)
		}
	}
	call := func(method, path, ip, body string, want int) string {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, "http://"+addr+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Forwarded-For", ip)
		req.Header.Set("Grpc-Metadata-X-Gortexa-Peer-Ip", "192.0.2.66")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		data, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != want {
			t.Fatalf("%s: %d %s %v", path, resp.StatusCode, data, err)
		}
		return string(data)
	}
	native("192.0.2.1", codes.Unauthenticated)
	call("GET", "/v1/resources/abc", "192.0.2.1", "", 429)
	call("GET", "/v1/resources/abc", "192.0.2.2", "", 401)
	native("192.0.2.2", codes.ResourceExhausted)
	const payload = `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_resource","arguments":{"id":"abc"}}}`
	if got := call("POST", "/mcp", "192.0.2.3", payload, 200); !strings.Contains(got, "unauthenticated") {
		t.Fatal(got)
	}
	native("192.0.2.3", codes.ResourceExhausted)
}
