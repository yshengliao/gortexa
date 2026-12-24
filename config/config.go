// Package config builds Gortexa's configuration from layered sources with a
// fixed precedence: built-in defaults < YAML file < .env file < process
// environment (GORTEXA_ prefix, "__" for nesting). MustBuild fails loud:
// it panics on load errors, missing required values, or a JWT secret shorter
// than 32 bytes. Secret values mask themselves in logs and JSON.
package config

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"net/url"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/go-viper/mapstructure/v2"
	"github.com/knadh/koanf/parsers/dotenv"
	"github.com/knadh/koanf/parsers/yaml"
	"github.com/knadh/koanf/providers/confmap"
	env "github.com/knadh/koanf/providers/env/v2"
	"github.com/knadh/koanf/providers/file"
	"github.com/knadh/koanf/v2"

	"github.com/yshengliao/gortexa/internal/clientip"
)

// devPlaceholderSecret is the sample JWT secret shipped in etc/config.yaml and
// cloned into every `gortexa create` project. Validate rejects it so a real
// deployment can never accidentally run on the publicly-known key.
const devPlaceholderSecret = "dev-only-insecure-secret-change-me-please"

// Config is the root configuration.
type Config struct {
	Server ServerConfig `koanf:"server"`
	Auth   AuthConfig   `koanf:"auth"`
	DB     DBConfig     `koanf:"db"`
	Cache  CacheConfig  `koanf:"cache"`
	MQ     MQConfig     `koanf:"mq"`
	Log    LogConfig    `koanf:"log"`
	Observ ObservConfig `koanf:"observ"`
}

type ServerConfig struct {
	// TrustedProxies lists the proxy CIDRs allowed to forward rate-limit
	// identities via X-Forwarded-For. Empty trusts no proxy.
	TrustedProxies  []string      `koanf:"trusted_proxies"`
	Addr            string        `koanf:"addr"`
	ShutdownTimeout time.Duration `koanf:"shutdown_timeout"`
	// ShutdownTotalTimeout caps the combined delay, drain and hook contexts.
	// Zero preserves independent per-phase budgets.
	ShutdownTotalTimeout time.Duration `koanf:"shutdown_total_timeout"`
	// ShutdownDelay is how long Shutdown keeps the listener open, answering
	// /readyz with 503 and gRPC health with NOT_SERVING, before closing it. A
	// load balancer that has not yet observed the readiness flip keeps routing
	// new connections for one probe period; without the delay those were
	// refused. Zero (default) keeps the previous behaviour.
	ShutdownDelay     time.Duration `koanf:"shutdown_delay"`
	ReadTimeout       time.Duration `koanf:"read_timeout"`
	WriteTimeout      time.Duration `koanf:"write_timeout"`
	IdleTimeout       time.Duration `koanf:"idle_timeout"`
	ReadHeaderTimeout time.Duration `koanf:"read_header_timeout"`
	// MaxHeaderBytes is the net/http header budget. Zero keeps the Go default.
	MaxHeaderBytes int `koanf:"max_header_bytes"`
	// GRPCFirstMessageTimeout bounds how long an external gRPC stream on the
	// h2c port may wait for the complete first request message after
	// HEADERS. grpc-go's ServeHTTP mode reads that message before any
	// interceptor runs, so without this deadline a client can park streams
	// that no stage of the chain (load shedding, rate limiting, auth) ever
	// sees and that neither read_timeout (disabled) nor idle_timeout (fires
	// only on a connection with no streams) ends. The deadline covers the 5-byte prefix
	// and the declared payload. Subsequent messages have no such deadline.
	// Zero means the default (30s); a negative value disables it.
	GRPCFirstMessageTimeout time.Duration        `koanf:"grpc_first_message_timeout"`
	EnableCORS              bool                 `koanf:"enable_cors"`
	CORSOrigins             []string             `koanf:"cors_origins"`
	OpenAPI                 bool                 `koanf:"openapi"`
	Reflection              bool                 `koanf:"reflection"`
	RateLimit               RateLimitConfig      `koanf:"rate_limit"`
	CircuitBreaker          CircuitBreakerConfig `koanf:"circuit_breaker"`
	LoadShedding            LoadSheddingConfig   `koanf:"load_shedding"`
}

