package health_test

import (
	"context"
	"errors"
	"testing"

	"github.com/yshengliao/gortexa/health"
)

func TestPing(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	check := health.Ping(func(got context.Context) error {
		calls++
		if got != ctx {
			t.Error("lost probe context")
		}
		return nil
	})
	if check(ctx) != health.Healthy || health.Ping(nil)(ctx) != health.Unhealthy ||
		health.Ping(func(context.Context) error { return errors.New("offline") })(ctx) != health.Unhealthy {
		t.Fatal("wrong ping state")
	}
	cancel()
	if check(ctx) != health.Unhealthy || calls != 1 {
		t.Fatal("cancelled probe ran")
	}
}
