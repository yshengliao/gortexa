package cache

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"math"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	apperr "github.com/yshengliao/gortexa/apperr"
	"github.com/yshengliao/gortexa/config"
	"github.com/yshengliao/gortexa/internal/resp"
)

const maxCAFileBytes = 1 << 20 // 1 MiB

type redisCache struct {
	client *resp.Client
}

// NewRedis builds a Redis-backed cache from config, using the in-tree RESP
// client. It reads a configured CA file at setup and dials on first use.
func NewRedis(cfg config.CacheConfig) (Cache, error) {
	if cfg.PoolSize < 0 {
		return nil, apperr.New(apperr.CatInvalidArgument, "cache.pool_size must not be negative")
	}
	if cfg.DB < 0 {
		return nil, apperr.New(apperr.CatInvalidArgument, "cache.db must not be negative")
	}
	hostPort, urlPass, urlDB, hasURLDB, schemeTLS, schemePlain, err := parseRedisAddr(cfg.Addr)
	if err != nil {
		return nil, err
	}
	tlsConfig, err := buildRedisTLSConfig(hostPort, cfg.TLS, schemeTLS, schemePlain)
	if err != nil {
		return nil, err
	}
	password := cfg.Password.Reveal()
	if password != "" && urlPass != "" && password != urlPass {
		return nil, apperr.New(apperr.CatInvalidArgument, "cache.password conflicts with password in cache.addr")
	}
	if password == "" {
		password = urlPass
	}
	if cfg.DB != 0 && hasURLDB && cfg.DB != urlDB {
		return nil, apperr.New(apperr.CatInvalidArgument, "cache.db conflicts with database index in cache.addr")
	}
	db := cfg.DB
	if db == 0 && hasURLDB {
		db = urlDB
	}
	// A zero timeout/pool value is passed through as-is: resp.NewClient reads
	// zero as "use my default", so unset config preserves default behaviour while
	// a set value tunes fail-fast/pool sizing.
	client := resp.NewClient(resp.Options{
		Addr:         hostPort,
		Password:     password,
		DB:           db,
		PoolSize:     cfg.PoolSize,
		DialTimeout:  cfg.DialTimeout,
		ReadTimeout:  cfg.ReadTimeout,
		WriteTimeout: cfg.WriteTimeout,
		TLSConfig:    tlsConfig,
	})
	return &redisCache{client: client}, nil
}

func parseRedisAddr(raw string) (hostPort, urlPass string, urlDB int, hasURLDB, schemeTLS, schemePlain bool, err error) {
	addr := strings.TrimSpace(raw)
	if !strings.Contains(addr, "://") {
		if strings.Contains(addr, "@") {
			return "", "", 0, false, false, false, apperr.New(apperr.CatInvalidArgument, "cache.addr must use redis:// or rediss:// scheme when embedding auth")
		}
		return addr, "", 0, false, false, false, nil
	}
	// Never return or wrap url.Parse's raw error: *url.Error echoes the URL string
	// and would leak any embedded password.
	u, parseErr := url.Parse(addr)
	if parseErr != nil {
		return "", "", 0, false, false, false, apperr.New(apperr.CatInvalidArgument, "cache.addr is not a valid redis URL")
	}
	switch strings.ToLower(u.Scheme) {
	case "redis":
		schemePlain = true
	case "rediss":
		schemeTLS = true
	default:
		return "", "", 0, false, false, false, apperr.New(apperr.CatInvalidArgument, "cache.addr URL scheme must be redis or rediss")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return "", "", 0, false, false, false, apperr.New(apperr.CatInvalidArgument, "cache.addr URL query parameters and fragments are not supported")
	}
	host := u.Hostname()
	if host == "" {
		return "", "", 0, false, false, false, apperr.New(apperr.CatInvalidArgument, "cache.addr URL must include a host")
	}
	port := u.Port()
	if port == "" {
		// Reject explicit empty port like "redis://host:" instead of defaulting.
		if _, _, splitErr := net.SplitHostPort(u.Host); splitErr == nil {
			return "", "", 0, false, false, false, apperr.New(apperr.CatInvalidArgument, "cache.addr URL port must not be empty")
		}
		port = "6379"
	} else {
		p, pErr := strconv.Atoi(port)
		if pErr != nil || p < 1 || p > 65535 {
			return "", "", 0, false, false, false, apperr.New(apperr.CatInvalidArgument, "cache.addr URL port must be between 1 and 65535")
		}
	}
	hostPort = net.JoinHostPort(host, port)
	if u.User != nil {
		if user := u.User.Username(); user != "" && user != "default" {
			return "", "", 0, false, false, false, apperr.New(apperr.CatInvalidArgument, "cache.addr URL username is not supported; use password auth")
		}
		if p, ok := u.User.Password(); ok {
			urlPass = p
		}
	}
	if dbSeg := strings.TrimPrefix(u.Path, "/"); dbSeg != "" {
		n, convErr := strconv.ParseInt(dbSeg, 10, 64)
		if convErr != nil || n < 0 || n > math.MaxInt32 {
			return "", "", 0, false, false, false, apperr.New(apperr.CatInvalidArgument, "cache.addr URL database index must be a non-negative 32-bit integer")
		}
		urlDB = int(n)
		hasURLDB = true
	}
	return hostPort, urlPass, urlDB, hasURLDB, schemeTLS, schemePlain, nil
}

