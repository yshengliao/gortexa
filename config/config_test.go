package config_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/yshengliao/gortexa/config"
)

const validSecret = "0123456789abcdef0123456789abcdef" // 32 bytes

func writeFile(t *testing.T, name, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestThreeLayerPrecedence(t *testing.T) {
	// default server.addr = ":8080"; YAML overrides; env overrides YAML.
	yamlFile := writeFile(t, "config.yaml", "server:\n  addr: \":9000\"\n  shutdown_timeout: 30s\nlog:\n  level: warn\n")
	environ := func() []string {
		return []string{
			"GORTEXA_SERVER__ADDR=:7000",
			"GORTEXA_AUTH__JWT_SECRET=" + validSecret,
		}
	}
	c, err := config.BuildUnvalidated(config.WithConfigFile(yamlFile), config.WithEnviron(environ))
	if err != nil {
		t.Fatal(err)
	}
	if c.Server.Addr != ":7000" { // env wins over yaml(:9000) over default(:8080)
		t.Errorf("addr = %q, want :7000 (env wins)", c.Server.Addr)
	}
	if c.Server.ShutdownTimeout != 30*time.Second { // from yaml, duration parsed
		t.Errorf("shutdown_timeout = %v, want 30s", c.Server.ShutdownTimeout)
	}
	if c.Log.Level != "warn" { // yaml over default(info)
		t.Errorf("log.level = %q, want warn", c.Log.Level)
	}
	if c.Server.OpenAPI != true { // untouched default
		t.Errorf("openapi default not applied")
	}
	if c.Server.Reflection != false { // untouched default
		t.Errorf("reflection default not applied")
	}
	if c.Auth.JWTSecret.Reveal() != validSecret {
		t.Errorf("jwt secret not loaded from env")
	}
}

func TestMustBuildMissingRequiredPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic on missing jwt secret")
		}
	}()
	config.MustBuild(config.WithEnviron(func() []string { return nil }))
}

func TestMustBuildShortSecretPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic on short jwt secret")
		}
	}()
	config.MustBuild(config.WithEnviron(func() []string {
		return []string{"GORTEXA_AUTH__JWT_SECRET=tooshort"}
	}))
}

func TestMustBuildValid(t *testing.T) {
	c := config.MustBuild(config.WithEnviron(func() []string {
		return []string{"GORTEXA_AUTH__JWT_SECRET=" + validSecret}
	}))
	if c.Server.Addr != ":8080" {
		t.Errorf("default addr not applied: %q", c.Server.Addr)
	}
}

func TestSecretMasking(t *testing.T) {
	s := config.Secret(validSecret)
	if s.String() != "****" {
		t.Errorf("String() = %q, want ****", s.String())
	}
	if config.Secret("").String() != "" {
		t.Errorf("empty secret should mask to empty")
	}
	b, err := json.Marshal(struct{ S config.Secret }{S: s})
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `{"S":"****"}` {
		t.Errorf("json = %s, want masked", b)
	}
	if s.Reveal() != validSecret {
		t.Errorf("Reveal should return raw value")
	}
}

// The gRPC first-message deadline ships enabled: a built config carries the
// 30s default so the h2c port is protected without any operator action.
func TestDefaultGRPCFirstMessageTimeout(t *testing.T) {
	cfg := config.MustBuild(config.WithEnviron(func() []string {
		return []string{"GORTEXA_AUTH__JWT_SECRET=" + validSecret}
	}))
	if cfg.Server.GRPCFirstMessageTimeout != 30*time.Second {
		t.Fatalf("server.grpc_first_message_timeout default = %v, want 30s", cfg.Server.GRPCFirstMessageTimeout)
	}
}

