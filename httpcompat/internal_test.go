package httpcompat

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/emptypb"

	apperr "github.com/yshengliao/gortexa/apperr"
	"github.com/yshengliao/gortexa/auth"
	"github.com/yshengliao/gortexa/config"
	"github.com/yshengliao/gortexa/interceptor"
)

// errReader fails every Read with a fixed error, standing in for a body whose
// read deadline has fired.
type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

func TestMaxBodyBytes(t *testing.T) {
	var served bool
	h := MaxBodyBytes(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A handler that reads the whole body, as the gateway decoder does.
		_, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, "read", http.StatusRequestEntityTooLarge)
			return
		}
		served = true
		w.WriteHeader(http.StatusOK)
	}))

	t.Run("over-declared content-length rejected up front", func(t *testing.T) {
		served = false
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(make([]byte, MaxRequestBytes+1)))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413", rec.Code)
		}
		if served {
			t.Fatal("handler ran despite oversize body")
		}
	})

	t.Run("under-limit body passes", func(t *testing.T) {
		served = false
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(make([]byte, 1024)))
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || !served {
			t.Fatalf("status = %d served = %v, want 200/true", rec.Code, served)
		}
	})

	t.Run("chunked oversize body rejected with 413", func(t *testing.T) {
		served = false
		req := httptest.NewRequest(http.MethodPost, "/", bytes.NewReader(make([]byte, MaxRequestBytes+1)))
		req.ContentLength = -1 // unknown length: Content-Length guard can't catch it
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("status = %d, want 413 (body read and size-checked in the middleware)", rec.Code)
		}
		if served {
			t.Fatal("handler completed on an oversize chunked body")
		}
	})

	t.Run("body read error maps to 408 not 413", func(t *testing.T) {
		served = false
		// A body that errors mid-read is exactly what a fired read deadline
		// produces (os.ErrDeadlineExceeded). httptest.ResponseRecorder can't
		// arm a real deadline, so inject the read error directly to exercise the
		// non-MaxBytesError branch: it must map to 408, not 413.
		req := httptest.NewRequest(http.MethodPost, "/", io.NopCloser(errReader{os.ErrDeadlineExceeded}))
		req.ContentLength = -1
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusRequestTimeout {
			t.Fatalf("status = %d, want 408 for a body-read error", rec.Code)
		}
		if served {
			t.Fatal("handler ran despite a body read error")
		}
	})
}

func TestClientIPMetadata(t *testing.T) {
	tests := []struct {
		name       string
		remoteAddr string
		wantHost   string
		wantNil    bool
	}{
		{name: "host:port is split", remoteAddr: "10.0.0.7:54321", wantHost: "10.0.0.7"},
		{name: "bare host kept as-is", remoteAddr: "10.0.0.9", wantHost: "10.0.0.9"},
		{name: "empty remote addr yields nil md", remoteAddr: "", wantNil: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/", nil)
			req.RemoteAddr = tt.remoteAddr
			md := clientIPMetadata(req.Context(), req)
			if tt.wantNil {
				if md != nil {
					t.Fatalf("md = %v, want nil", md)
				}
				return
			}
			if got := md.Get(interceptor.PeerIPMetaKey); len(got) != 1 || got[0] != tt.wantHost {
				t.Fatalf("peer-ip md = %v, want [%s]", got, tt.wantHost)
			}
		})
	}
}

// TestServeMuxInstallsClientIPMetadata pins the wiring, not just the helper:
// TestClientIPMetadata above calls clientIPMetadata directly, so dropping
// runtime.WithMetadata(clientIPMetadata) from NewServeMux would leave it green
// while every gateway RPC arrived with no peer-IP key — collapsing the whole
// HTTP/JSON surface into the one shared "bufconn" rate-limit bucket that key
// exists to split. runtime.AnnotateContext is the call the generated handlers
// make, so this exercises the real annotation path.
func TestServeMuxInstallsClientIPMetadata(t *testing.T) {
	mux := NewServeMux(apperr.Default)

	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.RemoteAddr = "203.0.113.7:41234"

	ctx, err := runtime.AnnotateContext(req.Context(), mux, req, "/x", runtime.WithHTTPPathPattern("/x"))
	if err != nil {
		t.Fatalf("AnnotateContext: %v", err)
	}
	md, ok := metadata.FromOutgoingContext(ctx)
	if !ok {
		t.Fatal("no outgoing metadata produced")
	}
	if got := md.Get(interceptor.PeerIPMetaKey); len(got) != 1 || got[0] != "203.0.113.7" {
		t.Fatalf("%s = %v, want [203.0.113.7]; the mux is not annotating the gateway's observed client IP",
			interceptor.PeerIPMetaKey, got)
	}
}