func buildRedisTLSConfig(hostPort string, tlsCfg config.CacheTLSConfig, schemeTLS, schemePlain bool) (*tls.Config, error) {
	if schemePlain && tlsCfg.Enabled {
		return nil, apperr.New(apperr.CatInvalidArgument, "cache.addr uses plaintext redis:// scheme while cache.tls.enabled is true")
	}
	serverName := strings.TrimSpace(tlsCfg.ServerName)
	caFile := strings.TrimSpace(tlsCfg.CAFile)
	useTLS := tlsCfg.Enabled || schemeTLS
	if !useTLS {
		if serverName != "" || caFile != "" || tlsCfg.InsecureSkipVerify {
			return nil, apperr.New(apperr.CatInvalidArgument, "cache.tls options require cache.tls.enabled or a rediss:// addr")
		}
		return nil, nil
	}
	if tlsCfg.InsecureSkipVerify && (serverName != "" || caFile != "") {
		return nil, apperr.New(apperr.CatInvalidArgument, "cache.tls.insecure_skip_verify cannot be combined with server_name or ca_file")
	}
	if serverName == "" {
		if host, _, err := net.SplitHostPort(hostPort); err == nil {
			serverName = host
		} else {
			serverName = hostPort
		}
	}
	tc := &tls.Config{
		MinVersion:         tls.VersionTLS12,
		ServerName:         serverName,
		InsecureSkipVerify: tlsCfg.InsecureSkipVerify,
	}
	if caFile != "" {
		pemBytes, err := readCAFileBounded(caFile)
		if err != nil {
			return nil, err
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(pemBytes) {
			return nil, apperr.New(apperr.CatInvalidArgument, "cache.tls.ca_file contains no valid certificates")
		}
		tc.RootCAs = pool
	}
	if tlsCfg.InsecureSkipVerify {
		slog.Default().Warn("cache: redis TLS certificate verification is disabled (insecure_skip_verify=true); do not use in production",
			"server_name", serverName)
	}
	return tc, nil
}

func readCAFileBounded(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, apperr.New(apperr.CatInvalidArgument, "cache.tls.ca_file could not be read")
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, apperr.New(apperr.CatInvalidArgument, "cache.tls.ca_file must be a regular file")
	}
	pemBytes, err := io.ReadAll(io.LimitReader(f, maxCAFileBytes+1))
	if err != nil {
		return nil, apperr.New(apperr.CatInvalidArgument, "cache.tls.ca_file could not be read")
	}
	if len(pemBytes) > maxCAFileBytes {
		return nil, apperr.New(apperr.CatInvalidArgument, "cache.tls.ca_file exceeds maximum size")
	}
	return pemBytes, nil
}

func (r *redisCache) Get(ctx context.Context, key string) ([]byte, error) {
	s, err := r.client.Get(ctx, key)
	if errors.Is(err, resp.ErrNil) {
		return nil, ErrCacheMiss
	}
	if err != nil {
		return nil, apperr.Wrap(apperr.CatUnavailable, "cache get", err)
	}
	return []byte(s), nil
}

func (r *redisCache) Set(ctx context.Context, key string, val []byte, ttl time.Duration) error {
	if err := r.client.Set(ctx, key, string(val), ttl); err != nil {
		if errors.Is(err, resp.ErrNegativeTTL) {
			return apperr.New(apperr.CatInvalidArgument, "cache: negative ttl")
		}
		return apperr.Wrap(apperr.CatUnavailable, "cache set", err)
	}
	return nil
}

func (r *redisCache) Del(ctx context.Context, key string) error {
	if err := r.client.Del(ctx, key); err != nil {
		return apperr.Wrap(apperr.CatUnavailable, "cache del", err)
	}
	return nil
}

func (r *redisCache) Close() error { return r.client.Close() }
