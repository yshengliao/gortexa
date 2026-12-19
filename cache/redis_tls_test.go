package cache_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"log/slog"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	apperr "github.com/yshengliao/gortexa/apperr"
	"github.com/yshengliao/gortexa/cache"
	"github.com/yshengliao/gortexa/config"
)

type testTLSFixtures struct {
	serverTLS *tls.Config
	caFile    string
	badCAFile string
}

func newTestTLSFixtures(t *testing.T, dnsName string) testTLSFixtures {
	t.Helper()

	genCA := func(cn string) (*x509.Certificate, *ecdsa.PrivateKey, []byte) {
		key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		tmpl := &x509.Certificate{
			SerialNumber:          big.NewInt(1),
			Subject:               pkix.Name{CommonName: cn},
			NotBefore:             time.Now().Add(-time.Hour),
			NotAfter:              time.Now().Add(24 * time.Hour),
			KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
			BasicConstraintsValid: true,
			IsCA:                  true,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
		if err != nil {
			t.Fatal(err)
		}
		cert, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		pemBytes := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
		return cert, key, pemBytes
	}

	caCert, caKey, caPEM := genCA("test-redis-ca")
	_, _, badCAPEM := genCA("other-redis-ca")

	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: dnsName},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		DNSNames:     []string{dnsName},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}

	dir := t.TempDir()
	caFile := filepath.Join(dir, "ca.pem")
	badCAFile := filepath.Join(dir, "bad-ca.pem")
	if err := os.WriteFile(caFile, caPEM, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(badCAFile, badCAPEM, 0o600); err != nil {
		t.Fatal(err)
	}

	return testTLSFixtures{
		serverTLS: &tls.Config{
			MinVersion: tls.VersionTLS12,
			Certificates: []tls.Certificate{{
				Certificate: [][]byte{srvDER},
				PrivateKey:  srvKey,
			}},
		},
		caFile:    caFile,
		badCAFile: badCAFile,
	}
}

func startTLSMiniredis(t *testing.T, tlsCfg *tls.Config, password string) *miniredis.Miniredis {
	t.Helper()
	mr, err := miniredis.RunTLS(tlsCfg)
	if err != nil {
		t.Fatalf("miniredis.RunTLS: %v", err)
	}
	t.Cleanup(mr.Close)
	if password != "" {
		mr.RequireAuth(password)
	}
	return mr
}

