package main

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/yshengliao/gortexa/auth"
	"github.com/yshengliao/gortexa/config"
	resourcev1 "github.com/yshengliao/gortexa/gen/resource/v1"
	"github.com/yshengliao/gortexa/interceptor"
	"github.com/yshengliao/gortexa/internal/logic"
	"github.com/yshengliao/gortexa/mcp"
	"github.com/yshengliao/gortexa/testutil"
)

// TestAuthSkip pins the auth-exemption surface: health is always exempt,
// reflection only under the flag, and nothing else — a widened prefix (e.g.
// "/grpc.") would silently disable auth for every gRPC-namespaced service.
func TestAuthSkip(t *testing.T) {
	cases := []struct {
		name       string
		reflection bool
		method     string
		want       bool
	}{
		{"health exempt without reflection", false, "/grpc.health.v1.Health/Check", true},
		{"health exempt with reflection", true, "/grpc.health.v1.Health/Check", true},
		{"reflection blocked when disabled", false, "/grpc.reflection.v1.ServerReflection/ServerReflectionInfo", false},
		{"reflection exempt when enabled", true, "/grpc.reflection.v1.ServerReflection/ServerReflectionInfo", true},
		{"v1alpha reflection exempt when enabled", true, "/grpc.reflection.v1alpha.ServerReflection/ServerReflectionInfo", true},
		{"prefix cannot leak past the dot", true, "/grpc.reflectionx.Evil/Method", false},
		{"health prefix cannot leak past the dot", true, "/grpc.healthx.Evil/Method", false},
		{"health-like package stays authenticated", true, "/grpc.healthx.v1.Health/Check", false},
		{"user health service stays authenticated", true, "/app.health.v1.Health/Check", false},
		{"health service-name prefix stays authenticated", true, "/grpc.health.v1.HealthAdmin/Reset", false},
		{"reflection service-name prefix stays authenticated", true, "/grpc.reflection.v1.ServerReflectionAdmin/Reset", false},
		{"empty method stays authenticated", true, "", false},
		{"domain services stay authenticated", true, "/resource.v1.ResourceService/ListResources", false},
		{"user service in grpc.health package stays authenticated", true, "/grpc.health.v1.RecordService/CreateRecord", false},
		{"user service in grpc.reflection package stays authenticated", true, "/grpc.reflection.v1.RecordService/DeleteRecord", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := authSkip(tc.reflection)(tc.method); got != tc.want {
				t.Errorf("authSkip(%v)(%q) = %v, want %v", tc.reflection, tc.method, got, tc.want)
			}
		})
	}
}

