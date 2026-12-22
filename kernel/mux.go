package kernel

import (
	"encoding/binary"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// firstMessageTimeout maps the config value to the deadline the gRPC branch
// arms: zero means the default, negative disables.
func firstMessageTimeout(d time.Duration) time.Duration {
	switch {
	case d == 0:
		return defaultGRPCFirstMessageTimeout
	case d < 0:
		return 0
	default:
		return d
	}
}

// withFirstMessageDeadline arms a read deadline on an external gRPC stream
// until grpc-go reads the complete first message (prefix and wire payload).
//
// grpc-go's ServeHTTP mode reads the request message before the interceptor
// chain runs, so a client that sends HEADERS and then nothing holds a handler
// goroutine (and an http2 stream) that load shedding, rate limiting and auth
// never see. The h2c server runs with ReadTimeout disabled (it would reset
// long-lived streams) and IdleTimeout only fires on a connection with no
// streams, so nothing else ends such a stream. When the deadline expires the
// http2 layer resets the stream; the body read fails and grpc-go tears the
// stream down. d <= 0 returns next unchanged.
func withFirstMessageDeadline(next http.Handler, d time.Duration) http.Handler {
	if d <= 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rc := http.NewResponseController(w)
		if err := rc.SetReadDeadline(time.Now().Add(d)); err != nil {
			// A writer without deadline support (a test recorder, a wrapper
			// that hides it): nothing to clear later either.
			next.ServeHTTP(w, r)
			return
		}
		body := &firstMessageBody{ReadCloser: r.Body, clear: func() { _ = rc.SetReadDeadline(time.Time{}) }}
		r.Body = body
		// Clear on exit too: a handler that returns without reading (an
		// unknown method, a rejected content-type) must not leave the timer
		// armed against a stream the http2 layer is already closing.
		defer body.clearOnce()
		next.ServeHTTP(w, r)
	})
}

// firstMessageBody tracks the first gRPC envelope across arbitrary reads.
// Only grpc-go's reader touches the counters. Handler exit can race with
// that reader, so both paths clear the deadline through the same Once.
type firstMessageBody struct {
	io.ReadCloser
	clear     func()
	once      sync.Once
	header    [5]byte
	filled    int
	remaining int64
}

func (b *firstMessageBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	data := p[:n]
	if b.filled < len(b.header) {
		copied := copy(b.header[b.filled:], data)
		b.filled += copied
		if b.filled < len(b.header) {
			return n, err
		}
		// The compression flag precedes the on-wire length. Never allocate
		// from this untrusted length or buffer payload bytes.
		b.remaining = int64(binary.BigEndian.Uint32(b.header[1:]))
		data = data[copied:]
	} else if b.remaining <= 0 {
		return n, err
	}
	b.remaining -= int64(len(data))
	if b.remaining <= 0 {
		b.clearOnce()
	}
	return n, err
}

func (b *firstMessageBody) clearOnce() { b.once.Do(b.clear) }

// newMux builds the single-port dispatch handler (without the h2c wrapper, so
// it is unit-testable). Decision order, cheapest checks first:
//  1. HTTP/2 + Content-Type application/grpc → native gRPC
//  2. /mcp                                   → MCP Streamable HTTP
//  3. /healthz, /readyz                      → health JSON
//  4. everything else                        → HTTP/JSON gateway
func newMux(grpcH, mcpH, gatewayH, healthz, readyz http.Handler) http.Handler {
	root := http.NewServeMux()
	if mcpH != nil {
		root.Handle("/mcp", mcpH)
	}
	root.Handle("/healthz", healthz)
	root.Handle("/readyz", readyz)
	if gatewayH != nil {
		root.Handle("/", gatewayH)
	} else {
		root.Handle("/", http.NotFoundHandler())
	}

	return dispatchGRPC(grpcH, root)
}

func dispatchGRPC(grpcH, root http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if grpcH != nil && r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			// grpcH is *grpc.Server, so this dispatches external gRPC through its
			// ServeHTTP handler mode — the price of multiplexing gRPC and HTTP on
			// one h2c port. grpc-go marks ServeHTTP Experimental: it rides Go's
			// net/http HTTP/2 stack, not grpc-go's own transport, so some
			// transport-level features (keepalive enforcement, some flow-control
			// and max-concurrent-stream behaviour) differ from a dedicated gRPC
			// port. The in-process loopback (gateway/MCP forwarding) uses grpc-go's
			// native transport instead, so those paths are unaffected. If a
			// deployment needs grpc-go's full transport semantics on the external
			// surface, split gRPC onto its own listener (e.g. via cmux) rather
			// than this shared port.
			grpcH.ServeHTTP(w, r)
			return
		}
		root.ServeHTTP(w, r)
	})
}