// failMarshaler is a runtime.Marshaler whose Marshal always fails, to drive the
// errorHandler's marshal-error fallback (a hard 500 with a static body).
type failMarshaler struct{}

func (failMarshaler) Marshal(any) ([]byte, error)          { return nil, errors.New("boom") }
func (failMarshaler) Unmarshal([]byte, any) error          { return nil }
func (failMarshaler) NewDecoder(io.Reader) runtime.Decoder { return nil }
func (failMarshaler) NewEncoder(io.Writer) runtime.Encoder { return nil }
func (failMarshaler) ContentType(any) string               { return "application/json" }

func TestErrorHandlerMarshalFailureFallsBackTo500(t *testing.T) {
	h := errorHandler(apperr.Default, nil)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	h(req.Context(), nil, failMarshaler{}, rec, req, apperr.New(apperr.CatNotFound, "nope"))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("code = %d, want 500", rec.Code)
	}
	if body := rec.Body.String(); !contains(body, `"code":"internal"`) {
		t.Fatalf("body = %s", body)
	}
}

func TestIncomingHeaderMatcher(t *testing.T) {
	if got, ok := incomingHeaderMatcher("Authorization"); !ok || got != auth.MetadataKey {
		t.Errorf("Authorization → %q,%v", got, ok)
	}
	if got, ok := incomingHeaderMatcher("X-Request-Id"); !ok || got != interceptor.RequestIDMetadataKey {
		t.Errorf("X-Request-Id → %q,%v", got, ok)
	}
	// unknown non-permanent header is dropped by the default matcher
	if _, ok := incomingHeaderMatcher("X-Custom-Thing"); ok {
		t.Errorf("unknown header should not be forwarded")
	}
}

// TestIncomingHeaderMatcherBlocksPeerIP locks in the rate-limit identity guard:
// the loopback trusts the dedicated peer-IP metadata key, so every client
// spelling that could impersonate it must be rejected.
func TestIncomingHeaderMatcherBlocksPeerIP(t *testing.T) {
	for _, h := range []string{
		"X-Gortexa-Peer-Ip",
		"Grpc-Metadata-X-Gortexa-Peer-Ip",
		"grpc-metadata-x-gortexa-peer-ip",
	} {
		if got, ok := incomingHeaderMatcher(h); ok {
			t.Errorf("header %q must not be forwarded, got key %q", h, got)
		}
	}
	// The secure gateway default also drops arbitrary metadata-prefixed keys.
	for _, h := range []string{"Grpc-Metadata-X-Tenant", "grpc-metadata-x-tenant"} {
		if got, ok := incomingHeaderMatcher(h); ok {
			t.Errorf("header %q must not be forwarded, got key %q", h, got)
		}
	}
}

// TestIncomingHeaderMatcherBlocksTrustedKeyCollisions is the same guard for the
// other two trusted keys: the interceptors read only the first value of
// auth.MetadataKey / interceptor.RequestIDMetadataKey, and grpc-gateway builds
// metadata by ranging over the request header map, so a "Grpc-Metadata-*"
// spelling landing on either key lets a client race the canonical header's
// value. The mux-level half below is the oracle that matters; this pins the
// matcher itself.
func TestIncomingHeaderMatcherBlocksTrustedKeyCollisions(t *testing.T) {
	for _, h := range []string{
		"Grpc-Metadata-Authorization",
		"grpc-metadata-authorization",
		"Grpc-Metadata-X-Request-Id",
		"grpc-metadata-x-request-id",
		"Grpc-Metadata-Baggage",
		"grpc-metadata-traceparent",
		"Grpc-Metadata-Tracestate",
	} {
		if got, ok := incomingHeaderMatcher(h); ok {
			t.Errorf("header %q must not be forwarded, got key %q", h, got)
		}
	}
}

