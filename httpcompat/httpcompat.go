// Package httpcompat builds the grpc-gateway HTTP/JSON layer: a ServeMux whose
// error handler funnels through apperr (so HTTP, gRPC and MCP all map
// errors identically and Internal never leaks), a protojson marshaler, and an
// incoming header matcher that forwards Authorization to the gRPC metadata key
// the auth interceptor reads — so HTTP and gRPC share one auth path.
package httpcompat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/textproto"
	"strings"
	"time"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	apperr "github.com/yshengliao/gortexa/apperr"
	"github.com/yshengliao/gortexa/auth"
	"github.com/yshengliao/gortexa/interceptor"
	"github.com/yshengliao/gortexa/internal/clientip"
	"github.com/yshengliao/gortexa/internal/httplimits"
	"github.com/yshengliao/gortexa/internal/requestid"
)

// MaxRequestBytes bounds a gateway JSON request body. It is an alias for the
// shared limit so the gateway and the MCP bridge cannot drift apart; the name
// stays exported because consumers reference it.
const MaxRequestBytes = httplimits.MaxRequestBytes

// bodyReadTimeout is the shared body-read deadline; see httplimits.
const bodyReadTimeout = httplimits.BodyReadTimeout

// MaxBodyBytes is the gateway's inbound request guard: it caps the request body
// of the wrapped gateway handler and drops header values gRPC would reject as
// metadata.
//
// grpc-gateway decodes straight from r.Body with an unbounded json.Decoder, so
// without this a client could stream an arbitrarily large JSON body into memory
// (the MCP bridge already guards its own path). The body is read here — under a
// size cap and a read deadline — then replaced with an in-memory reader, so the
// deadline bounds only the read and never the handler's (possibly streaming)
// response. An over-declared Content-Length is rejected up front; an oversized
// body (declared or chunked) yields 413; a too-slow body yields 408.
func MaxBodyBytes(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sanitizeMetadataHeaders(r.Header)
		if r.ContentLength > MaxRequestBytes {
			writeStatusJSON(w, http.StatusRequestEntityTooLarge, "invalid_argument", "request body too large")
			return
		}
		rc := http.NewResponseController(w)
		_ = rc.SetReadDeadline(time.Now().Add(bodyReadTimeout)) // best-effort; unsupported writers just skip it
		buf, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxRequestBytes))
		// Clear on every path — before the error response and before the handler
		// may stream — so a stale read deadline can't bleed onto a reused
		// keep-alive connection.
		_ = rc.SetReadDeadline(time.Time{})
		if err != nil {
			if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
				writeStatusJSON(w, http.StatusRequestEntityTooLarge, "invalid_argument", "request body too large")
				return
			}
			// A read-deadline expiry (or client disconnect) mid-body: report a
			// timeout rather than letting it surface as a decode error.
			writeStatusJSON(w, http.StatusRequestTimeout, "deadline_exceeded", "request body read timed out")
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(buf))
		r.ContentLength = int64(len(buf))
		h.ServeHTTP(w, r)
	})
}

// metadataSplicedHeaders are the three headers grpc-gateway's annotateContext
// appends to the outgoing loopback metadata *without* passing them through
// incomingHeaderMatcher — and so without its printable-ASCII check. Every other
// header takes the matcher branch, where an invalid value is logged and skipped.
var metadataSplicedHeaders = [...]string{"Authorization", "X-Forwarded-For", "X-Forwarded-Host"}

// sanitizeMetadataHeaders drops values that net/http accepts on the wire but
// gRPC rejects in outgoing metadata (anything outside printable ASCII). Left in
// place, one such byte in any of metadataSplicedHeaders makes the loopback
// client fail the call with codes.Internal *before* the eight-stage chain runs,
// so the caller gets an opaque 500 with no request id in place of the verdict
// the chain owes it — and an anonymous caller can drive the server's
// internal-error rate with a single header byte. Values are filtered
// individually because X-Forwarded-For is joined from every value present.
// mcp/bridge.go guards the identical hazard on the other HTTP surface.
func sanitizeMetadataHeaders(h http.Header) {
	for _, key := range metadataSplicedHeaders {
		vals, ok := h[key]
		if !ok {
			continue
		}
		kept := make([]string, 0, len(vals))
		for _, v := range vals {
			if httplimits.PrintableASCII(v) {
				kept = append(kept, v)
			}
		}
		switch {
		case len(kept) == len(vals):
		case len(kept) == 0:
			h.Del(key)
		default:
			h[key] = kept
		}
	}
}