// RateLimitConfig configures the per-peer token-bucket rate limiter. RPS == 0
// disables rate limiting. Zero values on Burst (1), TTL (10m), and MaxEntries
// (100000) fall back to the interceptor's built-in defaults.
type RateLimitConfig struct {
	RPS        float64       `koanf:"rps"`
	Burst      int           `koanf:"burst"`
	TTL        time.Duration `koanf:"ttl"`
	MaxEntries int           `koanf:"max_entries"`
}

// CircuitBreakerConfig configures the per-method circuit breaker.
// MaxFailures == 0 disables the breaker. Zero values on OpenInterval (5s) and
// HalfOpenMax (1) fall back to the interceptor's built-in defaults.
type CircuitBreakerConfig struct {
	MaxFailures  int           `koanf:"max_failures"`
	OpenInterval time.Duration `koanf:"open_interval"`
	HalfOpenMax  int           `koanf:"half_open_max"`
}

// LoadSheddingConfig configures the inflight request/stream budget.
// MaxInflight == 0 disables inflight shedding.
type LoadSheddingConfig struct {
	MaxInflight int `koanf:"max_inflight"`
}

type AuthConfig struct {
	JWTSecret Secret `koanf:"jwt_secret"`
	// JWKSURL, when set, switches verification to RS256/ES256 against the key
	// set published at this URL (https, or http on loopback). JWTSecret is then
	// neither required nor used.
	JWKSURL string `koanf:"jwks_url"`
	Issuer  string `koanf:"issuer"`
	// Audience, when set, is stamped into and required from every token: it
	// isolates services that share a secret and issuer (a token minted for
	// service A is rejected by service B). Empty keeps aud unchecked.
	Audience string        `koanf:"audience"`
	TTL      time.Duration `koanf:"ttl"`
	// RequireIAT requires tokens to carry an iat claim and rejects tokens
	// issued in the future beyond the verifier's clock-skew leeway. Default
	// false for backwards compatibility.
	RequireIAT bool `koanf:"require_iat"`
	// MaxTokenAge caps token age (now - iat) when positive, even if exp is
	// still ahead. Setting a positive max age implies RequireIAT.
	MaxTokenAge time.Duration `koanf:"max_token_age"`
}

type DBConfig struct {
	DSN      Secret `koanf:"dsn"`
	MaxConns int32  `koanf:"max_conns"`
}

type CacheConfig struct {
	Driver string `koanf:"driver"` // "memory" (default, no external service) | "redis"
	// Addr is host:port, redis://..., or rediss://... for TLS. Prefer setting
	// Password separately rather than embedding credentials in Addr.
	Addr     string `koanf:"addr"`
	Password Secret `koanf:"password"`
	DB       int    `koanf:"db"`
	// Client tunables (redis driver). Each zero value keeps the RESP client's
	// built-in default (5s dial, 3s read/write, 10-conn pool), so operators can
	// shorten timeouts to fail fast behind a load balancer or size the pool for a
	// busy service without the framework hard-coding either.
	DialTimeout  time.Duration  `koanf:"dial_timeout"`
	ReadTimeout  time.Duration  `koanf:"read_timeout"`
	WriteTimeout time.Duration  `koanf:"write_timeout"`
	PoolSize     int            `koanf:"pool_size"`
	TLS          CacheTLSConfig `koanf:"tls"`
	// MaxEntries bounds the memory driver. The default backend is per-process
	// and used to grow without limit, so a handler caching per-request-derived
	// keys (per user, per query) let a client grow the heap until OOM. When the
	// cache is full a Set evicts an existing entry (expired ones first). Zero
	// means the default (100000); a negative value removes the bound.
	MaxEntries int `koanf:"max_entries"`
}

// CacheTLSConfig configures TLS for the redis cache driver. All fields
// default off so plaintext connections remain unchanged unless opted in.
type CacheTLSConfig struct {
	Enabled            bool   `koanf:"enabled"`
	ServerName         string `koanf:"server_name"`
	CAFile             string `koanf:"ca_file"`
	InsecureSkipVerify bool   `koanf:"insecure_skip_verify"`
}

type MQConfig struct {
	// Driver selects the MQ backend: "nats" (default; core NATS, at-most-once)
	// or "jetstream" (durable, at-least-once with redelivery — handlers must
	// be idempotent).
	Driver string `koanf:"driver"`
	// URL accepts a comma-separated NATS server list, e.g.
	// "nats://a:4222,nats://b:4222". Typed Secret because a NATS URL can embed
	// credentials (nats://user:pass@host), so it must mask like DSN/Password
	// rather than risk a debug log leaking it.
	URL Secret `koanf:"url"`
	// GroupID selects delivery semantics: empty (default) fans out — every
	// subscription receives every message published after it subscribed;
	// non-empty load-balances — subscriptions sharing the group split the
	// stream (a core NATS queue group / a shared durable JetStream consumer).
	GroupID string `koanf:"group_id"`
}

