package config_test

import (
	"strings"
	"testing"

	"github.com/yshengliao/gortexa/config"
)

// TestEnvSliceDecoding verifies a list-valued key can be set from the
// environment as a comma-separated string (previously it collapsed into a
// single-element slice).
func TestEnvSliceDecoding(t *testing.T) {
	c, err := config.BuildUnvalidated(config.WithEnviron(func() []string {
		return []string{
			"GORTEXA_AUTH__JWT_SECRET=" + validSecret,
			"GORTEXA_SERVER__CORS_ORIGINS=https://a.example,https://b.example,https://c.example",
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	got := c.Server.CORSOrigins
	want := []string{"https://a.example", "https://b.example", "https://c.example"}
	if len(got) != len(want) {
		t.Fatalf("cors_origins = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("cors_origins[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

// TestBareNumericDurationRejected verifies a bare number for a duration field is
// rejected instead of being silently read as nanoseconds.
func TestBareNumericDurationRejected(t *testing.T) {
	yaml := writeFile(t, "config.yaml", "server:\n  shutdown_timeout: 30\n")
	_, err := config.BuildUnvalidated(
		config.WithConfigFile(yaml),
		config.WithEnviron(func() []string { return []string{"GORTEXA_AUTH__JWT_SECRET=" + validSecret} }),
	)
	if err == nil {
		t.Fatal("bare-number duration must be rejected")
	}
	if !strings.Contains(err.Error(), "duration must be a string") {
		t.Fatalf("error = %v, want a duration-format message", err)
	}
}

// TestDevPlaceholderSecretRejected verifies the server refuses the committed dev
// JWT secret (auth-bypass guard).
func TestDevPlaceholderSecretRejected(t *testing.T) {
	c, err := config.BuildUnvalidated(config.WithEnviron(func() []string {
		return []string{"GORTEXA_AUTH__JWT_SECRET=dev-only-insecure-secret-change-me-please"}
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Validate(); err == nil {
		t.Fatal("the built-in dev placeholder secret must be rejected")
	} else if !strings.Contains(err.Error(), "dev placeholder") {
		t.Fatalf("error = %v, want a placeholder-secret message", err)
	}
}

// TestEmptyIssuerRejected pins that blanking the issuer fails validation, so the
// jwt.WithIssuer check can never be silently disabled by GORTEXA_AUTH__ISSUER=.
func TestEmptyIssuerRejected(t *testing.T) {
	c, err := config.BuildUnvalidated(config.WithEnviron(func() []string {
		return []string{
			"GORTEXA_AUTH__JWT_SECRET=" + validSecret,
			"GORTEXA_AUTH__ISSUER=",
		}
	}))
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Validate(); err == nil {
		t.Fatal("an empty auth.issuer must be rejected")
	} else if !strings.Contains(err.Error(), "issuer") {
		t.Fatalf("error = %v, want an issuer-required message", err)
	}
}

// TestOTLPSecureByDefault pins that OTLP export uses TLS unless cleartext is
// explicitly opted in, so telemetry is never sent in cleartext by accident.
func TestOTLPSecureByDefault(t *testing.T) {
	c, err := config.BuildUnvalidated(config.WithEnviron(func() []string {
		return []string{"GORTEXA_AUTH__JWT_SECRET=" + validSecret}
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Observ.OTLPInsecure {
		t.Fatal("observ.otlp_insecure must default to false (TLS)")
	}
}

// The server and the runtime image both load this file before applying env.
func TestShippedConfigOTLPSecurity(t *testing.T) {
	for _, local := range []bool{false, true} {
		env := []string{
			"GORTEXA_AUTH__JWT_SECRET=" + validSecret,
			"GORTEXA_OBSERV__TRACING_OTLP=collector.example:4317",
		}
		if local {
			env[1] = "GORTEXA_OBSERV__TRACING_OTLP=localhost:4317"
			env = append(env, "GORTEXA_OBSERV__OTLP_INSECURE=true")
		}
		c, err := config.BuildUnvalidated(config.WithConfigFile("../etc/config.yaml"),
			config.WithEnviron(func() []string { return env }))
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Validate(); err != nil {
			t.Fatal(err)
		}
		if c.Observ.TracingOTLP == "" || c.Observ.OTLPInsecure != local {
			t.Errorf("endpoint=%q insecure=%t, want explicit opt-in=%t", c.Observ.TracingOTLP, c.Observ.OTLPInsecure, local)
		}
	}
}

// TestEnvSliceDecodingTrimsEntries verifies list entries are trimmed and empty
// ones dropped: CORS and the MCP origin allowlist match entries exactly.
func TestEnvSliceDecodingTrimsEntries(t *testing.T) {
	c, err := config.BuildUnvalidated(config.WithEnviron(func() []string {
		return []string{"GORTEXA_SERVER__CORS_ORIGINS= https://a.example, https://b.example ,,"}
	}))
	if err != nil {
		t.Fatal(err)
	}
	got := c.Server.CORSOrigins
	if len(got) != 2 || got[0] != "https://a.example" || got[1] != "https://b.example" {
		t.Fatalf("cors_origins = %q, want [https://a.example https://b.example]", got)
	}
}

// TestMalformedDotenvDoesNotLeakContent verifies a dotenv parse error, which
// embeds raw file bytes, never reaches the error (and MustBuild's panic).
func TestMalformedDotenvDoesNotLeakContent(t *testing.T) {
	const secret = "s3cr3t-real-key-that-must-not-leak"
	path := writeFile(t, ".env", "GORTEXA_AUTH__JWT_SECRET=\""+secret+"\n")
	_, err := config.BuildUnvalidated(config.WithDotEnvFile(path))
	if err == nil {
		t.Fatal("expected error for malformed dotenv")
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatalf("error leaks dotenv content: %v", err)
	}
}

func TestUnknownAuthOptionsRejected(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts []config.Option
		env  string
	}{
		{"yaml", []config.Option{config.WithConfigFile(writeFile(t, "bad.yaml", "auth:\n  audence: private-value\n"))}, ""},
		{"case collision", []config.Option{config.WithConfigFile(writeFile(t, "bad-case.yaml", "Auth:\n  audience: private-value\n"))}, ""},
		{"dotenv", []config.Option{config.WithDotEnvFile(writeFile(t, ".env", "GORTEXA_AUTH__AUDENCE=private-value\n"))}, ""},
		{"environment", nil, "GORTEXA_AUTH__AUDENCE=private-value"},
		{"separator", nil, "GORTEXA_AUTH_AUDIENCE=private-value"},
		{"iat", nil, "GORTEXA_AUTH__REQUIRES_IAT=private-value"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := append(tc.opts, config.WithEnviron(func() []string {
				return []string{"GORTEXA_AUTH__JWT_SECRET=" + validSecret, tc.env}
			}))
			_, err := config.BuildUnvalidated(opts...)
			if err == nil || !strings.Contains(err.Error(), "auth") || strings.Contains(err.Error(), "private-value") {
				t.Fatalf("want unknown auth key error without value, got %v", err)
			}
		})
	}
}

func TestAuthAudienceWithConfigPath(t *testing.T) {
	c := config.MustBuild(config.WithEnviron(func() []string {
		return []string{"GORTEXA_CONFIG=/etc/gortexa/config.yaml", "GORTEXA_AUTH__JWT_SECRET=" + validSecret, "GORTEXA_AUTH__AUDIENCE=orders"}
	}))
	if c.Auth.Audience != "orders" {
		t.Fatal("lost audience")
	}
}

func TestTrustedProxyConfig(t *testing.T) {
	c := config.MustBuild(config.WithEnviron(func() []string {
		return []string{
			"GORTEXA_AUTH__JWT_SECRET=" + validSecret, "GORTEXA_SERVER__TRUSTED_PROXIES=192.0.2.1/32, 2001:db8::/64",
		}
	}))
	if len(c.Server.TrustedProxies) != 2 {
		t.Fatal("missing proxy CIDRs")
	}
	for _, bad := range []string{"invalid", "0.0.0.0/0", "::/0", "192.0.2.1/24", "::ffff:192.0.2.1/128"} {
		c.Server.TrustedProxies = []string{bad}
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "trusted_proxies") {
			t.Errorf("accepted %q: %v", bad, err)
		}
	}
}
