package kernel_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/yshengliao/gortexa/kernel"
)

func TestResourceOwnershipAndOrder(t *testing.T) {
	var order []string
	failure := errors.New("writer close failed")
	record := func(name string, err error) func(context.Context) error {
		return func(ctx context.Context) error {
			if !errors.Is(ctx.Err(), context.Canceled) {
				t.Errorf("%s lost cancellation", name)
			}
			order = append(order, name)
			return err
		}
	}
	reader := kernel.WithResource(record("reader", nil))
	if _, err := kernel.New(kernel.WithoutInterceptors(), reader, kernel.WithResource(nil)); err == nil || len(order) != 0 {
		t.Fatal("invalid closer accepted or resource consumed on failed construction")
	}
	app, err := kernel.New(kernel.WithoutInterceptors(), kernel.WithShutdownHook(record("metrics", nil)), reader,
		kernel.WithResource(record("writer", failure)), kernel.WithShutdownHook(record("logs", errors.New("logs"))))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	for range 2 {
		if err := app.Shutdown(ctx); !errors.Is(err, failure) {
			t.Fatalf("first error = %v", err)
		}
	}
	if !slices.Equal(order, []string{"writer", "reader", "metrics", "logs"}) {
		t.Fatalf("close order %v", order)
	}
}

func TestRejectNilHookBeforeOwnership(t *testing.T) {
	called := false
	app, err := kernel.New(kernel.WithoutInterceptors(), kernel.WithResource(func(context.Context) error { called = true; return nil }), kernel.WithShutdownHook(nil))
	if err == nil || app != nil || called {
		t.Fatal("nil shutdown hook accepted or resource consumed")
	}
}