type LogConfig struct {
	Level  string `koanf:"level"`  // debug|info|warn|error
	Format string `koanf:"format"` // json|text
}

type ObservConfig struct {
	ServiceName    string `koanf:"service_name"`
	ServiceVersion string `koanf:"service_version"`
	TracingOTLP    string `koanf:"tracing_otlp"` // OTLP endpoint; empty disables
	MetricsOTLP    string `koanf:"metrics_otlp"` // OTLP endpoint; empty disables
	LogsOTLP       string `koanf:"logs_otlp"`
	// OTLPInsecure exports telemetry over cleartext gRPC (no TLS). Default false:
	// the OTLP exporters use TLS so telemetry — including GenAI-captured content —
	// is not sent in cleartext to a remote collector. Set true only for a local
	// dev collector (e.g. the docker-compose stack).
	OTLPInsecure        bool     `koanf:"otlp_insecure"`
	SampleRatio         float64  `koanf:"sample_ratio"`
	GenAICaptureContent bool     `koanf:"genai_capture_content"`
	GenAIMaskFields     []string `koanf:"genai_mask_fields"`
}

func defaults() map[string]any {
	return map[string]any{
		"server.addr":                   ":8080",
		"server.shutdown_timeout":       "20s",
		"server.shutdown_total_timeout": "0s",
		"server.shutdown_delay":         "0s",
		// read_timeout and write_timeout are 0 (disabled): the single h2c server
		// multiplexes long-lived HTTP/2 streams and both deadlines are armed
		// per-stream. write_timeout would kill a server-stream (Health.Watch) or
		// MCP SSE mid-response; read_timeout would reset a slow
		// client-streaming/bidi request whose body spans more than the window.
		// read_header_timeout still bounds the header phase (slow-loris guard).
		"server.read_timeout":                  "0",
		"server.write_timeout":                 "0",
		"server.idle_timeout":                  "60s",
		"server.read_header_timeout":           "5s",
		"server.grpc_first_message_timeout":    "30s",
		"server.enable_cors":                   false,
		"server.openapi":                       true,
		"server.reflection":                    false,
		"auth.issuer":                          "gortexa",
		"auth.ttl":                             "1h",
		"auth.require_iat":                     false,
		"auth.max_token_age":                   "0s",
		"db.max_conns":                         10,
		"cache.driver":                         "memory", // in-memory default; "redis" opts in to a distributed cache
		"cache.addr":                           "localhost:6379",
		"cache.tls.enabled":                    false,
		"cache.tls.insecure_skip_verify":       false,
		"cache.max_entries":                    100000,
		"mq.driver":                            "nats",
		"log.level":                            "info",
		"log.format":                           "json",
		"observ.service_name":                  "gortexa",
		"observ.service_version":               "dev",
		"observ.sample_ratio":                  1.0,
		"observ.genai_mask_fields":             []string{"password", "token", "secret", "authorization", "api_key"},
		"server.rate_limit.rps":                200.0,
		"server.rate_limit.burst":              100,
		"server.rate_limit.ttl":                "10m",
		"server.rate_limit.max_entries":        0,
		"server.circuit_breaker.max_failures":  5,
		"server.circuit_breaker.open_interval": "10s",
		"server.circuit_breaker.half_open_max": 2,
		"server.load_shedding.max_inflight":    1024,
	}
}

// Option configures BuildUnvalidated.
type Option func(*options)

type options struct {
	configFile string
	dotenvFile string
	prefix     string
	environ    func() []string
}

// WithConfigFile loads a YAML file layer.
func WithConfigFile(path string) Option { return func(o *options) { o.configFile = path } }

// WithDotEnvFile loads a .env file layer (keys use the env prefix/format).
func WithDotEnvFile(path string) Option { return func(o *options) { o.dotenvFile = path } }

// WithEnvPrefix overrides the environment prefix (default "GORTEXA_").
func WithEnvPrefix(prefix string) Option { return func(o *options) { o.prefix = prefix } }

// WithEnviron injects the environment (default os.Environ) — used in tests.
func WithEnviron(fn func() []string) Option { return func(o *options) { o.environ = fn } }

