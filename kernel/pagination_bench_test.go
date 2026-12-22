package kernel

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"

	"github.com/yshengliao/gortexa/auth"
	"github.com/yshengliao/gortexa/config"
	resourcev1 "github.com/yshengliao/gortexa/gen/resource/v1"
	"github.com/yshengliao/gortexa/interceptor"
	"github.com/yshengliao/gortexa/internal/logic"
	"github.com/yshengliao/gortexa/testutil"
)

// BenchmarkGRPCListPage measures a real h2c round trip through the JWT chain.
// Use -cpu=2 for four concurrent callers sharing one warmed gRPC connection.
// The client and server share the CPU budget. No external service is involved.
func BenchmarkGRPCListPage(b *testing.B) {
	v := auth.MustNewVerifier(testutil.DefaultSecret, "bench")
	token, err := v.Sign("reader", nil, time.Hour)
	if err != nil {
		b.Fatal(err)
	}
	set, err := interceptor.NewSet(interceptor.Config{Logger: quiet(), Verifier: v})
	if err != nil {
		b.Fatal(err)
	}
	cfg := &config.Config{Server: config.ServerConfig{ShutdownTimeout: 2 * time.Second}}
	app, err := New(WithConfig(cfg), WithLogger(quiet()), WithInterceptors(set))
	if err != nil {
		b.Fatal(err)
	}
	svc := logic.NewResourceService()
	resourcev1.RegisterResourceServiceServer(app.GRPCServer(), svc)
	for range 10000 {
		_, err := svc.CreateResource(b.Context(), &resourcev1.CreateResourceRequest{Resource: &resourcev1.Resource{Name: "item", Owner: "test"}})
		if err != nil {
			b.Fatal(err)
		}
	}
	ln, err := listenTCP(b.Context(), "127.0.0.1:0")
	if err != nil {
		b.Fatal(err)
	}
	ctx, stop := context.WithCancel(b.Context())
	done := make(chan error, 1)
	go func() { done <- app.serve(ctx, ln) }()
	b.Cleanup(func() {
		stop()
		if err := <-done; err != nil {
			b.Error(err)
		}
	})
	conn, err := grpc.NewClient("passthrough:///"+ln.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = conn.Close() })
	client := resourcev1.NewResourceServiceClient(conn)
	rpcCtx := metadata.NewOutgoingContext(ctx, metadata.Pairs(auth.MetadataKey, "Bearer "+token))
	req := &resourcev1.ListResourcesRequest{PageSize: 50}
	call := func() bool {
		callCtx, cancel := context.WithTimeout(rpcCtx, 5*time.Second)
		defer cancel()
		page, err := client.ListResources(callCtx, req)
		if err != nil || len(page.GetResources()) != 50 || page.GetNextPageToken() == "" {
			b.Errorf("unexpected page: %v", err)
			return false
		}
		return true
	}
	if !call() {
		return
	}
	// Bound sample storage even when an operator selects a long benchtime.
	times := make([]time.Duration, min(b.N, 65536))
	var samples atomic.Uint64
	b.SetParallelism(2)
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			start := time.Now()
			if !call() {
				return
			}
			elapsed := time.Since(start)
			if i := samples.Add(1) - 1; i < uint64(len(times)) {
				times[i] = elapsed
			}
		}
	})
	b.StopTimer()
	if b.Failed() {
		return
	}
	slices.Sort(times)
	b.ReportMetric(float64(b.N)/b.Elapsed().Seconds(), "req/s")
	if len(times) >= 100 {
		b.ReportMetric(float64(times[(len(times)*95-1)/100])/1e3, "p95-us")
		b.ReportMetric(float64(times[(len(times)*99-1)/100])/1e3, "p99-us")
	}
}