// TestLoadSheddingConfig_ReflectionExemptWhenAuthExempt reproduces R2-H1-1:
// run() wires AuthSkip to exempt "/grpc.reflection." only when reflection is
// enabled, and loadSheddingConfig must exempt the exact same surface from the
// inflight budget — otherwise an unauthenticated client can open idle
// ServerReflectionInfo streams (auth-exempt, but never released because a
// stream holds its slot for its whole lifetime) until MaxInflight is pinned
// and every other tenant's RPCs are shed with ResourceExhausted.
func TestLoadSheddingConfig_ReflectionExemptWhenAuthExempt(t *testing.T) {
	const maxInflight = 4

	lsCfg := loadSheddingConfig(config.ServerConfig{
		Reflection:   true,
		LoadShedding: config.LoadSheddingConfig{MaxInflight: maxInflight},
	})

	// started fires once per idle reflection stream, only after that stream
	// has actually been admitted past the load-shedding interceptor — so the
	// test can wait for all maxInflight slots to be consumed deterministically
	// instead of racing the async stream handshake.
	started := make(chan struct{}, maxInflight)

	// reflectionDesc registers a fake ServerReflectionInfo stream whose
	// handler blocks until canceled — an idle caller that opens the stream
	// and never writes to it, exactly like the attacker in the claim.
	reflectionDesc := grpc.ServiceDesc{
		ServiceName: "grpc.reflection.v1.ServerReflection",
		HandlerType: (*any)(nil),
		Streams: []grpc.StreamDesc{
			{
				StreamName:    "ServerReflectionInfo",
				ServerStreams: true,
				ClientStreams: true,
				Handler: func(_ any, stream grpc.ServerStream) error {
					started <- struct{}{}
					<-stream.Context().Done()
					return stream.Context().Err()
				},
			},
		},
		Metadata: "grpc/reflection/v1/reflection.proto",
	}

	set, err := interceptor.NewSet(interceptor.Config{
		Verifier:     auth.MustNewVerifier(testutil.DefaultSecret, "gortexa"),
		AuthSkip:     authSkip(true),
		LoadShedding: lsCfg,
	})
	if err != nil {
		t.Fatalf("build interceptor set: %v", err)
	}

	conn := testutil.NewTestServer(t, func(s *grpc.Server) {
		resourcev1.RegisterResourceServiceServer(s, logic.NewResourceService())
		s.RegisterService(&reflectionDesc, nil)
	}, testutil.WithInterceptorSet(set))

	// Open maxInflight idle, unauthenticated ServerReflectionInfo streams and
	// wait until each has actually been admitted past load shedding.
	var cancels []context.CancelFunc
	t.Cleanup(func() {
		for _, cancel := range cancels {
			cancel()
		}
	})
	for i := 0; i < maxInflight; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		cancels = append(cancels, cancel)
		if _, err := conn.NewStream(ctx, &grpc.StreamDesc{
			StreamName:    "ServerReflectionInfo",
			ServerStreams: true,
			ClientStreams: true,
		}, "/grpc.reflection.v1.ServerReflection/ServerReflectionInfo"); err != nil {
			t.Fatalf("open idle reflection stream %d: %v", i, err)
		}
	}
	for i := 0; i < maxInflight; i++ {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatalf("reflection stream %d never reached its handler (never admitted)", i)
		}
	}

	// A legitimate authenticated tenant call must not be shed by the idle,
	// auth-exempt reflection streams above.
	v := auth.MustNewVerifier(testutil.DefaultSecret, "gortexa")
	tok, err := v.Sign("tester", nil, time.Hour)
	if err != nil {
		t.Fatalf("sign token: %v", err)
	}
	actx := metadata.NewOutgoingContext(context.Background(), metadata.Pairs("authorization", "Bearer "+tok))

	client := resourcev1.NewResourceServiceClient(conn)
	_, err = client.GetResource(actx, &resourcev1.GetResourceRequest{Id: "does-not-exist"})
	if status.Code(err) == codes.ResourceExhausted {
		t.Fatalf("authenticated GetResource was load-shed by idle, auth-exempt reflection streams: %v "+
			"(reflection is exempt from auth but not from the inflight budget)", err)
	}
	if status.Code(err) != codes.NotFound {
		t.Fatalf("authenticated GetResource = %v, want NotFound (not ResourceExhausted)", err)
	}
}