func TestRedisCacheTLSWithCAAndAuth(t *testing.T) {
	fix := newTestTLSFixtures(t, "redis.internal")
	mr := startTLSMiniredis(t, fix.serverTLS, "s3cr3t-pass")

	c, err := cache.NewRedis(config.CacheConfig{
		Addr:     mr.Addr(),
		Password: config.Secret("s3cr3t-pass"),
		TLS: config.CacheTLSConfig{
			Enabled:    true,
			ServerName: "redis.internal",
			CAFile:     fix.caFile,
		},
	})
	if err != nil {
		t.Fatalf("NewRedis: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ctx := context.Background()
	if err := c.Set(ctx, "tls-k", []byte("tls-v"), time.Minute); err != nil {
		t.Fatalf("Set over TLS: %v", err)
	}
	got, err := c.Get(ctx, "tls-k")
	if err != nil || string(got) != "tls-v" {
		t.Fatalf("Get over TLS = %q, %v", got, err)
	}
}

func TestRedisCacheRedissURL(t *testing.T) {
	fix := newTestTLSFixtures(t, "redis.internal")
	mr := startTLSMiniredis(t, fix.serverTLS, "url-pass")

	c, err := cache.NewRedis(config.CacheConfig{
		Addr: "rediss://:url-pass@" + mr.Addr() + "/2",
		TLS: config.CacheTLSConfig{
			ServerName: "redis.internal",
			CAFile:     fix.caFile,
		},
	})
	if err != nil {
		t.Fatalf("NewRedis rediss://: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ctx := context.Background()
	if err := c.Set(ctx, "db2-key", []byte("ok"), time.Minute); err != nil {
		t.Fatalf("Set via rediss://: %v", err)
	}
	if got, err := c.Get(ctx, "db2-key"); err != nil || string(got) != "ok" {
		t.Fatalf("Get via rediss:// = %q, %v", got, err)
	}
	if !mr.DB(2).Exists("db2-key") {
		t.Fatal("expected key to be stored in DB 2 from rediss:// URL path")
	}
}

func TestRedisCacheTLSFailures(t *testing.T) {
	fix := newTestTLSFixtures(t, "redis.internal")
	mr := startTLSMiniredis(t, fix.serverTLS, "")
	ctx := context.Background()

	t.Run("bad CA fails handshake", func(t *testing.T) {
		c, err := cache.NewRedis(config.CacheConfig{
			Addr: mr.Addr(),
			TLS: config.CacheTLSConfig{
				Enabled:    true,
				ServerName: "redis.internal",
				CAFile:     fix.badCAFile,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		if err := c.Set(ctx, "k", []byte("v"), time.Minute); !apperr.Is(err, apperr.CatUnavailable) {
			t.Fatalf("Set with bad CA err = %v, want Unavailable", err)
		}
	})

	t.Run("wrong server_name fails handshake", func(t *testing.T) {
		c, err := cache.NewRedis(config.CacheConfig{
			Addr: mr.Addr(),
			TLS: config.CacheTLSConfig{
				Enabled:    true,
				ServerName: "wrong.example",
				CAFile:     fix.caFile,
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Close() })
		if err := c.Set(ctx, "k", []byte("v"), time.Minute); !apperr.Is(err, apperr.CatUnavailable) {
			t.Fatalf("Set with wrong server_name err = %v, want Unavailable", err)
		}
	})
}

// TestRedisCacheTLSInsecureSkipVerifyWarns sets the process-global default
// logger; never run with t.Parallel().
func TestRedisCacheTLSInsecureSkipVerifyWarns(t *testing.T) {
	fix := newTestTLSFixtures(t, "redis.internal")
	mr := startTLSMiniredis(t, fix.serverTLS, "")

	var logBuf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	c, err := cache.NewRedis(config.CacheConfig{
		Addr: mr.Addr(),
		TLS: config.CacheTLSConfig{
			Enabled:            true,
			InsecureSkipVerify: true,
		},
	})
	if err != nil {
		t.Fatalf("NewRedis insecure_skip_verify: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	if !strings.Contains(logBuf.String(), "insecure_skip_verify") {
		t.Fatalf("expected warning log for insecure_skip_verify, got %q", logBuf.String())
	}
	if err := c.Set(context.Background(), "k", []byte("v"), time.Minute); err != nil {
		t.Fatalf("Set with insecure_skip_verify: %v", err)
	}
}

func TestRedisCachePlaintextUnchanged(t *testing.T) {
	mr := miniredis.RunT(t)
	ctx := context.Background()

	for _, addr := range []string{mr.Addr(), "redis://" + mr.Addr() + "/1"} {
		c, err := cache.NewRedis(config.CacheConfig{Addr: addr})
		if err != nil {
			t.Fatalf("NewRedis(%q): %v", addr, err)
		}
		if err := c.Set(ctx, "plain", []byte("ok"), time.Minute); err != nil {
			_ = c.Close()
			t.Fatalf("Set(%q): %v", addr, err)
		}
		got, err := c.Get(ctx, "plain")
		_ = c.Close()
		if err != nil || string(got) != "ok" {
			t.Fatalf("Get(%q) = %q, %v", addr, got, err)
		}
	}
}

func TestNewRedisValidationAndRedaction(t *testing.T) {
	badPEM := filepath.Join(t.TempDir(), "empty.pem")
	if err := os.WriteFile(badPEM, []byte("not a cert"), 0o600); err != nil {
		t.Fatal(err)
	}
	bigCA := filepath.Join(t.TempDir(), "oversized.pem")
	if err := os.WriteFile(bigCA, make([]byte, (1<<20)+64), 0o600); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name      string
		cfg       config.CacheConfig
		forbidStr string
	}{
		{
			name: "orphan tls options without enabled",
			cfg:  config.CacheConfig{Addr: "127.0.0.1:6379", TLS: config.CacheTLSConfig{CAFile: "/tmp/ca.pem"}},
		},
		{
			name: "plaintext scheme with tls.enabled",
			cfg:  config.CacheConfig{Addr: "redis://127.0.0.1:6379", TLS: config.CacheTLSConfig{Enabled: true}},
		},
		{
			name: "insecure_skip_verify combined with ca_file",
			cfg:  config.CacheConfig{Addr: "127.0.0.1:6379", TLS: config.CacheTLSConfig{Enabled: true, InsecureSkipVerify: true, CAFile: badPEM}},
		},
		{
			name: "insecure_skip_verify combined with server_name",
			cfg:  config.CacheConfig{Addr: "127.0.0.1:6379", TLS: config.CacheTLSConfig{Enabled: true, InsecureSkipVerify: true, ServerName: "redis.internal"}},
		},
		{
			name: "missing ca file",
			cfg:  config.CacheConfig{Addr: "127.0.0.1:6379", TLS: config.CacheTLSConfig{Enabled: true, CAFile: filepath.Join(t.TempDir(), "absent.pem")}},
		},
		{
			name: "oversized ca file",
			cfg:  config.CacheConfig{Addr: "127.0.0.1:6379", TLS: config.CacheTLSConfig{Enabled: true, CAFile: bigCA}},
		},
		{
			name: "invalid pem in ca file",
			cfg:  config.CacheConfig{Addr: "127.0.0.1:6379", TLS: config.CacheTLSConfig{Enabled: true, CAFile: badPEM}},
		},
		{
			name:      "malformed URL never leaks password",
			cfg:       config.CacheConfig{Addr: "rediss://:super-secret-pw@127.0.0.1:notaport"},
			forbidStr: "super-secret-pw",
		},
		{
			name:      "bare addr with userinfo rejected without leaking",
			cfg:       config.CacheConfig{Addr: "default:super-secret-pw@127.0.0.1:6379"},
			forbidStr: "super-secret-pw",
		},
		{
			name: "unsupported URL scheme",
			cfg:  config.CacheConfig{Addr: "http://127.0.0.1:6379"},
		},
		{
			name: "URL query parameters rejected",
			cfg:  config.CacheConfig{Addr: "redis://127.0.0.1:6379?tls=true"},
		},
		{
			name: "URL fragment rejected",
			cfg:  config.CacheConfig{Addr: "rediss://127.0.0.1:6379#frag"},
		},
		{
			name: "URL empty port rejected",
			cfg:  config.CacheConfig{Addr: "rediss://127.0.0.1:"},
		},
		{
			name: "URL out-of-range port rejected",
			cfg:  config.CacheConfig{Addr: "rediss://127.0.0.1:65536"},
		},
		{
			name: "URL non-default username rejected",
			cfg:  config.CacheConfig{Addr: "rediss://alice:pw@127.0.0.1:6379"},
		},
		{
			name: "URL overflowing db index rejected",
			cfg:  config.CacheConfig{Addr: "rediss://127.0.0.1:6379/99999999999"},
		},
		{
			name:      "conflicting password rejected",
			cfg:       config.CacheConfig{Addr: "rediss://:url-pw@127.0.0.1:6379", Password: config.Secret("cfg-pw")},
			forbidStr: "url-pw",
		},
		{
			name: "conflicting db index rejected",
			cfg:  config.CacheConfig{Addr: "rediss://127.0.0.1:6379/2", DB: 3},
		},
		{
			name: "negative db index",
			cfg:  config.CacheConfig{Addr: "127.0.0.1:6379", DB: -1},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := cache.NewRedis(tc.cfg)
			if err == nil || !apperr.Is(err, apperr.CatInvalidArgument) {
				t.Fatalf("NewRedis() err = %v, want InvalidArgument", err)
			}
			if tc.forbidStr != "" && strings.Contains(err.Error(), tc.forbidStr) {
				t.Fatalf("error leaked secret: %v", err)
			}
		})
	}
}

func TestRedisCacheTLSDefaultServerNameAndDefaultUser(t *testing.T) {
	fix := newTestTLSFixtures(t, "redis.internal")
	mr := startTLSMiniredis(t, fix.serverTLS, "url-pass")

	// Omit ServerName so it defaults to the host part of Addr (127.0.0.1, which
	// matches the test cert IP SAN), and use the default ACL username form.
	c, err := cache.NewRedis(config.CacheConfig{
		Addr: "rediss://default:url-pass@" + mr.Addr(),
		TLS:  config.CacheTLSConfig{CAFile: fix.caFile},
	})
	if err != nil {
		t.Fatalf("NewRedis default user + inferred ServerName: %v", err)
	}
	t.Cleanup(func() { _ = c.Close() })

	ctx := context.Background()
	if err := c.Set(ctx, "k", []byte("ok"), time.Minute); err != nil {
		t.Fatalf("Set: %v", err)
	}
	if got, err := c.Get(ctx, "k"); err != nil || string(got) != "ok" {
		t.Fatalf("Get = %q, %v", got, err)
	}
}