func TestCacheTLSConfigEnvAndValidation(t *testing.T) {
	cfg := config.MustBuild(config.WithEnviron(func() []string {
		return []string{
			"GORTEXA_AUTH__JWT_SECRET=" + validSecret,
			"GORTEXA_CACHE__DRIVER=redis",
			"GORTEXA_CACHE__ADDR=redis.internal:6380",
			"GORTEXA_CACHE__TLS__ENABLED=true",
			"GORTEXA_CACHE__TLS__SERVER_NAME=redis.example.com",
			"GORTEXA_CACHE__TLS__CA_FILE=/etc/ssl/redis-ca.pem",
			"GORTEXA_CACHE__TLS__INSECURE_SKIP_VERIFY=false",
		}
	}))
	if !cfg.Cache.TLS.Enabled || cfg.Cache.TLS.ServerName != "redis.example.com" || cfg.Cache.TLS.CAFile != "/etc/ssl/redis-ca.pem" {
		t.Fatalf("unexpected cache.tls config: %+v", cfg.Cache.TLS)
	}

	// rediss:// enables TLS without setting cache.tls.enabled.
	redissCfg := config.MustBuild(config.WithEnviron(func() []string {
		return []string{
			"GORTEXA_AUTH__JWT_SECRET=" + validSecret,
			"GORTEXA_CACHE__DRIVER=redis",
			"GORTEXA_CACHE__ADDR=rediss://redis.internal:6380",
			"GORTEXA_CACHE__TLS__CA_FILE=/etc/ssl/redis-ca.pem",
		}
	}))
	if redissCfg.Cache.TLS.CAFile != "/etc/ssl/redis-ca.pem" {
		t.Fatalf("expected rediss:// with ca_file to validate")
	}

	// Orphan TLS fields without enabled or rediss://, scheme conflicts, or insecure_skip_verify + CA/ServerName must fail Validate.
	for _, env := range [][]string{
		{"GORTEXA_AUTH__JWT_SECRET=" + validSecret, "GORTEXA_CACHE__TLS__CA_FILE=/tmp/ca.pem"},
		{"GORTEXA_AUTH__JWT_SECRET=" + validSecret, "GORTEXA_CACHE__TLS__SERVER_NAME=redis.internal"},
		{"GORTEXA_AUTH__JWT_SECRET=" + validSecret, "GORTEXA_CACHE__TLS__INSECURE_SKIP_VERIFY=true"},
		{"GORTEXA_AUTH__JWT_SECRET=" + validSecret, "GORTEXA_CACHE__ADDR=redis://127.0.0.1:6379", "GORTEXA_CACHE__TLS__ENABLED=true"},
		{"GORTEXA_AUTH__JWT_SECRET=" + validSecret, "GORTEXA_CACHE__ADDR=rediss://127.0.0.1:6379", "GORTEXA_CACHE__TLS__INSECURE_SKIP_VERIFY=true", "GORTEXA_CACHE__TLS__CA_FILE=/tmp/ca.pem"},
	} {
		c, err := config.BuildUnvalidated(config.WithEnviron(func() []string { return env }))
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Validate(); err == nil {
			t.Fatalf("Validate() accepted invalid cache.tls config %v", env)
		}
	}
}