// TestNewVerifierPicksScheme pins the auth wiring: jwks_url selects the
// key-set verifier (which cannot sign), otherwise the HS256 secret is used.
func TestNewVerifierPicksScheme(t *testing.T) {
	ctx := context.Background()
	hs, err := newVerifier(ctx, config.AuthConfig{JWTSecret: "0123456789abcdef0123456789abcdef", Issuer: "gortexa"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hs.Sign("u", nil, time.Hour); err != nil {
		t.Fatalf("HS256 verifier should sign: %v", err)
	}
	if _, err := newVerifier(ctx, config.AuthConfig{JWKSURL: "http://issuer.example/jwks", Issuer: "gortexa"}); err == nil {
		t.Fatal("jwks_url over plain http to a remote host should fail startup")
	}
}

// TestLoadSheddingSkipMatchesAuthSkip pins that the inflight-budget exemption
// is exactly the auth exemption for both reflection settings: a method exempt
// from auth but counted against the budget lets an unauthenticated client pin
// it, and one exempt from the budget but not from auth widens nothing useful.
func TestLoadSheddingSkipMatchesAuthSkip(t *testing.T) {
	methods := []string{
		"/grpc.health.v1.Health/Check",
		"/grpc.health.v1.Health/Watch",
		"/grpc.reflection.v1.ServerReflection/ServerReflectionInfo",
		"/grpc.reflection.v1alpha.ServerReflection/ServerReflectionInfo",
		"/grpc.healthx.v1.Health/Check",
		"/app.health.v1.Health/Check",
		"/resource.v1.ResourceService/ListResources",
	}
	for _, reflection := range []bool{false, true} {
		cfg := config.MustBuild(config.WithEnviron(func() []string {
			return []string{"GORTEXA_AUTH__JWT_SECRET=0123456789abcdef0123456789abcdef"}
		}))
		cfg.Server.Reflection = reflection
		ls := loadSheddingConfig(cfg.Server)
		if ls.MaxInflight != 1024 {
			t.Fatalf("default MaxInflight = %d, want 1024", ls.MaxInflight)
		}
		skip := authSkip(reflection)
		for _, m := range methods {
			if got, want := ls.Skip(m), skip(m); got != want {
				t.Errorf("reflection=%v: loadshed skip(%q) = %v, auth skip = %v", reflection, m, got, want)
			}
		}
	}
}

// TestMCPServicesMatchRegisteredServices pins that every gRPC service run()
// registers is also exposed over MCP (and vice versa), and that every listed
// name resolves in the compiled-in registry — run() fails startup otherwise.
// It reads the registrations from main.go so a `gortexa gen` insertion that
// misses one of its three markers fails here, not in production.
func TestMCPServicesMatchRegisteredServices(t *testing.T) {
	names := mcpServices()
	if _, err := mcp.ServiceDescriptors(names...); err != nil {
		t.Fatalf("mcpServices() does not resolve: %v", err)
	}
	listed := map[string]bool{}
	for _, n := range names {
		if listed[string(n.Name())] {
			t.Fatalf("service %q listed twice", n)
		}
		listed[string(n.Name())] = true
	}

	f, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	servers := map[string]bool{}
	handlers := map[string]bool{}
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || !strings.HasPrefix(sel.Sel.Name, "Register") {
			return true
		}
		name := strings.TrimPrefix(sel.Sel.Name, "Register")
		if svc, ok := strings.CutSuffix(name, "Server"); ok {
			servers[svc] = true
		} else if svc, ok := strings.CutSuffix(name, "Handler"); ok {
			handlers[svc] = true
		}
		return true
	})
	if len(servers) == 0 {
		t.Fatal("found no Register*Server calls in main.go")
	}
	for svc := range servers {
		if !listed[svc] {
			t.Errorf("%s is registered on gRPC but missing from mcpServices()", svc)
		}
		if !handlers[svc] {
			t.Errorf("%s is registered on gRPC but has no gateway handler", svc)
		}
	}
	for svc := range listed {
		if !servers[svc] {
			t.Errorf("%s is listed in mcpServices() but never registered on gRPC", svc)
		}
	}
}

// TestExportSchemas pins the -export-ai-schemas path: every supported format
// renders valid JSON naming the sample service's tools without any config or
// listener, and an unknown format fails instead of printing nothing.
func TestExportSchemas(t *testing.T) {
	for _, format := range []string{"mcp", "openai", "gemini"} {
		t.Run(format, func(t *testing.T) {
			out := captureStdout(t, func() error { return exportSchemas(format) })
			if !json.Valid(out) {
				t.Fatalf("output is not JSON: %.200s", out)
			}
			if !bytes.Contains(out, []byte("Resource")) {
				t.Fatalf("output names no resource tool: %.200s", out)
			}
		})
	}
	t.Run("unknown format", func(t *testing.T) {
		var err error
		out := captureStdout(t, func() error { err = exportSchemas("yaml"); return nil })
		if err == nil || len(out) != 0 {
			t.Fatalf("exportSchemas(yaml) = %v with %d bytes, want an error and no output", err, len(out))
		}
	})
}

// captureStdout runs fn with os.Stdout redirected and returns what it wrote.
func captureStdout(t *testing.T, fn func() error) []byte {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	done := make(chan []byte)
	go func() {
		b, _ := io.ReadAll(r)
		done <- b
	}()
	ferr := fn()
	os.Stdout = old
	_ = w.Close()
	out := <-done
	_ = r.Close()
	if ferr != nil {
		t.Fatal(ferr)
	}
	return out
}