func envKeyToPath(prefix string) func(string) string {
	return func(s string) string {
		s = strings.TrimPrefix(s, prefix)
		s = strings.ToLower(s)
		return strings.ReplaceAll(s, "__", ".")
	}
}

// BuildUnvalidated assembles a Config from all configured layers but does not
// run Validate; callers must call Validate themselves or use MustBuild.
func BuildUnvalidated(opts ...Option) (*Config, error) {
	o := options{prefix: "GORTEXA_", environ: os.Environ}
	for _, opt := range opts {
		opt(&o)
	}

	k := koanf.New(".")
	if err := k.Load(confmap.Provider(defaults(), "."), nil); err != nil {
		return nil, fmt.Errorf("load defaults: %w", err)
	}
	if o.configFile != "" {
		if err := k.Load(file.Provider(o.configFile), yaml.Parser()); err != nil {
			return nil, fmt.Errorf("load config file %q: %w", o.configFile, err)
		}
	}
	if o.dotenvFile != "" {
		if err := k.Load(file.Provider(o.dotenvFile), dotenv.ParserEnv(o.prefix, ".", envKeyToPath(o.prefix))); err != nil {
			// A parse error embeds raw file bytes (secret values); only a read
			// error is safe to surface.
			if _, ok := errors.AsType[*fs.PathError](err); !ok {
				return nil, fmt.Errorf("load dotenv %q: malformed file", o.dotenvFile)
			}
			return nil, fmt.Errorf("load dotenv %q: %w", o.dotenvFile, err)
		}
	}
	transform := envKeyToPath(o.prefix)
	if err := k.Load(env.Provider(".", env.Opt{
		Prefix:        o.prefix,
		EnvironFunc:   o.environ,
		TransformFunc: func(key, val string) (string, any) { return transform(key), val },
	}), nil); err != nil {
		return nil, fmt.Errorf("load env: %w", err)
	}

	// An explicit zero disables a protection. Weak decoding would also turn
	// false, an empty override or a fractional count into zero.
	for _, key := range []string{"server.rate_limit.rps", "server.circuit_breaker.max_failures", "server.load_shedding.max_inflight"} {
		switch v := k.Get(key).(type) {
		case nil, bool:
			return nil, fmt.Errorf("config: %s requires a number", key)
		case string:
			if strings.TrimSpace(v) == "" {
				return nil, fmt.Errorf("config: %s requires a number", key)
			}
		case float64:
			if key != "server.rate_limit.rps" {
				return nil, fmt.Errorf("config: %s requires an integer", key)
			}
		}
	}
	var c Config
	var decoded mapstructure.Metadata
	if err := k.UnmarshalWithConf("", &c, koanf.UnmarshalConf{
		Tag: "koanf",
		DecoderConfig: &mapstructure.DecoderConfig{
			Result:           &c,
			Metadata:         &decoded,
			TagName:          "koanf",
			WeaklyTypedInput: true,
			DecodeHook: mapstructure.ComposeDecodeHookFunc(
				mapstructure.StringToTimeDurationHookFunc(),
				// Env/dotenv values arrive as strings; split comma lists into slices
				// so a list-valued key (cors_origins, observ.genai_mask_fields) can be
				// set from the environment instead of collapsing to a single-element
				// slice.
				stringToTrimmedSlice(),
				rejectBareNumericDuration(),
				rejectIntOverflow(),
			),
		},
	}); err != nil {
		return nil, fmt.Errorf("unmarshal config: %w", err)
	}
	// Unknown auth settings silently disable optional checks. Scope this to auth:
	// the environment prefix also covers GORTEXA_CONFIG and application keys.
	for _, key := range decoded.Unused {
		k := strings.ToLower(key)
		if k == "auth" || strings.HasPrefix(k, "auth.") || strings.HasPrefix(k, "auth_") {
			return nil, fmt.Errorf("config: unknown auth setting %q", key)
		}
	}
	if err := c.Cache.extractURLPassword(); err != nil {
		return nil, err
	}
	return &c, nil
}

// Keep credentials in Secret so dumping the loaded config cannot expose them.
// Addr remains a string for callers that supply a plain host and port.
func (c *CacheConfig) extractURLPassword() error {
	if !strings.Contains(c.Addr, "@") {
		return nil
	}
	u, err := url.Parse(strings.TrimSpace(c.Addr))
	if err != nil || (u.Scheme != "redis" && u.Scheme != "rediss") || u.Hostname() == "" || u.User == nil {
		return errors.New("config: invalid Redis URL in cache.addr")
	}
	if name := u.User.Username(); name != "" && name != "default" {
		return errors.New("config: cache.addr only supports the default Redis user")
	}
	if password, _ := u.User.Password(); password != "" {
		if c.Password != "" && c.Password.Reveal() != password {
			return errors.New("config: cache.password conflicts with password in cache.addr")
		}
		c.Password = Secret(password)
	}
	u.User = nil
	c.Addr = u.String()
	return nil
}