// TestServeMuxRejectsSmuggledTrustedHeaders drives the real gateway annotation
// path the generated handlers use (runtime.AnnotateContext over NewServeMux) and
// asserts a client cannot smuggle a second value onto a trusted key.
//
// Oracle note: grpc-gateway unconditionally appends the canonical Authorization
// header's value under "authorization" in addition to whatever the matcher
// returns, so the key legitimately carries two identical copies even when
// correct. The invariant is therefore "no value other than the canonical one",
// not "exactly one value" — x-request-id has no such duplication and is pinned
// to exactly one.
func TestServeMuxRejectsSmuggledTrustedHeaders(t *testing.T) {
	mux := NewServeMux(apperr.Default)

	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("Authorization", "Bearer PROXY-MINTED")
	req.Header.Set("Grpc-Metadata-Authorization", "Bearer CLIENT-FORGED")
	req.Header.Set("X-Request-Id", "proxy-id")
	req.Header.Set("Grpc-Metadata-X-Request-Id", "client-id")
	req.Header.Set("Grpc-Metadata-X-Tenant", "client-tenant")

	ctx, err := runtime.AnnotateContext(req.Context(), mux, req, "/x", runtime.WithHTTPPathPattern("/x"))
	if err != nil {
		t.Fatalf("AnnotateContext: %v", err)
	}
	md, ok := metadata.FromOutgoingContext(ctx)
	if !ok {
		t.Fatal("no outgoing metadata produced")
	}

	authVals := md.Get(auth.MetadataKey)
	if len(authVals) == 0 {
		t.Fatalf("%s carries no value, want the canonical Authorization header's", auth.MetadataKey)
	}
	for _, v := range authVals {
		if v != "Bearer PROXY-MINTED" {
			t.Fatalf("%s = %v; %q is not the canonical header's value (Grpc-Metadata-Authorization collided onto the trusted key)",
				auth.MetadataKey, authVals, v)
		}
	}

	ridVals := md.Get(interceptor.RequestIDMetadataKey)
	if len(ridVals) != 1 || ridVals[0] != "proxy-id" {
		t.Fatalf("%s = %v, want exactly [proxy-id] (only the canonical X-Request-Id header's value)",
			interceptor.RequestIDMetadataKey, ridVals)
	}
	if vals := md.Get("x-tenant"); len(vals) != 0 {
		t.Fatalf("client-supplied metadata reached the backend: x-tenant = %v", vals)
	}
}

func TestOutgoingHeaderMatcher(t *testing.T) {
	tests := []struct {
		name    string
		key     string
		wantKey string
		wantOK  bool
	}{
		{
			name:    "request id becomes clean X-Request-Id",
			key:     interceptor.RequestIDMetadataKey,
			wantKey: "X-Request-Id",
			wantOK:  true,
		},
		{
			name:    "request id match is case-insensitive",
			key:     strings.ToUpper(interceptor.RequestIDMetadataKey),
			wantKey: "X-Request-Id",
			wantOK:  true,
		},
		{
			name:    "unknown key is dropped by default",
			key:     "x-tenant",
			wantKey: "",
			wantOK:  false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := outgoingHeaderMatcher(tt.key)
			if got != tt.wantKey || ok != tt.wantOK {
				t.Fatalf("outgoingHeaderMatcher(%q) = %q,%v; want %q,%v", tt.key, got, ok, tt.wantKey, tt.wantOK)
			}
		})
	}
}