// TestConfigOptions pins config-file discovery: GORTEXA_CONFIG names the
// file, etc/config.yaml is the fallback, and a missing file is skipped (env
// and defaults still apply) rather than failing startup.
func TestConfigOptions(t *testing.T) {
	writeCfg := func(t *testing.T, path, addr string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte("server:\n  addr: \""+addr+"\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	addr := func(t *testing.T) string {
		t.Helper()
		opts := append(configOptions(), config.WithEnviron(func() []string { return nil }))
		cfg, err := config.BuildUnvalidated(opts...)
		if err != nil {
			t.Fatal(err)
		}
		return cfg.Server.Addr
	}

	t.Run("GORTEXA_CONFIG wins", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		writeCfg(t, filepath.Join(dir, "etc", "config.yaml"), ":1111")
		explicit := filepath.Join(dir, "custom.yaml")
		writeCfg(t, explicit, ":2222")
		t.Setenv("GORTEXA_CONFIG", explicit)
		if got := addr(t); got != ":2222" {
			t.Fatalf("addr = %q, want :2222 from GORTEXA_CONFIG", got)
		}
	})
	t.Run("etc/config.yaml fallback", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		writeCfg(t, filepath.Join(dir, "etc", "config.yaml"), ":1111")
		t.Setenv("GORTEXA_CONFIG", "")
		if got := addr(t); got != ":1111" {
			t.Fatalf("addr = %q, want :1111 from etc/config.yaml", got)
		}
	})
	t.Run("missing file is skipped", func(t *testing.T) {
		t.Chdir(t.TempDir())
		t.Setenv("GORTEXA_CONFIG", filepath.Join(t.TempDir(), "absent.yaml"))
		if n := len(configOptions()); n != 0 {
			t.Fatalf("configOptions() = %d options for a missing file, want 0", n)
		}
		if got := addr(t); got != ":8080" {
			t.Fatalf("addr = %q, want the :8080 default", got)
		}
	})
}

// TestNewVerifierJWKS pins the key-set branch end to end: a loopback JWKS
// endpoint is fetched at startup and yields a verify-only verifier, and an
// unreachable one fails startup instead of starting with no keys.
func TestNewVerifierJWKS(t *testing.T) {
	ctx := context.Background()
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	b, err := k.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	body, err := json.Marshal(map[string]any{"keys": []map[string]string{
		{"kty": "EC", "kid": "k1", "crv": "P-256", "x": enc(b[1:33]), "y": enc(b[33:])},
	}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }))
	defer srv.Close()

	// A JWT secret alongside jwks_url is ignored: the key-set verifier wins.
	v, err := newVerifier(ctx, config.AuthConfig{JWKSURL: srv.URL, JWTSecret: "0123456789abcdef0123456789abcdef", Issuer: "gortexa"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := v.Sign("u", nil, time.Hour); err == nil {
		t.Fatal("jwks_url selected an HS256 verifier: it signed a token")
	}

	srv.Close()
	if _, err := newVerifier(ctx, config.AuthConfig{JWKSURL: srv.URL, Issuer: "gortexa"}); err == nil {
		t.Fatal("unreachable jwks_url should fail startup")
	}
	if _, err := newVerifier(ctx, config.AuthConfig{JWTSecret: "short", Issuer: "gortexa"}); err == nil {
		t.Fatal("a short HS256 secret should fail startup")
	}
}

// TestNewVerifierIATConfig pins that newVerifier wires auth.require_iat and
// auth.max_token_age into both the HS256 and JWKS verifier paths.
func TestNewVerifierIATConfig(t *testing.T) {
	ctx := context.Background()
	sec := "0123456789abcdef0123456789abcdef"

	tokNoIAT, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"sub": "u",
		"iss": "gortexa",
		"exp": time.Now().Add(time.Hour).Unix(),
	}).SignedString([]byte(sec))
	if err != nil {
		t.Fatal(err)
	}
	vReq, err := newVerifier(ctx, config.AuthConfig{
		JWTSecret:  config.Secret(sec),
		Issuer:     "gortexa",
		RequireIAT: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vReq.Verify(tokNoIAT); !errors.Is(err, auth.ErrMissingIssuedAt) {
		t.Fatalf("HS256 RequireIAT verify err = %v, want ErrMissingIssuedAt", err)
	}

	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	b, err := k.PublicKey.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	enc := base64.RawURLEncoding.EncodeToString
	body, err := json.Marshal(map[string]any{"keys": []map[string]string{
		{"kty": "EC", "kid": "k1", "crv": "P-256", "x": enc(b[1:33]), "y": enc(b[33:])},
	}})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }))
	defer srv.Close()

	vAge, err := newVerifier(ctx, config.AuthConfig{
		JWKSURL:     srv.URL,
		Issuer:      "gortexa",
		MaxTokenAge: time.Hour,
	})
	if err != nil {
		t.Fatal(err)
	}
	ecTok := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{
		"sub": "u",
		"iss": "gortexa",
		"iat": time.Now().Add(-2 * time.Hour).Unix(),
		"exp": time.Now().Add(time.Hour).Unix(),
	})
	ecTok.Header["kid"] = "k1"
	signedEC, err := ecTok.SignedString(k)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vAge.Verify(signedEC); !errors.Is(err, auth.ErrTokenTooOld) {
		t.Fatalf("JWKS MaxTokenAge verify err = %v, want ErrTokenTooOld", err)
	}
	ecNoIAT := jwt.NewWithClaims(jwt.SigningMethodES256, jwt.MapClaims{
		"sub": "u",
		"iss": "gortexa",
		"exp": time.Now().Add(time.Hour).Unix(),
	})
	ecNoIAT.Header["kid"] = "k1"
	signedECNoIAT, err := ecNoIAT.SignedString(k)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := vAge.Verify(signedECNoIAT); !errors.Is(err, auth.ErrMissingIssuedAt) {
		t.Fatalf("JWKS MaxTokenAge without iat err = %v, want ErrMissingIssuedAt", err)
	}
}