func writeStatusJSON(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(`{"code":"` + code + `","message":"` + message + `"}`))
}

// NewServeMux builds the gateway mux wired to the error registry.
func NewServeMux(reg *apperr.Registry) *runtime.ServeMux {
	return NewServeMuxWithErrorEnvelope(reg, nil)
}

// ErrorEnvelope builds a JSON value from the registry's client-safe fields.
// It never receives a raw error. A nil envelope keeps the default body.
type ErrorEnvelope func(apperr.ErrorBody) any

// NewServeMuxWithErrorEnvelope customises unary and routing errors. Stream
// errors retain the gateway framing and the normal registry status mapping.
func NewServeMuxWithErrorEnvelope(reg *apperr.Registry, envelope ErrorEnvelope) *runtime.ServeMux {
	if reg == nil {
		reg = apperr.Default
	}
	return runtime.NewServeMux(
		runtime.WithErrorHandler(errorHandler(reg, envelope)),
		// Mid-stream errors go through the same registry as unary errors, so a
		// server-streaming handler can't serialize raw err.Error() text.
		runtime.WithStreamErrorHandler(func(_ context.Context, err error) *status.Status {
			return reg.ToGRPCStatus(err)
		}),
		runtime.WithMarshalerOption(runtime.MIMEWildcard, jsonMarshaler()),
		runtime.WithIncomingHeaderMatcher(incomingHeaderMatcher),
		runtime.WithOutgoingHeaderMatcher(outgoingHeaderMatcher),
		// The gateway default forwards every gRPC trailer as "Grpc-Trailer-*"
		// when the caller sends "TE: trailers"; no trailer is part of the
		// contract, so none is exposed.
		runtime.WithOutgoingTrailerMatcher(func(string) (string, bool) { return "", false }),
		runtime.WithRoutingErrorHandler(routingErrorHandler(envelope)),
		runtime.WithMetadata(clientIPMetadata),
	)
}

// clientIPMetadata carries the gateway's observed client IP across the in-process
// loopback. Only the kernel may resolve an explicitly trusted proxy chain.
func clientIPMetadata(_ context.Context, r *http.Request) metadata.MD {
	host := clientip.Host(r)
	if host == "" {
		return nil
	}
	return metadata.Pairs(interceptor.PeerIPMetaKey, host)
}

func jsonMarshaler() *runtime.JSONPb {
	return &runtime.JSONPb{
		EmitUnpopulated: false, UseProtoNames: false,
		DiscardUnknown: true,
	}
}

// incomingHeaderMatcher forwards Authorization and X-Request-Id into gRPC
// metadata under the keys the interceptors expect. Other headers use the secure
// gateway default, which drops client-supplied Grpc-Metadata-* headers. Keep the
// trusted-key guard independent of upstream matching rules: alternate spellings
// must never override authentication, request IDs, peer identity, or trace
// context. MCP's inboundContext enforces the same trace-context boundary.
func incomingHeaderMatcher(key string) (string, bool) {
	switch textproto.CanonicalMIMEHeaderKey(key) {
	case "Authorization":
		return auth.MetadataKey, true
	case "X-Request-Id":
		return interceptor.RequestIDMetadataKey, true
	default:
		k, ok := runtime.DefaultHeaderMatcher(key)
		if ok && (strings.EqualFold(k, interceptor.PeerIPMetaKey) ||
			strings.EqualFold(k, auth.MetadataKey) ||
			strings.EqualFold(k, interceptor.RequestIDMetadataKey) ||
			strings.EqualFold(k, "baggage") ||
			strings.EqualFold(k, "traceparent") ||
			strings.EqualFold(k, "tracestate")) {
			return "", false
		}
		return k, ok
	}
}