// stringToTrimmedSlice splits a comma list into a slice, trimming each entry
// and dropping empty ones: list values are matched exactly (CORS, MCP origin
// allowlist), so "a, b" must yield "b", not " b".
func stringToTrimmedSlice() mapstructure.DecodeHookFuncType {
	return func(from reflect.Type, to reflect.Type, data any) (any, error) {
		if from.Kind() != reflect.String || to.Kind() != reflect.Slice {
			return data, nil
		}
		out := []string{}
		for p := range strings.SplitSeq(reflect.ValueOf(data).String(), ",") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
		return out, nil
	}
}

// rejectBareNumericDuration fails a config load when a time.Duration field is
// given a bare number (e.g. `shutdown_timeout: 30`), which mapstructure's weak
// typing would otherwise silently read as 30 nanoseconds. Durations must be
// strings like "30s".
func rejectBareNumericDuration() mapstructure.DecodeHookFuncType {
	durationType := reflect.TypeFor[time.Duration]()
	return func(from reflect.Type, to reflect.Type, data any) (any, error) {
		// Skip when the target isn't a Duration, or when the value is already a
		// Duration (e.g. the prior string→Duration hook already converted "30s";
		// time.Duration's own kind is Int64, which we must not reject).
		if to != durationType || from == durationType {
			return data, nil
		}
		switch from.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
			reflect.Float32, reflect.Float64:
			return nil, fmt.Errorf("duration must be a string like \"30s\", not the bare number %v (a bare number would be read as nanoseconds)", data)
		}
		return data, nil
	}
}

// rejectIntOverflow fails a YAML integer that does not fit the target's sized
// integer field. mapstructure converts int→int32 with a plain SetInt, so
// `db.max_conns: 4294967306` silently became 10 and 4294967296 became 0 — a
// misconfiguration that ran degraded with no error. (Env and dotenv values are
// strings and already fail on overflow through strconv.)
func rejectIntOverflow() mapstructure.DecodeHookFuncType {
	return func(from reflect.Type, to reflect.Type, data any) (any, error) {
		var bits int
		switch to.Kind() {
		case reflect.Int8, reflect.Uint8:
			bits = 8
		case reflect.Int16, reflect.Uint16:
			bits = 16
		case reflect.Int32, reflect.Uint32:
			bits = 32
		default:
			return data, nil
		}
		v := reflect.ValueOf(data)
		var lo, hi float64
		switch to.Kind() {
		case reflect.Int8, reflect.Int16, reflect.Int32:
			lo, hi = -math.Exp2(float64(bits-1)), math.Exp2(float64(bits-1))-1
		default:
			lo, hi = 0, math.Exp2(float64(bits))-1
		}
		var f float64
		switch from.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
			f = float64(v.Int())
		case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
			f = float64(v.Uint())
		case reflect.Float32, reflect.Float64:
			f = v.Float()
		default:
			return data, nil
		}
		if f < lo || f > hi {
			return nil, fmt.Errorf("%v does not fit a %d-bit integer", data, bits)
		}
		return data, nil
	}
}

// BuildForExternalAuth loads and validates a configuration for application-owned
// authentication. It does not install authentication. Only the JWT credential
// and issuer requirements are waived; explicitly supplied secrets are checked.
func BuildForExternalAuth(opts ...Option) (*Config, error) {
	c, err := BuildUnvalidated(opts...)
	if err != nil {
		return nil, err
	}
	if err := c.validate(false); err != nil {
		return nil, err
	}
	return c, nil
}

// Validate enforces required fields and invariants, including JWT authentication.
func (c *Config) Validate() error { return c.validate(true) }

