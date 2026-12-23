//go:build integration

package mq_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	natsserver "github.com/nats-io/nats-server/v2/test"
	"go.uber.org/goleak"

	apperr "github.com/yshengliao/gortexa/apperr"
	"github.com/yshengliao/gortexa/config"
	"github.com/yshengliao/gortexa/mq"
)

// natsURL resolves the NATS server for the integration tests. If NATS_URL is set
// (e.g. a docker-compose broker) it is used as-is and a connection failure fails
// the test; otherwise an embedded nats-server (the real server library, run
// in-process) is started and torn down with the test, so the default suite needs
// no external broker.
func natsURL(t *testing.T) string {
	t.Helper()
	if u := os.Getenv("NATS_URL"); u != "" {
		return u
	}
	srv := natsserver.RunRandClientPortServer()
	t.Cleanup(srv.Shutdown)
	return srv.ClientURL()
}

func TestNATSRejectsDoneContextBeforeSend(t *testing.T) {
	pub, sub, err := mq.NewNATS(config.MQConfig{URL: config.Secret(natsURL(t))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pub.Close(context.Background()) })

	const topic = "test.cancelled"
	got := make(chan string, 3)
	if err := sub.Subscribe(t.Context(), topic, func(_ context.Context, m mq.Message) error {
		got <- string(m.Value)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	expired, stop := context.WithTimeout(t.Context(), -time.Second)
	defer stop()
	for _, tc := range []struct {
		ctx context.Context
		cat apperr.Category
	}{
		{cancelled, apperr.CatCanceled},
		{expired, apperr.CatDeadlineExceeded},
	} {
		err := pub.Publish(tc.ctx, topic, mq.Message{Value: []byte("unexpected")})
		if !errors.Is(err, tc.ctx.Err()) || !apperr.Is(err, tc.cat) {
			t.Errorf("Publish: got %v, want %s wrapping %v", err, tc.cat, tc.ctx.Err())
		}
		err = sub.Subscribe(tc.ctx, "test.unused", func(context.Context, mq.Message) error { return nil })
		if !errors.Is(err, tc.ctx.Err()) || !apperr.Is(err, tc.cat) {
			t.Errorf("Subscribe: got %v, want %s wrapping %v", err, tc.cat, tc.ctx.Err())
		}
	}
	// Delivery is ordered on this subscription. A sentinel avoids a sleep to
	// prove that neither earlier publish was queued, even on a flush error.
	if err := pub.Publish(t.Context(), topic, mq.Message{Value: []byte("sentinel")}); err != nil {
		t.Fatal(err)
	}
	select {
	case msg := <-got:
		if msg != "sentinel" {
			t.Fatalf("received %q before sentinel", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("missing sentinel")
	}
}

func TestNATSPubSub(t *testing.T) {
	pub, sub, err := mq.NewNATS(config.MQConfig{URL: config.Secret(natsURL(t))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pub.Close(context.Background()) })

	ctx := context.Background()
	got := make(chan mq.Message, 1)
	if err := sub.Subscribe(ctx, "events", func(_ context.Context, m mq.Message) error {
		got <- m
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	want := mq.Message{Key: []byte("k1"), Value: []byte("hello"), Headers: map[string]string{"trace": "abc"}}
	if err := pub.Publish(ctx, "events", want); err != nil {
		t.Fatal(err)
	}

	select {
	case m := <-got:
		if string(m.Value) != "hello" || string(m.Key) != "k1" || m.Headers["trace"] != "abc" {
			t.Fatalf("received %+v", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for message")
	}
}

// TestNATSFanOut pins the cross-backend default (GroupID empty): every
// subscription receives every message.
func TestNATSFanOut(t *testing.T) {
	pub, sub, err := mq.NewNATS(config.MQConfig{URL: config.Secret(natsURL(t))})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pub.Close(context.Background()) })

	ctx := context.Background()
	got1 := make(chan mq.Message, 1)
	got2 := make(chan mq.Message, 1)
	for _, ch := range []chan mq.Message{got1, got2} {
		ch := ch
		if err := sub.Subscribe(ctx, "events", func(_ context.Context, m mq.Message) error {
			ch <- m
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	if err := pub.Publish(ctx, "events", mq.Message{Value: []byte("hello")}); err != nil {
		t.Fatal(err)
	}

	for i, ch := range []chan mq.Message{got1, got2} {
		select {
		case m := <-ch:
			if string(m.Value) != "hello" {
				t.Fatalf("subscriber %d received %+v", i+1, m)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("subscriber %d never received the fan-out message", i+1)
		}
	}
}

// TestNATSQueueGroupLoadBalance pins the non-empty GroupID semantics: the two
// subscriptions share a queue group, so each message is delivered to exactly
// one of them — no loss, no duplication.
func TestNATSQueueGroupLoadBalance(t *testing.T) {
	pub, sub, err := mq.NewNATS(config.MQConfig{URL: config.Secret(natsURL(t)), GroupID: "workers"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pub.Close(context.Background()) })

	ctx := context.Background()
	const n = 8
	got := make(chan string, 2*n)
	for i := 0; i < 2; i++ {
		if err := sub.Subscribe(ctx, "jobs", func(_ context.Context, m mq.Message) error {
			got <- string(m.Value)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}

	for i := 0; i < n; i++ {
		if err := pub.Publish(ctx, "jobs", mq.Message{Value: []byte(fmt.Sprintf("job-%d", i))}); err != nil {
			t.Fatal(err)
		}
	}

	seen := map[string]int{}
	for len(seen) < n {
		select {
		case v := <-got:
			seen[v]++
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out: received %d/%d distinct messages", len(seen), n)
		}
	}
	// A duplicate would mean both queue-group members got the same message —
	// exactly the load-balance guarantee this test pins down.
	select {
	case v := <-got:
		t.Fatalf("message %q delivered more than once within the queue group", v)
	case <-time.After(500 * time.Millisecond):
	}
	for v, count := range seen {
		if count != 1 {
			t.Fatalf("message %q delivered %d times", v, count)
		}
	}
}

// TestNATSCloseWaitsForInflightHandler pins Close-vs-handler ordering: a
// handler that is already running when Close is called must finish before
// Close returns (given an unexpired ctx), so shutdown never abandons work
// silently.
func TestNATSCloseWaitsForInflightHandler(t *testing.T) {
	pub, sub, err := mq.NewNATS(config.MQConfig{URL: config.Secret(natsURL(t))})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	entered := make(chan struct{})
	release := make(chan struct{})
	if err := sub.Subscribe(ctx, "events", func(context.Context, mq.Message) error {
		close(entered)
		<-release
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := pub.Publish(ctx, "events", mq.Message{Value: []byte("x")}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("handler never invoked")
	}

	closed := make(chan error, 1)
	go func() { closed <- pub.Close(context.Background()) }()
	select {
	case err := <-closed:
		close(release)
		t.Fatalf("Close returned while a handler was still in flight: %v", err)
	case <-time.After(300 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-closed:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close never returned after the handler finished")
	}
}

// TestNATSCloseEdgeCases pins the Close contract at its edges against a live
// client: a Close whose ctx is already cancelled returns the wrapped ctx error
// promptly (the parked teardown is abandoned to the background, not waited
// for), and a second Close is a nil no-op.
func TestNATSCloseEdgeCases(t *testing.T) {
	pub, sub, err := mq.NewNATS(config.MQConfig{URL: config.Secret(natsURL(t))})
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	entered := make(chan struct{})
	release := make(chan struct{})
	if err := sub.Subscribe(ctx, "events", func(context.Context, mq.Message) error {
		close(entered)
		<-release
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := pub.Publish(ctx, "events", mq.Message{Value: []byte("x")}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("handler never invoked")
	}

	// The blocked handler parks the teardown (Close waits on in-flight
	// handlers), so an already-cancelled ctx must take the escape hatch.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan error, 1)
	go func() { done <- pub.Close(cancelled) }()
	select {
	case err := <-done:
		if !apperr.Is(err, apperr.CatCanceled) {
			t.Fatalf("Close with cancelled ctx = %v, want CatCanceled", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not honour the cancelled ctx as an escape hatch")
	}

	// The client is now marked closed: a second Close is nil, immediately —
	// even while the abandoned teardown is still parked in the background.
	if err := pub.Close(context.Background()); err != nil {
		t.Fatalf("second Close = %v, want nil", err)
	}

	// Unblock the handler so the background teardown can drain before the
	// embedded server shuts down.
	close(release)
}

// TestNATSSubscribeNoGoroutineLeakAfterClose pins the fix for the per-Subscribe
// watcher leak: subscribing with a non-cancellable context (Background) and then
// closing the client must not leave a goroutine parked on ctx.Done() forever.
// Two independent guards catch a regression: Close blocks on wg.Wait(), so
// dropping the c.done case from the watcher's select would hang here; and goleak
// (baselined after connect via IgnoreCurrent) flags any surviving watcher.
func TestNATSSubscribeNoGoroutineLeakAfterClose(t *testing.T) {
	pub, sub, err := mq.NewNATS(config.MQConfig{URL: config.Secret(natsURL(t))})
	if err != nil {
		t.Fatal(err)
	}

	// Baseline once the connection's own goroutines exist, so only leaked
	// per-subscription watchers can trip VerifyNone.
	opts := []goleak.Option{goleak.IgnoreCurrent()}

	for i := 0; i < 16; i++ {
		if err := sub.Subscribe(context.Background(), "events", func(context.Context, mq.Message) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}

	done := make(chan error, 1)
	go func() { done <- pub.Close(context.Background()) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Close: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Close hung: a watcher goroutine never exited (missing c.done select case?)")
	}

	goleak.VerifyNone(t, opts...)
}