func TestAuthIATConfigDefaultsEnvAndValidation(t *testing.T) {
	def := config.MustBuild(config.WithEnviron(func() []string {
		return []string{"GORTEXA_AUTH__JWT_SECRET=" + validSecret}
	}))
	if def.Auth.RequireIAT || def.Auth.MaxTokenAge != 0 {
		t.Fatalf("defaults: require_iat=%v max_token_age=%v, want false / 0", def.Auth.RequireIAT, def.Auth.MaxTokenAge)
	}

	custom := config.MustBuild(config.WithEnviron(func() []string {
		return []string{
			"GORTEXA_AUTH__JWT_SECRET=" + validSecret,
			"GORTEXA_AUTH__REQUIRE_IAT=true",
			"GORTEXA_AUTH__MAX_TOKEN_AGE=24h",
		}
	}))
	if !custom.Auth.RequireIAT || custom.Auth.MaxTokenAge != 24*time.Hour {
		t.Fatalf("env override: require_iat=%v max_token_age=%v, want true / 24h", custom.Auth.RequireIAT, custom.Auth.MaxTokenAge)
	}

	bad, err := config.BuildUnvalidated(config.WithEnviron(func() []string {
		return []string{
			"GORTEXA_AUTH__JWT_SECRET=" + validSecret,
			"GORTEXA_AUTH__MAX_TOKEN_AGE=-5m",
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := bad.Validate(); err == nil {
		t.Fatal("Validate() accepted negative auth.max_token_age")
	}
}

func TestServerGovernanceConfigDefaultsEnvAndValidation(t *testing.T) {
	def := config.MustBuild(config.WithEnviron(func() []string {
		return []string{"GORTEXA_AUTH__JWT_SECRET=" + validSecret}
	}))
	if def.Server.RateLimit.RPS != 200 || def.Server.RateLimit.Burst != 100 || def.Server.RateLimit.TTL != 10*time.Minute || def.Server.RateLimit.MaxEntries != 0 {
		t.Fatalf("unexpected rate_limit defaults: %+v", def.Server.RateLimit)
	}
	if def.Server.CircuitBreaker.MaxFailures != 5 || def.Server.CircuitBreaker.OpenInterval != 10*time.Second || def.Server.CircuitBreaker.HalfOpenMax != 2 {
		t.Fatalf("unexpected circuit_breaker defaults: %+v", def.Server.CircuitBreaker)
	}
	if def.Server.LoadShedding.MaxInflight != 1024 {
		t.Fatalf("unexpected load_shedding defaults: %+v", def.Server.LoadShedding)
	}

	custom := config.MustBuild(config.WithEnviron(func() []string {
		return []string{
			"GORTEXA_AUTH__JWT_SECRET=" + validSecret,
			"GORTEXA_SERVER__RATE_LIMIT__RPS=0",
			"GORTEXA_SERVER__RATE_LIMIT__BURST=50",
			"GORTEXA_SERVER__RATE_LIMIT__TTL=5m",
			"GORTEXA_SERVER__RATE_LIMIT__MAX_ENTRIES=2000",
			"GORTEXA_SERVER__CIRCUIT_BREAKER__MAX_FAILURES=0",
			"GORTEXA_SERVER__CIRCUIT_BREAKER__OPEN_INTERVAL=30s",
			"GORTEXA_SERVER__CIRCUIT_BREAKER__HALF_OPEN_MAX=4",
			"GORTEXA_SERVER__LOAD_SHEDDING__MAX_INFLIGHT=512",
		}
	}))
	if custom.Server.RateLimit.RPS != 0 || custom.Server.RateLimit.Burst != 50 || custom.Server.RateLimit.TTL != 5*time.Minute || custom.Server.RateLimit.MaxEntries != 2000 {
		t.Fatalf("unexpected custom rate_limit: %+v", custom.Server.RateLimit)
	}
	if custom.Server.CircuitBreaker.MaxFailures != 0 || custom.Server.CircuitBreaker.OpenInterval != 30*time.Second || custom.Server.CircuitBreaker.HalfOpenMax != 4 {
		t.Fatalf("unexpected custom circuit_breaker: %+v", custom.Server.CircuitBreaker)
	}
	if custom.Server.LoadShedding.MaxInflight != 512 {
		t.Fatalf("unexpected custom load_shedding: %+v", custom.Server.LoadShedding)
	}

	for _, env := range [][]string{
		{"GORTEXA_AUTH__JWT_SECRET=" + validSecret, "GORTEXA_SERVER__RATE_LIMIT__RPS=-1"},
		{"GORTEXA_AUTH__JWT_SECRET=" + validSecret, "GORTEXA_SERVER__RATE_LIMIT__RPS=NaN"},
		{"GORTEXA_AUTH__JWT_SECRET=" + validSecret, "GORTEXA_SERVER__RATE_LIMIT__BURST=-1"},
		{"GORTEXA_AUTH__JWT_SECRET=" + validSecret, "GORTEXA_SERVER__RATE_LIMIT__TTL=-1s"},
		{"GORTEXA_AUTH__JWT_SECRET=" + validSecret, "GORTEXA_SERVER__RATE_LIMIT__MAX_ENTRIES=-1"},
		{"GORTEXA_AUTH__JWT_SECRET=" + validSecret, "GORTEXA_SERVER__CIRCUIT_BREAKER__MAX_FAILURES=-1"},
		{"GORTEXA_AUTH__JWT_SECRET=" + validSecret, "GORTEXA_SERVER__CIRCUIT_BREAKER__OPEN_INTERVAL=-1s"},
		{"GORTEXA_AUTH__JWT_SECRET=" + validSecret, "GORTEXA_SERVER__CIRCUIT_BREAKER__HALF_OPEN_MAX=-1"},
		{"GORTEXA_AUTH__JWT_SECRET=" + validSecret, "GORTEXA_SERVER__LOAD_SHEDDING__MAX_INFLIGHT=-1"},
	} {
		c, err := config.BuildUnvalidated(config.WithEnviron(func() []string { return env }))
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Validate(); err == nil {
			t.Fatalf("Validate() accepted invalid governance config %v", env)
		}
	}
}

func TestGovernanceRequiresExplicitZero(t *testing.T) {
	for _, line := range []string{"rate_limit: {rps: false}", "circuit_breaker: {max_failures: 0.5}", "load_shedding: {max_inflight: null}"} {
		path := writeFile(t, "config.yaml", "server:\n  "+line+"\n")
		if _, err := config.BuildUnvalidated(config.WithConfigFile(path), config.WithEnviron(func() []string { return nil })); err == nil {
			t.Errorf("accepted %s", line)
		}
	}
	if _, err := config.BuildUnvalidated(config.WithEnviron(func() []string { return []string{"GORTEXA_SERVER__RATE_LIMIT__RPS="} })); err == nil {
		t.Error("accepted empty RPS")
	}
}

func TestRejectNonFiniteSampling(t *testing.T) {
	for _, v := range []string{"NaN", "+Inf", "-Inf"} {
		c, err := config.BuildUnvalidated(config.WithEnviron(func() []string {
			return []string{"GORTEXA_AUTH__JWT_SECRET=" + validSecret, "GORTEXA_OBSERV__SAMPLE_RATIO=" + v}
		}))
		if err != nil {
			t.Fatal(err)
		}
		if err = c.Validate(); err == nil {
			t.Errorf("accepted non-finite sample ratio %v", c.Observ.SampleRatio)
		}
	}
}
