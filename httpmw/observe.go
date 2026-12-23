package httpmw

import (
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"github.com/felixge/httpsnoop"
	"go.opentelemetry.io/contrib/instrumentation/net/http/otelhttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/trace"

	"github.com/yshengliao/gortexa/internal/requestid"
)

// RequestID accepts one safe X-Request-ID or mints a fresh ID. Read it
// through RequestIDFrom rather than trusting the raw request header.
func RequestID(next http.Handler) http.Handler {
	return requestID(next, false)
}

// FreshRequestID replaces the incoming ID at a trust boundary. The handler,
// response and context all receive the same fresh ID.
func FreshRequestID(next http.Handler) http.Handler {
	return requestID(next, true)
}

func requestID(next http.Handler, fresh bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ids := r.Header.Values("X-Request-ID")
		var id string
		if !fresh && len(ids) == 1 && requestid.Valid(ids[0]) {
			id = ids[0]
		} else {
			id = requestid.New()
		}
		w.Header().Set("X-Request-ID", id)
		inner := r.WithContext(requestid.With(r.Context(), id))
		if fresh {
			inner.Header = r.Header.Clone()
			if inner.Header == nil {
				inner.Header = make(http.Header)
			}
			for k := range inner.Header {
				if strings.EqualFold(k, "X-Request-ID") {
					delete(inner.Header, k)
				}
			}
			inner.Header.Set("X-Request-ID", id)
		}
		// Preserve net/http's cleanup of multipart files across the copy.
		defer func() {
			if inner.MultipartForm != nil {
				r.MultipartForm = inner.MultipartForm
			}
		}()
		next.ServeHTTP(w, inner)
	})
}

// RequestIDFrom returns the ID set by RequestID, if present.
func RequestIDFrom(ctx context.Context) (string, bool) { return requestid.From(ctx) }

// AccessLog records completed requests. Keep raw URLs, headers and bodies
// out of logs. Place this outside Recover so a recovered panic records 500.
func AccessLog(log *slog.Logger) func(http.Handler) http.Handler {
	if log == nil {
		log = slog.Default()
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			m := httpsnoop.CaptureMetrics(next, w, r)
			id, _ := RequestIDFrom(r.Context())
			attrs := []slog.Attr{
				slog.String("method", r.Method), slog.Int("status", m.Code),
				slog.Int64("bytes", m.Written), slog.Duration("duration", m.Duration),
				slog.String("request_id", id),
			}
			if sc := trace.SpanContextFromContext(r.Context()); sc.IsValid() {
				attrs = append(attrs, slog.String("trace_id", sc.TraceID().String()))
			}
			log.LogAttrs(r.Context(), slog.LevelInfo, "http request", attrs...)
		})
	}
}

type traceRequestKey struct{}

// Tracing instruments a plain HTTP handler with otelhttp. Only W3C trace
// context is extracted. Place this on the HTTP branch, outside AccessLog.
func Tracing(next http.Handler) http.Handler {
	instrumented := otelhttp.NewHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		original := r.Context().Value(traceRequestKey{}).(*http.Request)
		r.URL, r.RequestURI, r.Header = original.URL, original.RequestURI, original.Header
		next.ServeHTTP(w, r)
	}), "http.server", otelhttp.WithPropagators(propagation.TraceContext{}))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// otelhttp reads request attributes before invoking the handler.
		// Exclude raw paths, query parameters and untrusted forwarding headers.
		safe := r.WithContext(context.WithValue(r.Context(), traceRequestKey{}, r))
		safe.URL = &url.URL{}
		safe.RequestURI = ""
		safe.Header = http.Header{}
		for _, k := range []string{"Traceparent", "Tracestate"} {
			if v := r.Header.Get(k); v != "" {
				safe.Header.Set(k, v)
			}
		}
		defer func() {
			if safe.MultipartForm != nil {
				r.MultipartForm = safe.MultipartForm
			}
		}()
		instrumented.ServeHTTP(w, safe)
	})
}