func freeTCPAddr(t *testing.T) string {
	t.Helper()
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("allocate ephemeral port: %v", err)
	}
	addr := lis.Addr().String()
	_ = lis.Close()
	return addr
}

// TestRunWithConfigWiring exercises runWithConfig end-to-end: telemetry setup,
// interceptor wiring (auth + custom rate-limit burst), CORS + OpenAPI wrapping,
// MCP origin allowlist (SetAllowedOrigins), HTTP/JSON gateway, and graceful
// shutdown on context cancellation.
func TestRunWithConfigWiring(t *testing.T) {
	prevLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prevLogger) })
	t.Chdir(filepath.Join("..", ".."))

	addr := freeTCPAddr(t)
	secret := "0123456789abcdef0123456789abcdef"
	cfg := &config.Config{
		Server: config.ServerConfig{
			Addr:                    addr,
			ShutdownTimeout:         2 * time.Second,
			IdleTimeout:             10 * time.Second,
			ReadHeaderTimeout:       2 * time.Second,
			GRPCFirstMessageTimeout: 5 * time.Second,
			EnableCORS:              true,
			CORSOrigins:             []string{"https://allowed.example"},
			OpenAPI:                 true,
			RateLimit: config.RateLimitConfig{
				RPS:        0.001, // tiny refill so burst=1 exhausts deterministically
				Burst:      1,
				TTL:        time.Minute,
				MaxEntries: 100,
			},
			CircuitBreaker: config.CircuitBreakerConfig{
				MaxFailures:  3,
				OpenInterval: 5 * time.Second,
				HalfOpenMax:  1,
			},
			LoadShedding: config.LoadSheddingConfig{
				MaxInflight: 64,
			},
		},
		Auth: config.AuthConfig{
			JWTSecret: config.Secret(secret),
			Issuer:    "gortexa",
			TTL:       time.Hour,
		},
		Log: config.LogConfig{
			Level:  "error",
			Format: "json",
		},
		Observ: config.ObservConfig{
			ServiceName:    "gortexa-test",
			ServiceVersion: "test",
			SampleRatio:    1.0,
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- runWithConfig(ctx, cfg)
	}()
	stopped := false
	t.Cleanup(func() {
		cancel()
		if !stopped {
			select {
			case runErr := <-errCh:
				if runErr != nil {
					t.Errorf("server cleanup: %v", runErr)
				}
			case <-time.After(5 * time.Second):
				t.Error("runWithConfig did not exit during cleanup")
			}
		}
	})

	baseURL := "http://" + addr
	hc := &http.Client{Timeout: 2 * time.Second}

	// Wait until /readyz responds 200, surfacing any early server startup failure immediately.
	deadline := time.Now().Add(5 * time.Second)
	for {
		select {
		case runErr := <-errCh:
			stopped = true
			t.Fatalf("runWithConfig exited before becoming ready: %v", runErr)
		default:
		}
		resp, err := hc.Get(baseURL + "/readyz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("server never became ready on /readyz")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// 1. /healthz and /openapi.json with CORS header.
	hz, err := hc.Get(baseURL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	_ = hz.Body.Close()
	if hz.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, want 200", hz.StatusCode)
	}

	reqOpenAPI, _ := http.NewRequest(http.MethodGet, baseURL+"/openapi.json", nil)
	reqOpenAPI.Header.Set("Origin", "https://allowed.example")
	oa, err := hc.Do(reqOpenAPI)
	if err != nil {
		t.Fatalf("GET /openapi.json: %v", err)
	}
	_ = oa.Body.Close()
	if oa.Header.Get("Access-Control-Allow-Origin") != "https://allowed.example" {
		t.Fatalf("CORS ACAO = %q, want https://allowed.example", oa.Header.Get("Access-Control-Allow-Origin"))
	}
	if _, statErr := os.Stat(filepath.Join("gen", "openapiv2", "gortexa.swagger.json")); statErr == nil && oa.StatusCode != http.StatusOK {
		t.Fatalf("GET /openapi.json status = %d, want 200", oa.StatusCode)
	}

	// 2. MCP Origin allowlist (proves bridge.SetAllowedOrigins is wired).
	evilMCP, _ := http.NewRequest(http.MethodPost, baseURL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`))
	evilMCP.Header.Set("Content-Type", "application/json")
	evilMCP.Header.Set("Origin", "https://evil.example")
	evilResp, err := hc.Do(evilMCP)
	if err != nil {
		t.Fatalf("POST /mcp evil origin: %v", err)
	}
	_ = evilResp.Body.Close()
	if evilResp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST /mcp disallowed origin status = %d, want 403", evilResp.StatusCode)
	}

	okMCP, _ := http.NewRequest(http.MethodPost, baseURL+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`))
	okMCP.Header.Set("Content-Type", "application/json")
	okMCP.Header.Set("Origin", "https://allowed.example")
	okResp, err := hc.Do(okMCP)
	if err != nil {
		t.Fatalf("POST /mcp allowed origin: %v", err)
	}
	_ = okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /mcp allowed origin status = %d, want 200", okResp.StatusCode)
	}

	// 3. Gateway auth + custom rate-limit burst=1 wiring.
	// First peer request is unauthenticated (401) and consumes the 1-token burst.
	unauthResp, err := hc.Get(baseURL + "/v1/resources")
	if err != nil {
		t.Fatalf("GET /v1/resources unauth: %v", err)
	}
	_ = unauthResp.Body.Close()
	if unauthResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET /v1/resources status = %d, want 401", unauthResp.StatusCode)
	}
	// Second immediate peer request must hit the configured rate limit (429).
	v := auth.MustNewVerifier([]byte(secret), "gortexa")
	tok, err := v.Sign("tester", nil, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	authReq, _ := http.NewRequest(http.MethodPost, baseURL+"/v1/resources", strings.NewReader(`{"name":"r1"}`))
	authReq.Header.Set("Content-Type", "application/json")
	authReq.Header.Set("Authorization", "Bearer "+tok)
	limitedResp, err := hc.Do(authReq)
	if err != nil {
		t.Fatalf("POST /v1/resources rate-limited: %v", err)
	}
	_ = limitedResp.Body.Close()
	if limitedResp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("second immediate request status = %d, want 429 (custom Burst=1 not wired?)", limitedResp.StatusCode)
	}

	// 4. Graceful shutdown.
	cancel()
	select {
	case runErr := <-errCh:
		stopped = true
		if runErr != nil {
			t.Fatalf("runWithConfig returned error on graceful shutdown: %v", runErr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("runWithConfig did not exit on context cancellation")
	}
}

// TestRunWithConfigStartupErrors pins fail-loud startup error paths in
// runWithConfig (invalid log level and unreachable/insecure JWKS URL).
func TestRunWithConfigStartupErrors(t *testing.T) {
	prevLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(prevLogger) })

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	badLog := &config.Config{
		Log: config.LogConfig{Level: "bogus"},
	}
	err := runWithConfig(ctx, badLog)
	if err == nil || !strings.HasPrefix(err.Error(), "setup logs:") {
		t.Fatalf("runWithConfig(badLog) err = %v, want 'setup logs:' error", err)
	}

	badAuth := &config.Config{
		Server: config.ServerConfig{Addr: "127.0.0.1:0"},
		Auth:   config.AuthConfig{JWKSURL: "http://issuer.example/jwks", Issuer: "gortexa"},
		Log:    config.LogConfig{Level: "error", Format: "json"},
		Observ: config.ObservConfig{ServiceName: "t", ServiceVersion: "dev", SampleRatio: 1},
	}
	err = runWithConfig(ctx, badAuth)
	if err == nil || !strings.HasPrefix(err.Error(), "build auth verifier:") {
		t.Fatalf("runWithConfig(badAuth) err = %v, want 'build auth verifier:' error", err)
	}
}