func (c *Config) validate(requireJWT bool) error {
	var errs []string
	if _, err := clientip.Parse(c.Server.TrustedProxies); err != nil {
		errs = append(errs, err.Error())
	}
	if c.Server.Addr == "" {
		errs = append(errs, "server.addr is required")
	}
	if c.Server.ShutdownTotalTimeout < 0 {
		errs = append(errs, "server.shutdown_total_timeout must not be negative")
	}
	if c.Server.MaxHeaderBytes < 0 {
		errs = append(errs, "server.max_header_bytes must not be negative")
	}
	if math.IsNaN(c.Observ.SampleRatio) || math.IsInf(c.Observ.SampleRatio, 0) {
		errs = append(errs, "observ.sample_ratio must be finite")
	}
	if math.IsNaN(c.Server.RateLimit.RPS) || math.IsInf(c.Server.RateLimit.RPS, 0) || c.Server.RateLimit.RPS < 0 {
		errs = append(errs, "server.rate_limit.rps must be a finite non-negative number")
	}
	if c.Server.RateLimit.Burst < 0 {
		errs = append(errs, "server.rate_limit.burst must not be negative")
	}
	if c.Server.RateLimit.TTL < 0 {
		errs = append(errs, "server.rate_limit.ttl must not be negative")
	}
	if c.Server.RateLimit.MaxEntries < 0 {
		errs = append(errs, "server.rate_limit.max_entries must not be negative")
	}
	if c.Server.CircuitBreaker.MaxFailures < 0 {
		errs = append(errs, "server.circuit_breaker.max_failures must not be negative")
	}
	if c.Server.CircuitBreaker.OpenInterval < 0 {
		errs = append(errs, "server.circuit_breaker.open_interval must not be negative")
	}
	if c.Server.CircuitBreaker.HalfOpenMax < 0 {
		errs = append(errs, "server.circuit_breaker.half_open_max must not be negative")
	}
	if c.Server.LoadShedding.MaxInflight < 0 {
		errs = append(errs, "server.load_shedding.max_inflight must not be negative")
	}
	switch {
	case c.Auth.JWKSURL != "":
		// Asymmetric verification: the secret is unused, so it is not checked.
	case c.Auth.JWTSecret == "":
		if requireJWT {
			errs = append(errs, "auth.jwt_secret (or auth.jwks_url) is required")
		}
	case c.Auth.JWTSecret.Reveal() == devPlaceholderSecret:
		errs = append(errs, "auth.jwt_secret is the built-in dev placeholder; set a real secret via GORTEXA_AUTH__JWT_SECRET")
	case len(c.Auth.JWTSecret) < 32:
		errs = append(errs, "auth.jwt_secret must be at least 32 bytes")
	}
	// Require a non-empty issuer so the JWT issuer check is always active. An
	// empty issuer silently disables jwt.WithIssuer (see the auth package), which
	// would accept any token minted with a shared secret regardless of its iss
	// claim — defence-in-depth an operator should not be able to drop by
	// blanking GORTEXA_AUTH__ISSUER.
	if requireJWT && strings.TrimSpace(c.Auth.Issuer) == "" {
		errs = append(errs, "auth.issuer is required")
	}
	if c.Auth.MaxTokenAge < 0 {
		errs = append(errs, "auth.max_token_age must not be negative")
	}
	cacheAddr := strings.TrimSpace(c.Cache.Addr)
	schemeTLS := strings.HasPrefix(strings.ToLower(cacheAddr), "rediss://")
	schemePlain := strings.HasPrefix(strings.ToLower(cacheAddr), "redis://")
	serverName := strings.TrimSpace(c.Cache.TLS.ServerName)
	caFile := strings.TrimSpace(c.Cache.TLS.CAFile)
	if schemePlain && c.Cache.TLS.Enabled {
		errs = append(errs, "cache.addr uses plaintext redis:// scheme while cache.tls.enabled is true; use rediss:// or host:port")
	}
	if !c.Cache.TLS.Enabled && !schemeTLS &&
		(serverName != "" || caFile != "" || c.Cache.TLS.InsecureSkipVerify) {
		errs = append(errs, "cache.tls options require cache.tls.enabled or a rediss:// addr")
	}
	if c.Cache.TLS.InsecureSkipVerify && (serverName != "" || caFile != "") {
		errs = append(errs, "cache.tls.insecure_skip_verify cannot be combined with server_name or ca_file")
	}
	if len(errs) > 0 {
		return fmt.Errorf("invalid config: %s", strings.Join(errs, "; "))
	}
	return nil
}

// MustBuild builds via BuildUnvalidated and validates, panicking on any
// failure (fail-loud startup).
func MustBuild(opts ...Option) *Config {
	c, err := BuildUnvalidated(opts...)
	if err != nil {
		panic("config: " + err.Error())
	}
	if err := c.Validate(); err != nil {
		panic("config: " + err.Error())
	}
	return c
}