// TestServeMuxDropsTrailers pins that no gRPC trailer reaches the HTTP client,
// even when it opts in with "TE: trailers" (the gateway default would forward
// each as a "Grpc-Trailer-*" header).
func TestServeMuxDropsTrailers(t *testing.T) {
	mux := NewServeMux(apperr.Default)
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("TE", "trailers")
	ctx := runtime.NewServerMetadataContext(req.Context(), runtime.ServerMetadata{
		TrailerMD: metadata.Pairs("x-internal-shard", "db-7"),
	})
	rec := httptest.NewRecorder()
	runtime.ForwardResponseMessage(ctx, mux, jsonMarshaler(), rec, req, &emptypb.Empty{})

	for k := range rec.Result().Header {
		if strings.HasPrefix(k, "Grpc-Trailer-") {
			t.Fatalf("trailer leaked as response header %q", k)
		}
	}
	for k := range rec.Result().Trailer {
		t.Fatalf("trailer leaked as HTTP trailer %q", k)
	}
}

func TestRoutingErrorHandler(t *testing.T) {
	// A 405 routing status writes a 405 JSON body naming method_not_allowed,
	// instead of the gateway default (which reports Unimplemented / 501).
	t.Run("405 writes method_not_allowed body", func(t *testing.T) {
		h := routingErrorHandler(nil)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPut, "/x", nil)
		h(req.Context(), NewServeMux(apperr.Default), jsonMarshaler(), rec, req, http.StatusMethodNotAllowed)

		if rec.Code != http.StatusMethodNotAllowed {
			t.Fatalf("code = %d, want 405", rec.Code)
		}
		if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
			t.Fatalf("content-type = %q, want application/json", ct)
		}
		if body := rec.Body.String(); body != `{"code":"method_not_allowed","message":"method not allowed"}` {
			t.Fatalf("body = %s", body)
		}
	})

	// A non-405 routing status delegates to the gateway default handler, which
	// maps StatusNotFound to a not-found body — never the 405 branch.
	t.Run("non-405 delegates to default", func(t *testing.T) {
		h := routingErrorHandler(nil)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/missing", nil)
		h(req.Context(), NewServeMux(apperr.Default), jsonMarshaler(), rec, req, http.StatusNotFound)

		if rec.Code != http.StatusNotFound {
			t.Fatalf("code = %d, want 404", rec.Code)
		}
		if body := rec.Body.String(); contains(body, `"method_not_allowed"`) {
			t.Fatalf("non-405 must not use the method_not_allowed branch: %s", body)
		}
	})
}

func TestErrorHandlerWritesMappedBody(t *testing.T) {
	h := errorHandler(apperr.Default, nil)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/x", nil)
	req.Header.Set("X-Request-Id", "rid-1")
	h(req.Context(), nil, jsonMarshaler(), rec, req, apperr.New(apperr.CatNotFound, "nope"))

	if rec.Code != http.StatusNotFound {
		t.Fatalf("code = %d, want 404", rec.Code)
	}
	body := rec.Body.String()
	if !contains(body, `"code":"not_found"`) || !contains(body, `"request_id":"rid-1"`) {
		t.Fatalf("body = %s", body)
	}
}

// An error response to a caller that sent no inbound X-Request-Id must still carry
// the server-minted id — recovered from the gRPC server metadata the success path
// forwards via outgoingHeaderMatcher — in both the response header and the body.
// Without the recovery the client has nothing to correlate the failure on.
func TestErrorHandlerRecoversMintedRequestID(t *testing.T) {
	h := errorHandler(apperr.Default, nil)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/x", nil) // no inbound X-Request-Id
	ctx := runtime.NewServerMetadataContext(context.Background(), runtime.ServerMetadata{
		HeaderMD: metadata.Pairs(interceptor.RequestIDMetadataKey, "srv-minted-id"),
	})
	h(ctx, nil, jsonMarshaler(), rec, req, apperr.New(apperr.CatNotFound, "nope"))

	if got := rec.Header().Get("X-Request-Id"); got != "srv-minted-id" {
		t.Fatalf("X-Request-Id header = %q, want srv-minted-id", got)
	}
	if body := rec.Body.String(); !contains(body, `"request_id":"srv-minted-id"`) {
		t.Fatalf("body missing minted request_id: %s", body)
	}
}