// TestGovernanceConfigMappingAndDefaults pins 1:1 field mapping across
// rateLimitConfig, circuitBreakerConfig, and loadSheddingConfig as well as the
// production defaults from config.MustBuild.
func TestGovernanceConfigMappingAndDefaults(t *testing.T) {
	def := config.MustBuild(config.WithEnviron(func() []string {
		return []string{"GORTEXA_AUTH__JWT_SECRET=0123456789abcdef0123456789abcdef"}
	}))
	rlDef := rateLimitConfig(def.Server.RateLimit)
	if rlDef.RPS != 200 || rlDef.Burst != 100 || rlDef.TTL != 10*time.Minute || rlDef.MaxEntries != 0 {
		t.Fatalf("default rateLimitConfig = %+v", rlDef)
	}
	cbDef := circuitBreakerConfig(def.Server.CircuitBreaker)
	if cbDef.MaxFailures != 5 || cbDef.OpenInterval != 10*time.Second || cbDef.HalfOpenMax != 2 {
		t.Fatalf("default circuitBreakerConfig = %+v", cbDef)
	}
	lsDef := loadSheddingConfig(def.Server)
	if lsDef.MaxInflight != 1024 {
		t.Fatalf("default loadSheddingConfig MaxInflight = %d, want 1024", lsDef.MaxInflight)
	}

	custom := config.ServerConfig{
		Reflection: true,
		RateLimit: config.RateLimitConfig{
			RPS:        12.5,
			Burst:      34,
			TTL:        45 * time.Second,
			MaxEntries: 678,
		},
		CircuitBreaker: config.CircuitBreakerConfig{
			MaxFailures:  7,
			OpenInterval: 19 * time.Second,
			HalfOpenMax:  3,
		},
		LoadShedding: config.LoadSheddingConfig{
			MaxInflight: 91,
		},
	}
	rl := rateLimitConfig(custom.RateLimit)
	if rl.RPS != 12.5 || rl.Burst != 34 || rl.TTL != 45*time.Second || rl.MaxEntries != 678 {
		t.Fatalf("custom rateLimitConfig = %+v", rl)
	}
	cb := circuitBreakerConfig(custom.CircuitBreaker)
	if cb.MaxFailures != 7 || cb.OpenInterval != 19*time.Second || cb.HalfOpenMax != 3 {
		t.Fatalf("custom circuitBreakerConfig = %+v", cb)
	}
	ls := loadSheddingConfig(custom)
	if ls.MaxInflight != 91 || !ls.Skip("/grpc.reflection.v1.ServerReflection/ServerReflectionInfo") {
		t.Fatalf("custom loadSheddingConfig = %+v", ls)
	}
}

