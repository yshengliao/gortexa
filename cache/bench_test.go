package cache_test

import (
	"testing"

	"github.com/yshengliao/gortexa/cache"
	"github.com/yshengliao/gortexa/config"
)

func BenchmarkMemoryMixed(b *testing.B) {
	c, err := cache.NewInMemory(config.CacheConfig{})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = c.Close() })
	ctx := b.Context()
	value := make([]byte, 1024)
	if err := c.Set(ctx, "hot", value, 0); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for i := 0; pb.Next(); i++ {
			if i%10 == 0 {
				if err := c.Set(ctx, "hot", value, 0); err != nil {
					b.Error(err)
					return
				}
			} else if v, err := c.Get(ctx, "hot"); err != nil || len(v) != len(value) {
				b.Errorf("invalid read: %v", err)
				return
			}
		}
	})
}
