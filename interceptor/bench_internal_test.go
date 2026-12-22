package interceptor

import (
	"context"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"

	"github.com/yshengliao/gortexa/auth"
)

type benchAddr string

func (b benchAddr) Network() string { return "tcp" }
func (b benchAddr) String() string  { return string(b) }

func benchPeer(ip string) context.Context {
	return peer.NewContext(context.Background(), &peer.Peer{Addr: benchAddr(ip + ":1")})
}

// Single-peer hot path: one shard, one bucket.
func BenchmarkRateLimiterAllow(b *testing.B) {
	l := NewRateLimiter(RateLimitConfig{RPS: 1e9, Burst: 1e9, TTL: time.Hour})
	ctx := benchPeer("10.0.0.1")
	b.ReportAllocs()
	for b.Loop() {
		l.allow(ctx)
	}
}

// Include address formatting for native gRPC and unrelated metadata for the
// gateway. The preformatted benchAddr above measures neither cost.
func BenchmarkRateLimiterTransport(b *testing.B) {
	for _, tc := range []struct {
		name string
		addr net.Addr
	}{
		{"TCP4", &net.TCPAddr{IP: net.IPv4(192, 0, 2, 7), Port: 12345}},
		{"TCP6", &net.TCPAddr{IP: net.ParseIP("2001:db8::7"), Port: 12345}},
		{"Gateway", rlLoopbackAddr{}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			l := NewRateLimiter(RateLimitConfig{RPS: 1e9, Burst: 1e9, TTL: time.Hour})
			ctx := peer.NewContext(b.Context(), &peer.Peer{Addr: tc.addr})
			ctx = metadata.NewIncomingContext(ctx, metadata.Pairs(
				PeerIPMetaKey, "192.0.2.8", "authorization", "Bearer synthetic",
				"user-agent", "bench", "traceparent", "synthetic", "content-type", "application/grpc"))
			b.ReportAllocs()
			for b.Loop() {
				if !l.allow(ctx) {
					b.Fatal("unexpected rejection")
				}
			}
		})
	}
}

// Contended path: each goroutine uses a distinct peer key, so sharding should
// spread the lock across shards instead of one global mutex.
func BenchmarkRateLimiterAllowParallel(b *testing.B) {
	l := NewRateLimiter(RateLimitConfig{RPS: 1e9, Burst: 1e9, TTL: time.Hour})
	var ctr atomic.Int64
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		id := ctr.Add(1)
		ctx := benchPeer(fmt.Sprintf("10.%d.%d.%d", id/65536, (id/256)%256, id%256))
		for pb.Next() {
			l.allow(ctx)
		}
	})
}

// Chain overhead per unary RPC with the auth stage short-circuited by AuthSkip.
// This is the reflection and health path, not the cost of a normal request: the
// stage returns before any HS256 verification, metadata lookup or JWT parse.
// For the number that describes an authenticated call, see
// BenchmarkChainUnaryJWT.
func BenchmarkChainUnaryAuthSkipped(b *testing.B) {
	set, err := NewSet(Config{
		Verifier: auth.MustNewVerifier(make([]byte, 32), "bench"),
		AuthSkip: func(string) bool { return true },
	})
	if err != nil {
		b.Fatal(err)
	}
	chain := set.ChainUnary()
	info := &grpc.UnaryServerInfo{FullMethod: "/svc/M"}
	handler := func(context.Context, any) (any, error) { return "ok", nil }
	ctx := context.Background()
	b.ReportAllocs()
	for b.Loop() {
		_, _ = chain(ctx, nil, info, handler)
	}
}

// Chain overhead per unary RPC for an authenticated caller: all eight stages
// run, including the per-RPC HS256 verification every real request pays. This
// is the figure a capacity plan needs; the AuthSkipped variant above understates
// it, and the README used to publish that variant as the eight-stage cost.
func BenchmarkChainUnaryJWT(b *testing.B) {
	secret := make([]byte, 32)
	v := auth.MustNewVerifier(secret, "bench")
	set, err := NewSet(Config{Verifier: v})
	if err != nil {
		b.Fatal(err)
	}
	tok, err := v.Sign("bench-subject", nil, time.Hour)
	if err != nil {
		b.Fatal(err)
	}
	chain := set.ChainUnary()
	info := &grpc.UnaryServerInfo{FullMethod: "/svc/M"}
	handler := func(context.Context, any) (any, error) { return "ok", nil }
	ctx := metadata.NewIncomingContext(context.Background(),
		metadata.Pairs(auth.MetadataKey, "Bearer "+tok))
	b.ReportAllocs()
	for b.Loop() {
		_, _ = chain(ctx, nil, info, handler)
	}
}