// TestDockerfileModReadonly pins that deploy/Dockerfile's build stage sets
// GOFLAGS=-mod=readonly (matching CI) as its effective module mode and does
// not override it with -mod=mod or -mod=vendor.
func TestDockerfileModReadonly(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "deploy", "Dockerfile"))
	if err != nil {
		t.Fatalf("read deploy/Dockerfile: %v", err)
	}
	var buildLines []string
	inBuild := false
	for line := range strings.SplitSeq(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		if strings.HasPrefix(strings.ToUpper(trimmed), "FROM ") {
			if inBuild {
				break
			}
			if strings.Contains(trimmed, " AS build") {
				inBuild = true
			}
			continue
		}
		if inBuild {
			buildLines = append(buildLines, trimmed)
		}
	}
	if !inBuild || len(buildLines) == 0 {
		t.Fatal("deploy/Dockerfile missing AS build stage")
	}

	// Join backslash continuations so multi-line ENV/RUN instructions evaluate as one.
	joined := strings.ReplaceAll(strings.Join(buildLines, "\n"), "\\\n", " ")
	var lastGOFLAGS string
	for line := range strings.SplitSeq(joined, "\n") {
		for tok := range strings.FieldsSeq(line) {
			if val, ok := strings.CutPrefix(tok, "GOFLAGS="); ok {
				lastGOFLAGS = val
			} else if strings.HasPrefix(tok, "-mod=") && tok != "-mod=readonly" {
				t.Fatalf("deploy/Dockerfile build stage uses disallowed module flag %q", tok)
			}
		}
	}
	if lastGOFLAGS != "-mod=readonly" {
		t.Fatalf("deploy/Dockerfile build stage effective GOFLAGS = %q, want -mod=readonly", lastGOFLAGS)
	}
}
