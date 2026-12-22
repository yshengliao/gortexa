package mq

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"sync"
	"time"

	"github.com/nats-io/nats.go"

	apperr "github.com/yshengliao/gortexa/apperr"
	"github.com/yshengliao/gortexa/config"
)

// natsConnectOptions are the connection options both NATS-family drivers pass
// to nats.Connect. The SDK defaults give up after 60 reconnect attempts
// (~120s) and then close the connection permanently, so a broker outage that
// outlasts a rolling upgrade or a node drain leaves the process alive but
// deaf: every Publish returns ErrConnectionClosed and every subscription is
// dead until a restart. Nothing in health/ probes mq, so that state is
// invisible — hence retry forever, and route the connection's lifecycle
// events (and the slow-consumer drops AsyncErrorCB carries, which the SDK
// default prints to stderr outside slog) through the process logger.
func natsConnectOptions() []nats.Option {
	return []nats.Option{
		nats.MaxReconnects(-1),
		nats.DisconnectErrHandler(func(_ *nats.Conn, err error) {
			// A deliberate Close disconnects with a nil error; only an
			// unexpected drop is worth a warning.
			if err != nil {
				slog.Default().Warn("mq: nats disconnected", "error", err)
			}
		}),
		nats.ReconnectHandler(func(nc *nats.Conn) {
			// Redacted: MQConfig.URL may embed credentials.
			slog.Default().Info("mq: nats reconnected", "url", nc.ConnectedUrlRedacted())
		}),
		nats.ClosedHandler(func(nc *nats.Conn) {
			// With MaxReconnects(-1) the connection only closes on a deliberate
			// Close or on a fatal error the SDK records as LastError.
			if err := nc.LastError(); err != nil {
				slog.Default().Warn("mq: nats connection closed", "error", err)
				return
			}
			slog.Default().Debug("mq: nats connection closed")
		}),
		nats.ErrorHandler(func(_ *nats.Conn, sub *nats.Subscription, err error) {
			subject := ""
			if sub != nil {
				subject = sub.Subject
			}
			slog.Default().Error("mq: nats async error", "subject", subject, "error", err)
		}),
	}
}

// sanitizeConnectErr keeps nats.Connect failures safe to log: a URL parse
// error embeds the raw URL — credentials included — verbatim in its message,
// which is exactly what MQConfig.URL's Secret type exists to keep out of
// logs. Parse errors are replaced wholesale; other dial errors carry no
// userinfo and pass through untouched.
func sanitizeConnectErr(err error) error {
	if _, ok := errors.AsType[*url.Error](err); ok {
		return errors.New("invalid server url (details redacted: the url may embed credentials)")
	}
	return err
}

type natsClient struct {
	conn    *nats.Conn
	groupID string
	mu      sync.Mutex
	// subs is keyed by subscription so an ended subscription can remove its own
	// entry, bounding the map to live subscriptions instead of growing forever.
	subs   map[*nats.Subscription]struct{}
	closed bool
	// done is closed once by Close so per-subscription watcher goroutines exit
	// even when the caller passed a non-cancellable context (e.g. Background).
	done chan struct{}
	// wg tracks watcher goroutines so Close returns only once they have all
	// exited — no goroutine outlives the client.
	wg sync.WaitGroup
	// hwg tracks in-flight handler invocations so Close's teardown waits for
	// them — shutdown never abandons a running handler. Add happens under mu
	// against the closed flag, so it can never race a Wait that started at zero.
	hwg sync.WaitGroup
}

// NewNATS connects to NATS and returns a publisher and subscriber sharing one
// connection. cfg.URL may be a comma-separated server list — nats.Connect
// accepts one natively, so it is passed through unparsed.
func NewNATS(cfg config.MQConfig) (Publisher, Subscriber, error) {
	url := cfg.URL.Reveal()
	if url == "" {
		url = nats.DefaultURL
	} else if err := validateServerList(url); err != nil {
		// nats.Connect would silently drop a blank list entry; fail loud instead.
		// The original string is still passed through, since nats.Connect parses
		// its own server list.
		return nil, nil, err
	}
	conn, err := nats.Connect(url, natsConnectOptions()...)
	if err != nil {
		return nil, nil, apperr.Wrap(apperr.CatUnavailable, "nats connect", sanitizeConnectErr(err))
	}
	c := &natsClient{
		conn:    conn,
		groupID: cfg.GroupID,
		subs:    make(map[*nats.Subscription]struct{}),
		done:    make(chan struct{}),
	}
	return c, c, nil
}

// natsWireMsg builds the wire message both NATS-family backends publish:
// Value as the payload, Key carried in the reserved header, caller headers
// copied verbatim.
func natsWireMsg(topic string, m Message) *nats.Msg {
	msg := &nats.Msg{Subject: topic, Data: m.Value, Header: nats.Header{}}
	if len(m.Key) > 0 {
		msg.Header.Set(reservedKeyHeader, string(m.Key))
	}
	for k, v := range m.Headers {
		msg.Header.Set(k, v)
	}
	return msg
}

