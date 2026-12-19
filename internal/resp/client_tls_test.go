package resp_test

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"math/big"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"

	"github.com/yshengliao/gortexa/internal/resp"
)

func TestClientTLSDialAndPool(t *testing.T) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "resp-test-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageCertSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}

	srvKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	srvTmpl := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "127.0.0.1"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
	}
	srvDER, err := x509.CreateCertificate(rand.Reader, srvTmpl, caCert, &srvKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}

	mr, err := miniredis.RunTLS(&tls.Config{
		MinVersion: tls.VersionTLS12,
		Certificates: []tls.Certificate{{
			Certificate: [][]byte{srvDER},
			PrivateKey:  srvKey,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(mr.Close)
	mr.RequireAuth("pw")

	pool := x509.NewCertPool()
	pool.AddCert(caCert)

	callerTLS := &tls.Config{
		MinVersion: tls.VersionTLS12,
		RootCAs:    pool,
	}
	c := resp.NewClient(resp.Options{
		Addr:      mr.Addr(),
		Password:  "pw",
		DB:        1,
		PoolSize:  1,
		TLSConfig: callerTLS,
	})
	t.Cleanup(func() { _ = c.Close() })

	// Mutating callerTLS or Options().TLSConfig must not mutate client's internal TLSConfig.
	callerTLS.InsecureSkipVerify = true
	gotOpts := c.Options()
	if gotOpts.TLSConfig == nil || gotOpts.TLSConfig.InsecureSkipVerify {
		t.Fatal("client TLSConfig shared with caller")
	}
	gotOpts.TLSConfig.InsecureSkipVerify = true
	if c.Options().TLSConfig.InsecureSkipVerify {
		t.Fatal("Options().TLSConfig shared with client internal state")
	}

	ctx := context.Background()
	if err := c.Set(ctx, "k", "v", 0); err != nil {
		t.Fatalf("TLS Set: %v", err)
	}
	got, err := c.Get(ctx, "k")
	if err != nil || got != "v" {
		t.Fatalf("TLS Get = %q, %v", got, err)
	}
	if conns := mr.TotalConnectionCount(); conns != 1 {
		t.Fatalf("TotalConnectionCount = %d, want 1 reused pooled TLS connection", conns)
	}
}

func TestClientTLSStalledHandshakeReleasesPoolSlot(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = lis.Close() })

	var accepted atomic.Int32
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	go func() {
		for {
			conn, err := lis.Accept()
			if err != nil {
				return
			}
			accepted.Add(1)
			go func(nc net.Conn) {
				<-done
				_ = nc.Close()
			}(conn)
		}
	}()

	c := resp.NewClient(resp.Options{
		Addr:        lis.Addr().String(),
		PoolSize:    1,
		DialTimeout: 50 * time.Millisecond,
		TLSConfig:   &tls.Config{MinVersion: tls.VersionTLS12},
	})
	t.Cleanup(func() { _ = c.Close() })

	// First dial times out during stalled TLS handshake and must release the pool token.
	if err := c.Ping(context.Background()); err == nil {
		t.Fatal("expected stalled TLS handshake to fail on DialTimeout")
	}

	// Second dial with ctx cancel must still be able to acquire the single pool slot.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	if err := c.Ping(ctx); err == nil {
		t.Fatal("expected stalled TLS handshake to fail on ctx deadline")
	}
	if accepted.Load() < 2 {
		t.Fatalf("accepted = %d, want at least 2 (pool slot must be released after failed TLS dial)", accepted.Load())
	}
}