func TestCORS(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })

	// disabled → passes through unchanged
	off := CORS(next, config.ServerConfig{EnableCORS: false})
	rec := httptest.NewRecorder()
	off.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
	if rec.Code != http.StatusTeapot || rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatal("disabled CORS should not add headers")
	}

	// enabled (wildcard) → adds headers; preflight short-circuits
	onWildcard := CORS(next, config.ServerConfig{EnableCORS: true, CORSOrigins: []string{"*"}})
	rec = httptest.NewRecorder()
	onWildcard.ServeHTTP(rec, httptest.NewRequest(http.MethodOptions, "/", nil))
	if rec.Code != http.StatusNoContent || rec.Header().Get("Access-Control-Allow-Origin") != "*" {
		t.Fatalf("preflight = %d, origin=%q", rec.Code, rec.Header().Get("Access-Control-Allow-Origin"))
	}

	// enabled (specific origin) allowed
	onSpecific := CORS(next, config.ServerConfig{EnableCORS: true, CORSOrigins: []string{"https://example.com"}})
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodOptions, "/", nil)
	req.Header.Set("Origin", "https://example.com")
	onSpecific.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent || rec.Header().Get("Access-Control-Allow-Origin") != "https://example.com" {
		t.Fatalf("preflight specific allowed = %d, origin=%q", rec.Code, rec.Header().Get("Access-Control-Allow-Origin"))
	}

	// enabled (specific origin) denied
	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodOptions, "/", nil)
	req.Header.Set("Origin", "https://attacker.com")
	onSpecific.ServeHTTP(rec, req)
	if rec.Code != http.StatusNoContent || rec.Header().Get("Access-Control-Allow-Origin") != "" {
		t.Fatalf("preflight specific denied = %d, origin=%q", rec.Code, rec.Header().Get("Access-Control-Allow-Origin"))
	}

	// With an explicit allowlist every response varies on Origin — denied and
	// Origin-less ones too — so a shared cache keys on it.
	for _, o := range []string{"", "https://example.com", "https://attacker.com"} {
		rec = httptest.NewRecorder()
		req = httptest.NewRequest(http.MethodGet, "/", nil)
		if o != "" {
			req.Header.Set("Origin", o)
		}
		onSpecific.ServeHTTP(rec, req)
		if v := rec.Header().Values("Vary"); len(v) != 1 || v[0] != "Origin" {
			t.Fatalf("origin %q: Vary = %v, want [Origin]", o, v)
		}
	}
}

func TestOpenAPIRoute(t *testing.T) {
	next := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	dir := t.TempDir()
	spec := filepath.Join(dir, "api.json")
	_ = os.WriteFile(spec, []byte(`{"openapi":"x"}`), 0o600)

	// disabled → passthrough, /openapi.json reaches next
	off := OpenAPIRoute(next, config.ServerConfig{OpenAPI: false}, spec)
	rec := httptest.NewRecorder()
	off.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/openapi.json", nil))
	if rec.Code != http.StatusTeapot {
		t.Fatalf("disabled route = %d, want passthrough", rec.Code)
	}

	// enabled → serves the spec at /openapi.json, passes everything else through
	on := OpenAPIRoute(next, config.ServerConfig{OpenAPI: true}, spec)
	rec = httptest.NewRecorder()
	on.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/openapi.json", nil))
	if rec.Code != http.StatusOK || rec.Body.String() != `{"openapi":"x"}` {
		t.Fatalf("enabled route = %d %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	on.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/other", nil))
	if rec.Code != http.StatusTeapot {
		t.Fatalf("other path = %d, want passthrough", rec.Code)
	}

	// enabled but spec missing → /openapi.json serves 404, other paths still pass
	missing := OpenAPIRoute(next, config.ServerConfig{OpenAPI: true}, filepath.Join(dir, "nope.json"))
	rec = httptest.NewRecorder()
	missing.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/openapi.json", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing spec = %d, want 404", rec.Code)
	}
	rec = httptest.NewRecorder()
	missing.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/other", nil))
	if rec.Code != http.StatusTeapot {
		t.Fatalf("missing-spec other path = %d, want passthrough", rec.Code)
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}