// messageFromWire is the inverse mapping applied on delivery: the reserved
// header becomes Key again and everything else surfaces as a caller header.
func messageFromWire(data []byte, h nats.Header) Message {
	msg := Message{Value: data, Headers: map[string]string{}}
	for k, vs := range h {
		if len(vs) == 0 {
			continue
		}
		if k == reservedKeyHeader {
			msg.Key = []byte(vs[0])
			continue
		}
		msg.Headers[k] = vs[0]
	}
	return msg
}

func (c *natsClient) Publish(ctx context.Context, topic string, m Message) error {
	// A publish to a wildcard subject is never intended; it only happens when
	// the topic was built from untrusted input, and the broker would accept it.
	if err := ValidateLiteralTopic(topic); err != nil {
		return err
	}
	if err := checkReservedHeaders(m.Headers); err != nil {
		return err
	}
	msg := natsWireMsg(topic, m)
	if err := ctx.Err(); err != nil {
		return natsError("nats publish", err)
	}
	if err := c.conn.PublishMsg(msg); err != nil {
		return apperr.Wrap(apperr.CatUnavailable, "nats publish", err)
	}
	// Once queued, a failed flush cannot establish whether delivery occurred.
	return c.flush(ctx)
}

func natsError(op string, err error) error {
	switch {
	case errors.Is(err, context.Canceled):
		return apperr.Wrap(apperr.CatCanceled, op, err)
	case errors.Is(err, context.DeadlineExceeded):
		return apperr.Wrap(apperr.CatDeadlineExceeded, op, err)
	default:
		return apperr.Wrap(apperr.CatUnavailable, op, err)
	}
}

// FlushWithContext requires a deadline. Preserve Flush's 10s default while
// still letting cancellation interrupt the wait for the broker's PONG.
func (c *natsClient) flush(ctx context.Context) error {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
	}
	if err := c.conn.FlushWithContext(ctx); err != nil {
		return natsError("nats flush", err)
	}
	return nil
}

func (c *natsClient) Subscribe(ctx context.Context, topic string, h Handler) error {
	if err := validateTopic(topic); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return natsError("nats subscribe", err)
	}
	cb := func(m *nats.Msg) {
		c.mu.Lock()
		if c.closed {
			// Racing Close: the client is gone, drop the delivery rather than run
			// a handler the teardown can no longer wait for.
			c.mu.Unlock()
			return
		}
		c.hwg.Add(1)
		c.mu.Unlock()
		defer c.hwg.Done()
		_ = safeInvoke(ctx, m.Subject, h, messageFromWire(m.Data, m.Header))
	}
	var sub *nats.Subscription
	var err error
	if c.groupID == "" {
		sub, err = c.conn.Subscribe(topic, cb)
	} else {
		// Load-balance: subscriptions sharing the queue group split the stream.
		sub, err = c.conn.QueueSubscribe(topic, c.groupID, cb)
	}
	if err != nil {
		return apperr.Wrap(apperr.CatUnavailable, "nats subscribe", err)
	}
	if err := c.flush(ctx); err != nil {
		_ = sub.Unsubscribe()
		return err
	}
	c.mu.Lock()
	if c.closed {
		// Lost the race with Close: unsubscribe the reader we just created rather
		// than leaking it (Close already swept the map).
		c.mu.Unlock()
		_ = sub.Unsubscribe()
		return apperr.New(apperr.CatUnavailable, "mq: subscriber closed")
	}
	c.subs[sub] = struct{}{}
	c.wg.Add(1)
	c.mu.Unlock()

	// Stop delivery when the caller's context is cancelled OR the client is
	// closed. Selecting on c.done as well means a caller that passed a
	// non-cancellable context (e.g. Background) does not leak this goroutine
	// past Close.
	go func() {
		defer c.wg.Done()
		select {
		case <-ctx.Done():
		case <-c.done:
		}
		_ = sub.Unsubscribe()
		c.mu.Lock()
		delete(c.subs, sub)
		c.mu.Unlock()
	}()
	return nil
}

func (c *natsClient) Close(ctx context.Context) error {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	c.closed = true
	close(c.done) // wake every per-subscription watcher goroutine
	for s := range c.subs {
		_ = s.Unsubscribe()
	}
	c.subs = nil
	c.mu.Unlock()
	return closeWithin(ctx, func() error {
		c.wg.Wait()  // no watcher goroutine outlives the teardown
		c.hwg.Wait() // nor does an in-flight handler invocation
		// The connection closes last, matching the jetstream driver: hwg exists
		// so shutdown never abandons a running handler, and yanking the
		// connection out from under that handler abandons it just as surely —
		// its follow-up Publish would fail with ErrConnectionClosed, and on
		// this at-most-once driver the emission is simply lost. A handler
		// blocked in a NATS call is then bounded by closeWithin's ctx budget.
		c.conn.Close()
		return nil
	})
}