// outgoingHeaderMatcher renders the request id the RequestID interceptor sets in
// gRPC metadata as a clean "X-Request-Id" response header instead of the gateway
// default "Grpc-Metadata-X-Request-Id" — the sole allowlisted key. Everything
// else is dropped: x-request-id is the only response metadata any interceptor
// or handler currently sets (interceptor/requestid.go is the sole producer),
// and the gateway default forwards all gRPC trailer/header metadata verbatim,
// which would silently expose internal interceptor/handler metadata as
// "Grpc-Metadata-*" response headers. Add future headers as explicit named
// cases here, not by widening the default.
func outgoingHeaderMatcher(key string) (string, bool) {
	if strings.EqualFold(key, interceptor.RequestIDMetadataKey) {
		return "X-Request-Id", true
	}
	return "", false
}

// routingErrorHandler preserves a 405 for a known path hit with the wrong method
// instead of the gateway default, which reports method-not-allowed as
// Unimplemented (HTTP 501).
func routingErrorHandler(envelope ErrorEnvelope) runtime.RoutingErrorHandlerFunc {
	return func(ctx context.Context, mux *runtime.ServeMux, m runtime.Marshaler, w http.ResponseWriter, r *http.Request, httpStatus int) {
		if httpStatus == http.StatusMethodNotAllowed {
			writeError(ctx, w, r, m, httpStatus, apperr.ErrorBody{Code: "method_not_allowed", Message: "method not allowed"}, envelope)
			return
		}
		runtime.DefaultRoutingErrorHandler(ctx, mux, m, w, r, httpStatus)
	}
}

// errorHandler renders gateway errors via the shared 3-way mapping.
func errorHandler(reg *apperr.Registry, envelope ErrorEnvelope) runtime.ErrorHandlerFunc {
	return func(ctx context.Context, _ *runtime.ServeMux, m runtime.Marshaler, w http.ResponseWriter, r *http.Request, err error) {
		code, body := reg.ToHTTP(err)
		writeError(ctx, w, r, m, code, body, envelope)
	}
}

// WriteError renders an application error for a plain net/http handler using
// the same registry, request ID and JSON envelope as the gateway.
func WriteError(w http.ResponseWriter, r *http.Request, reg *apperr.Registry, err error, envelope ErrorEnvelope) {
	if reg == nil {
		reg = apperr.Default
	}
	code, body := reg.ToHTTP(err)
	writeError(r.Context(), w, r, jsonMarshaler(), code, body, envelope)
}

func writeError(ctx context.Context, w http.ResponseWriter, r *http.Request, m runtime.Marshaler, code int, body apperr.ErrorBody, envelope ErrorEnvelope) {
	if rid, ok := requestid.From(r.Context()); ok {
		body.RequestID = rid
	} else if ids := r.Header.Values("X-Request-Id"); len(ids) == 1 && interceptor.ValidRequestID(ids[0]) {
		body.RequestID = ids[0]
	}
	// The success path forwards the server-minted request id through
	// outgoingHeaderMatcher; this custom error handler bypasses that machinery,
	// so recover the id from the gRPC server metadata when the caller supplied
	// none. Without this, an error response to a caller that sent no inbound
	// X-Request-Id carries the id in neither the header nor the body, leaving the
	// client with nothing to correlate on. RequestID() sets the header metadata
	// before the handler runs, so it is present even on error/trailers-only.
	if body.RequestID == "" {
		if md, ok := runtime.ServerMetadataFromContext(ctx); ok {
			if vals := md.HeaderMD.Get(interceptor.RequestIDMetadataKey); len(vals) > 0 && interceptor.ValidRequestID(vals[0]) {
				body.RequestID = vals[0]
			}
		}
	}
	if body.RequestID != "" {
		w.Header().Set("X-Request-Id", body.RequestID)
	}
	var buf []byte
	var mErr error
	if envelope == nil {
		w.Header().Set("Content-Type", m.ContentType(body))
		buf, mErr = m.Marshal(body)
	} else {
		w.Header().Set("Content-Type", "application/json")
		buf, mErr = json.Marshal(envelope(body))
	}
	if mErr != nil {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"code":"internal","message":"internal error"}`))
		return
	}
	w.WriteHeader(code)
	_, _ = w.Write(buf)
}
