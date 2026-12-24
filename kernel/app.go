// Package kernel is Gortexa's composition root: App owns the single h2c
// listener that multiplexes gRPC, HTTP/JSON (grpc-gateway) and MCP by
// Content-Type/path, the gRPC server with the interceptor chain, the health
// registry, an in-process loopback for MCP dispatch, and graceful shutdown.
package kernel

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/contrib/instrumentation/google.golang.org/grpc/otelgrpc"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/reflection"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/test/bufconn"

	"github.com/yshengliao/gortexa/config"
	"github.com/yshengliao/gortexa/health"
	"github.com/yshengliao/gortexa/interceptor"
	"github.com/yshengliao/gortexa/internal/clientip"
)

const loopbackBufSize = 1024 * 1024

// defaultGRPCFirstMessageTimeout is applied when ServerConfig leaves
// GRPCFirstMessageTimeout at zero; see config.ServerConfig.
const defaultGRPCFirstMessageTimeout = 30 * time.Second

// maxConcurrentStreamsPerConn pins http.HTTP2Config.MaxConcurrentStreams on
// the main port to the stdlib default, so a future default change cannot
// silently widen the per-connection stream budget.
const maxConcurrentStreamsPerConn = 250

// App is Gortexa's composition root and lifecycle owner. It holds the gRPC
// server (built with the interceptor chain + StatsHandler), the optional HTTP
// gateway and MCP handlers, and a health registry, and serves them all on one
// h2c listener.
type App struct {
	proxies      clientip.Proxies
	cfg          *config.Config
	log          *slog.Logger
	health       *health.Registry
	grpcSrv      *grpc.Server
	httpHandler  http.Handler
	httpOnly     bool
	gateway      http.Handler
	mcp          http.Handler
	httpWrap     func(http.Handler) http.Handler
	httpSrv      *http.Server
	extraSrvs    []*extraListener
	adminAddrMu  sync.Mutex
	adminAddrV   net.Addr
	shutdownFns  []func(context.Context) error
	shutdownOnce sync.Once
	shutdownErr  error
	started      atomic.Bool
	notReady     atomic.Bool // last /readyz was not serving; gates its WARN to transitions

	loopbackLis    *bufconn.Listener
	loopbackMu     sync.Mutex
	loopbackConn   *grpc.ClientConn
	loopbackErr    error
	loopbackInit   bool
	loopbackClosed bool
}

// Option configures an App.
type Option func(*appConfig)

type appConfig struct {
	http1Only        bool
	cfg              *config.Config
	log              *slog.Logger
	interceptors     *interceptor.Set
	noInterceptors   bool
	statsHandler     stats.Handler
	httpHandler      http.Handler
	httpHandlerCount int
	gateway          http.Handler
	mcp              http.Handler
	httpWrap         func(http.Handler) http.Handler
	resources        []func(context.Context) error
	shutdownFns      []func(context.Context) error
	extraServerOpts  []grpc.ServerOption
	extraListeners   []extraListenerSpec
}

func WithConfig(c *config.Config) Option { return func(a *appConfig) { a.cfg = c } }
func WithLogger(l *slog.Logger) Option   { return func(a *appConfig) { a.log = l } }

// WithInterceptors installs the fixed eight-stage governance chain. Supplying
// it is mandatory: New fails without it, because a server that silently runs
// with no recover, auth, rate limit or validation is the one mistake this
// framework must not let a consumer make by omission. Pass WithoutInterceptors
// to opt out deliberately.
func WithInterceptors(s interceptor.Set) Option {
	return func(a *appConfig) { a.interceptors = &s }
}

// WithoutInterceptors builds a server with no governance chain at all: no
// recover, request-id, logger, load shedding, rate limiting, circuit breaker,
// authentication or validation. It exists so that opting out is a decision a
// reader can see, rather than the accident of leaving WithInterceptors off.
// Keep unguarded gRPC off untrusted networks. WithHTTPHandler routes the
// entire main port through the application's own HTTP protections in this mode.
func WithoutInterceptors() Option {
	return func(a *appConfig) { a.noInterceptors = true }
}
func WithStatsHandler(h stats.Handler) Option { return func(a *appConfig) { a.statsHandler = h } }
func WithGateway(h http.Handler) Option       { return func(a *appConfig) { a.gateway = h } }
func WithMCPHandler(h http.Handler) Option    { return func(a *appConfig) { a.mcp = h } }

// WithHTTPHandler gives h every HTTP path, including /healthz, /readyz and
// /mcp. Use WithAdminListener for private probes. WithInterceptors preserves
// native gRPC dispatch before h. WithoutInterceptors routes all requests to h,
// including gRPC-shaped requests, so even gRPC health cannot bypass h.
// The caller must protect h. Gateway and MCP handlers cannot be combined with it.
func WithHTTPHandler(h http.Handler) Option {
	return func(a *appConfig) {
		a.httpHandlerCount++
		a.httpHandler = h
	}
}

// WithHTTP1Only disables cleartext HTTP/2 on a plain HTTP main listener.
// It requires WithHTTPHandler and WithoutInterceptors. The default still
// accepts HTTP/1.1 and h2c, and secondary listeners are unaffected.
func WithHTTP1Only() Option {
	return func(a *appConfig) { a.http1Only = true }
}

// WithHTTPWrap wraps the main port's handler. Repeated use composes rather than
// replaces: the middleware from the first call ends up innermost, so wraps nest
// in the order they were supplied. A silent last-one-wins would drop a security
// wrap a consumer believed was installed.
func WithHTTPWrap(mw func(http.Handler) http.Handler) Option {
	return func(a *appConfig) {
		prev := a.httpWrap
		if prev == nil {
			a.httpWrap = mw
			return
		}
		a.httpWrap = func(h http.Handler) http.Handler { return mw(prev(h)) }
	}
}

// WithResource registers a closer for a pool or other resource. On success New
// takes ownership. On failure the caller still owns all resources. Closers run
// once in reverse order after drain, before ordinary shutdown hooks. They share
// the hook deadline and must honour cancellation, even on a failed start.
func WithResource(closeFn func(context.Context) error) Option {
	return func(a *appConfig) { a.resources = append(a.resources, closeFn) }
}

// WithShutdownHook registers a hook to run in registration order after resources.
func WithShutdownHook(fn func(context.Context) error) Option {
	return func(a *appConfig) { a.shutdownFns = append(a.shutdownFns, fn) }
}

// WithServerOptions appends gRPC ServerOptions after the framework's own, so a
// consumer can add their own unary/stream interceptors (via
// grpc.ChainUnaryInterceptor / grpc.ChainStreamInterceptor) or a StatsHandler.
// Because gRPC chains interceptors in the order the options are applied,
// consumer interceptors run inside the fixed framework chain — after
// validation, before the handler, still within recover — leaving the
// eight-stage order untouched. Do not use grpc.UnaryInterceptor or
// grpc.StreamInterceptor here. WithInterceptors reserves both singleton slots
// so these options cannot wrap authentication and recovery.
//
// Transport-level options are the exception, and the distinction matters:
// external gRPC on the shared h2c port rides grpc-go's ServeHTTP handler mode
// (see mux.go), which builds its transport from the http.Request and never
// receives s.opts, so KeepaliveParams, KeepaliveEnforcementPolicy, MaxStreams
// and InitialWindowSize are inert there. They do take effect on the in-process
// loopback the gateway and MCP bridge dial, which uses grpc-go's own transport
// — so the same option is live on one surface and silently ignored on the
// other. A deployment that needs keepalive enforcement on its public gRPC
// surface has to split gRPC onto its own listener.
func WithServerOptions(opts ...grpc.ServerOption) Option {
	return func(a *appConfig) { a.extraServerOpts = append(a.extraServerOpts, opts...) }
}

// New builds an App. Exactly one of WithInterceptors or WithoutInterceptors is
// required: the chain is what makes the single port safe to expose, so New
// refuses to guess. A Set with a missing stage still panics — fail-loud.
func New(opts ...Option) (*App, error) {
	ac := &appConfig{}
	for _, o := range opts {
		o(ac)
	}
	// The governance chain is opt-out, never opt-miss. Omitting WithInterceptors
	// used to yield a server with no recover, auth, rate limit or validation, and
	// nothing said so — not a log line, and not the chain's own fail-loud panic,
	// which is unreachable when the Set is absent rather than incomplete.
	if ac.interceptors == nil && !ac.noInterceptors {
		return nil, fmt.Errorf("kernel: no interceptor chain: pass WithInterceptors(...) to install " +
			"the governance chain, or WithoutInterceptors() to serve without one")
	}
	if ac.interceptors != nil && ac.noInterceptors {
		return nil, fmt.Errorf("kernel: WithInterceptors and WithoutInterceptors are mutually exclusive")
	}
	if ac.httpHandlerCount > 0 {
		if ac.httpHandlerCount > 1 || ac.httpHandler == nil {
			return nil, fmt.Errorf("kernel: WithHTTPHandler requires exactly one non-nil handler")
		}
		if ac.gateway != nil || ac.mcp != nil {
			return nil, fmt.Errorf("kernel: WithHTTPHandler conflicts with WithGateway and WithMCPHandler")
		}
	}
	if ac.http1Only && (ac.httpHandler == nil || !ac.noInterceptors) {
		return nil, fmt.Errorf("kernel: WithHTTP1Only requires WithHTTPHandler and WithoutInterceptors")
	}
	if ac.cfg == nil {
		ac.cfg = &config.Config{Server: config.ServerConfig{
			Addr:            ":8080",
			ShutdownTimeout: 20 * time.Second,
			// ReadTimeout and WriteTimeout are 0 (disabled) for the same reason:
			// this one server multiplexes long-lived HTTP/2 streams, and both
			// deadlines are armed per-stream. WriteTimeout would kill a
			// server-stream (Health.Watch) or MCP SSE mid-response; ReadTimeout
			// (a one-shot per-stream timer, effectively a body-read deadline under
			// HTTP/2) would reset a slow client-streaming/bidi request whose body
			// spans more than the window. ReadHeaderTimeout still bounds the
			// header phase, so slow-loris protection is retained.
			ReadTimeout:             0,
			WriteTimeout:            0,
			IdleTimeout:             60 * time.Second,
			ReadHeaderTimeout:       5 * time.Second,
			GRPCFirstMessageTimeout: defaultGRPCFirstMessageTimeout,
		}}
	}
	if ac.cfg.Server.ShutdownTotalTimeout < 0 {
		return nil, fmt.Errorf("kernel: server.shutdown_total_timeout must not be negative")
	}
	if ac.cfg.Server.MaxHeaderBytes < 0 {
		return nil, fmt.Errorf("kernel: server.max_header_bytes must not be negative")
	}
	if ac.log == nil {
		ac.log = slog.Default()
	}

	proxies, err := clientip.Parse(ac.cfg.Server.TrustedProxies)
	if err != nil {
		return nil, fmt.Errorf("kernel: %w", err)
	}
	serverOpts := []grpc.ServerOption{}
	if ac.statsHandler != nil {
		serverOpts = append(serverOpts, grpc.StatsHandler(ac.statsHandler))
	}
	if ac.interceptors != nil {
		// grpc-go puts the singleton before every chain option, regardless of
		// option order. Reserve it for the first stage on each path.
		unary, stream := ac.interceptors.UnaryChain(), ac.interceptors.StreamChain()
		serverOpts = append(serverOpts,
			grpc.UnaryInterceptor(unary[0]), grpc.ChainUnaryInterceptor(unary[1:]...),
			grpc.StreamInterceptor(stream[0]), grpc.ChainStreamInterceptor(stream[1:]...),
		)
	}
	for _, opt := range ac.extraServerOpts {
		if opt == nil {
			return nil, fmt.Errorf("kernel: WithServerOptions requires non-nil options")
		}
	}
	// Chain options compose after the framework chain.
	serverOpts = append(serverOpts, ac.extraServerOpts...)

	for _, closeFn := range ac.resources {
		if closeFn == nil {
			return nil, fmt.Errorf("kernel: WithResource requires a non-nil closer")
		}
	}
	for _, fn := range ac.shutdownFns {
		if fn == nil {
			return nil, fmt.Errorf("kernel: WithShutdownHook requires a non-nil hook")
		}
	}
	slices.Reverse(ac.resources)
	a := &App{
		proxies:     proxies,
		cfg:         ac.cfg,
		log:         ac.log,
		health:      health.NewRegistry(),
		httpHandler: ac.httpHandler,
		httpOnly:    ac.httpHandler != nil && ac.noInterceptors,
		gateway:     ac.gateway,
		mcp:         ac.mcp,
		httpWrap:    ac.httpWrap,
		shutdownFns: append(ac.resources, ac.shutdownFns...),
		loopbackLis: bufconn.Listen(loopbackBufSize),
	}
	// Construct httpSrv here (its config is already known) so the field is
	// written once, before any goroutine. serve() only fills in the Handler.
	// This closes the data race with a concurrent, exported Shutdown and means a
	// Shutdown that wins the race still stops the server: http.Server.Shutdown
	// makes a later Serve return ErrServerClosed instead of serving forever.
	a.httpSrv = &http.Server{
		Protocols:         h2cProtocols(),
		MaxHeaderBytes:    ac.cfg.Server.MaxHeaderBytes,
		ReadTimeout:       ac.cfg.Server.ReadTimeout,
		WriteTimeout:      ac.cfg.Server.WriteTimeout,
		IdleTimeout:       ac.cfg.Server.IdleTimeout,
		ReadHeaderTimeout: ac.cfg.Server.ReadHeaderTimeout,
		// Pinned rather than left at zero so a future stdlib default change
		// cannot silently raise the header-count budget on the public port.
		MaxHeaderValueCount: http.DefaultMaxHeaderValueCount,
		// Likewise pinned: the per-connection stream budget is the only ceiling
		// on how many gRPC streams one client can hold open on the shared port,
		// and grpc-go's own MaxConcurrentStreams is inert in ServeHTTP mode.
		HTTP2: &http.HTTP2Config{MaxConcurrentStreams: maxConcurrentStreamsPerConn},
	}
	if ac.http1Only {
		a.httpSrv.Protocols.SetUnencryptedHTTP2(false)
	}
	// Build any secondary listeners (opt-in). Their http.Servers are allocated
	// here (Handler known); serve() binds and serves them, Shutdown stops them.
	adminSeen := false
	for _, spec := range ac.extraListeners {
		if !spec.admin && spec.lis == nil {
			return nil, fmt.Errorf("kernel: WithExtraListener requires a non-nil listener")
		}
		if spec.admin {
			if adminSeen {
				return nil, fmt.Errorf("kernel: WithAdminListener may be used at most once")
			}
			adminSeen = true
		}
		h := spec.handler
		if !spec.admin && h == nil {
			return nil, fmt.Errorf("kernel: extra listener requires a non-nil handler")
		}
		srv := &http.Server{
			Handler:             h,
			ReadHeaderTimeout:   adminReadHeaderTimeout,
			IdleTimeout:         adminIdleTimeout, // safe for any handler: only fires on an idle conn
			MaxHeaderValueCount: http.DefaultMaxHeaderValueCount,
		}
		if c := spec.config; c != nil {
			if c.ReadTimeout < 0 || c.WriteTimeout < 0 || c.ReadHeaderTimeout < 0 || c.IdleTimeout < 0 || c.MaxHeaderBytes < 0 {
				return nil, fmt.Errorf("kernel: extra listener timeouts and max header bytes must not be negative")
			}
			if c.ReadHeaderTimeout != 0 {
				srv.ReadHeaderTimeout = c.ReadHeaderTimeout
			}
			if c.IdleTimeout != 0 {
				srv.IdleTimeout = c.IdleTimeout
			}
			srv.ReadTimeout = c.ReadTimeout
			srv.WriteTimeout = c.WriteTimeout
			srv.MaxHeaderBytes = c.MaxHeaderBytes
		}
		if spec.admin {
			// The built-in admin health server serves short request/response
			// bodies, so it takes real read/write deadlines (unlike the main h2c
			// port, which must not deadline long-lived streams). A consumer's own
			// WithExtraListener handler may stream, so its read/write deadlines are
			// left to the caller.
			h = a.adminHealthHandler()
			srv.Handler = h
			srv.ReadTimeout = adminReadWriteTimeout
			srv.WriteTimeout = adminReadWriteTimeout
		}
		a.extraSrvs = append(a.extraSrvs, &extraListener{
			lis:   spec.lis,
			addr:  spec.addr,
			admin: spec.admin,
			srv:   srv,
		})
	}
	a.grpcSrv, err = newGRPCServer(serverOpts)
	if err != nil {
		return nil, err
	}
	grpc_health_v1.RegisterHealthServer(a.grpcSrv, a.health.GRPCHealthServer())
	if ac.cfg.Server.Reflection {
		// Reflection v1 serves live server state, so registering before domain
		// services are added still reflects them. Gated off by default because it
		// exposes the full schema on the shared gRPC/HTTP/MCP port.
		reflection.Register(a.grpcSrv)
	}
	return a, nil
}

// ServerOption is opaque. Translate only grpc-go's duplicate interceptor
// diagnostics into configuration errors. Other panics must remain visible.
func newGRPCServer(opts []grpc.ServerOption) (srv *grpc.Server, err error) {
	defer func() {
		if cause := recover(); cause != nil {
			switch cause {
			case "The unary server interceptor was already set and may not be reset.":
				err = errors.New("kernel: use grpc.ChainUnaryInterceptor with WithServerOptions")
			case "The stream server interceptor was already set and may not be reset.":
				err = errors.New("kernel: use grpc.ChainStreamInterceptor with WithServerOptions")
			default:
				panic(cause)
			}
		}
	}()
	return grpc.NewServer(opts...), nil
}

// SetGateway installs the HTTP/JSON gateway handler (built after service
// registration, so it is a setter rather than a New option). It panics if the
// app uses WithHTTPHandler or is already serving. The handler is read once
// at startup, so a later assignment would be ignored and race that read.
func (a *App) SetGateway(h http.Handler) {
	a.mustNotBeServing("SetGateway")
	a.gateway = h
}

// SetMCPHandler installs the MCP Streamable HTTP handler. Panics once serving,
// for the same reason as SetGateway.
func (a *App) SetMCPHandler(h http.Handler) {
	a.mustNotBeServing("SetMCPHandler")
	a.mcp = h
}

// mustNotBeServing enforces that the handler-shaping setters are called during
// assembly, matching the fail-loud style the interceptor chain already uses for
// a mis-assembled Set.
func (a *App) mustNotBeServing(what string) {
	if a.httpHandler != nil {
		panic("kernel: " + what + " conflicts with WithHTTPHandler")
	}
	if a.started.Load() {
		panic("kernel: " + what + " called after the app started serving")
	}
}

// Loopback returns an in-process client connection to this App's own gRPC
// server. Calls flow through the full interceptor chain, so the gateway and MCP
// bridge inherit auth/validation/etc. The server starts serving the loopback
// listener in Run.
func (a *App) Loopback() (*grpc.ClientConn, error) {
	a.loopbackMu.Lock()
	defer a.loopbackMu.Unlock()
	if a.loopbackClosed {
		// Refuse to create a connection that Shutdown has already passed, which
		// would otherwise leak (Shutdown won't see it).
		return nil, errors.New("kernel: app is shutting down")
	}
	if !a.loopbackInit {
		a.loopbackConn, a.loopbackErr = grpc.NewClient("passthrough:///gortexa-loopback",
			grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
				return a.loopbackLis.DialContext(ctx)
			}),
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithStatsHandler(otelgrpc.NewClientHandler()),
		)
		a.loopbackInit = true
	}
	return a.loopbackConn, a.loopbackErr
}

// GRPCServer returns the gRPC server for service registration.
func (a *App) GRPCServer() *grpc.Server { return a.grpcSrv }

// Health returns the health registry.
func (a *App) Health() *health.Registry { return a.health }

// Logger returns the app logger.
func (a *App) Logger() *slog.Logger { return a.log }

func (a *App) handler() http.Handler {
	var grpcH http.Handler
	if a.grpcSrv != nil && !a.httpOnly {
		grpcH = withFirstMessageDeadline(a.grpcSrv, firstMessageTimeout(a.cfg.Server.GRPCFirstMessageTimeout))
	}
	mux := a.httpHandler
	if mux == nil {
		mux = newMux(grpcH, a.mcp, a.gateway, http.HandlerFunc(a.handleHealthz), http.HandlerFunc(a.handleReadyz))
	} else if grpcH != nil {
		mux = dispatchGRPC(grpcH, mux)
	}
	if a.httpWrap != nil {
		mux = a.httpWrap(mux)
	}
	mux = a.proxies.Wrap(mux)
	// Even with h2c disabled, net/http passes the HTTP/2 connection preface
	// to the HTTP/1 handler as PRI *. Keep it outside application middleware.
	if a.httpOnly && !a.httpSrv.Protocols.UnencryptedHTTP2() {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.ProtoMajor != 1 {
				w.WriteHeader(http.StatusHTTPVersionNotSupported)
				return
			}
			mux.ServeHTTP(w, r)
		})
	}
	return mux
}

// h2cProtocols enables cleartext HTTP/2 (h2c) alongside HTTP/1.1 on one server,
// using the standard library's native support (Go 1.24+) rather than the
// deprecated golang.org/x/net/http2/h2c wrapper.
func h2cProtocols() *http.Protocols {
	p := new(http.Protocols)
	p.SetHTTP1(true)
	p.SetUnencryptedHTTP2(true)
	return p
}

func (a *App) handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"status": "ok"})
}

// handleReadyz serves the public port's readiness: the aggregate status only.
// The per-check inventory (dependency names and their live state) is served
// by the admin listener (handleReadyzDetailed); on the public port it told any
// unauthenticated caller what the service depends on and when it was degraded.
func (a *App) handleReadyz(w http.ResponseWriter, r *http.Request) {
	a.serveReadyz(w, r, false)
}

// handleReadyzDetailed is the admin listener's /readyz: status plus checks.
func (a *App) handleReadyzDetailed(w http.ResponseWriter, r *http.Request) {
	a.serveReadyz(w, r, true)
}

func (a *App) serveReadyz(w http.ResponseWriter, r *http.Request, detailed bool) {
	if a.health.Draining() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"status": "draining"})
		return
	}
	// Read one snapshot: a second pass (Overall + Snapshot) could observe a
	// different state and report a 'status' that contradicts 'checks'. It is the
	// shared, coalesced one, so a caller looping on this unauthenticated endpoint
	// cannot drive dependency pings at its own request rate.
	snap := a.health.CachedSnapshot(r.Context())
	overall := health.Healthy
	checks := make(map[string]string, len(snap))
	for name, st := range snap {
		if st > overall {
			overall = st
		}
		checks[name] = st.String()
	}
	code := http.StatusOK
	if !overall.Serving() {
		code = http.StatusServiceUnavailable
		// The 503 that takes a pod out of rotation wrote nothing anywhere, so the
		// operator paged by the load balancer had no server-side record of which
		// dependency went down or when. This is the one line that answers it,
		// logged on the transition only so a probe loop cannot flood the log.
		if a.notReady.CompareAndSwap(false, true) {
			a.log.WarnContext(r.Context(), "gortexa: readiness not serving",
				"status", overall.String(), "checks", checks)
		}
	} else {
		a.notReady.Store(false)
	}
	body := map[string]any{"status": overall.String()}
	if detailed {
		body["checks"] = checks
	}
	writeJSON(w, code, body)
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(body)
}

// Run starts the h2c listener and blocks until ctx is cancelled or the server
// stops. On cancellation it performs a graceful, bounded shutdown.
func (a *App) Run(ctx context.Context) error {
	if ctx.Err() != nil {
		return a.shutdown(context.Background(), false)
	}
	ln, err := listenTCP(ctx, a.cfg.Server.Addr)
	if err != nil {
		return a.bindFailure(ctx, err)
	}
	return a.serve(ctx, ln)
}

// Cancellation during name resolution is an ordinary stop. Preserve genuine
// bind errors even if a shutdown signal arrives at the same time.
func (a *App) bindFailure(ctx context.Context, err error) error {
	cancelled := ctx.Err() != nil && errors.Is(err, ctx.Err())
	shutdownErr := a.shutdown(context.Background(), false)
	if cancelled {
		return shutdownErr
	}
	return errors.Join(err, shutdownErr)
}

// serve runs against a provided listener (used by Run and by tests).
func (a *App) serve(ctx context.Context, ln net.Listener) error {
	a.started.Store(true)
	// An empty registry makes Overall report Healthy, so /readyz answers 200 with
	// nothing actually checked. That is the documented default — dependency
	// probes are the operator's to register — but it is worth one line at boot,
	// because the operator who never read that page is exactly the one shipping
	// a service whose readiness means nothing. Only emptiness is detectable: a
	// check that cannot fail is indistinguishable from one that simply passed.
	if len(a.health.Names()) == 0 {
		a.log.Warn("gortexa: no health checks registered; /readyz reports ready without probing anything")
	}
	// httpSrv was allocated in New(); only its Handler depends on gateway/mcp
	// (installed after New via SetGateway/SetMCPHandler), so set it here. Shutdown
	// never reads Handler, so this is race-free with a concurrent Shutdown.
	a.httpSrv.Handler = a.handler()
	a.log.Info("gortexa serving", "addr", ln.Addr().String())

	// Serve the in-process loopback so gateway/MCP forwarding flows through the
	// interceptor chain.
	go func() { _ = a.grpcSrv.Serve(a.loopbackLis) }()

	// errCh absorbs the Serve return of the main server plus every secondary
	// listener, so on shutdown their goroutines never block on an unread send.
	errCh := make(chan error, 1+len(a.extraSrvs))

	// Bind and serve any secondary listeners before the main port. A bind
	// failure here is fail-loud: tear down (which runs the shutdown hooks) and
	// return, exactly like a main-listener bind failure.
	for _, es := range a.extraSrvs {
		lis := es.lis
		if lis != nil && !es.claimed.CompareAndSwap(false, true) {
			continue // a concurrent Shutdown already closed it
		}
		if lis == nil {
			l, lerr := listenTCP(ctx, es.addr)
			if lerr != nil {
				// The main listener ln was opened by Run but is not yet handed to
				// httpSrv.Serve, so Shutdown (which only closes what Serve tracked)
				// would leak its fd — close it explicitly before bailing. Caller
				// listeners not yet served are closed by Shutdown.
				_ = ln.Close()
				return a.bindFailure(ctx, fmt.Errorf("kernel: bind extra listener %q: %w", es.addr, lerr))
			}
			lis = l
		}
		if es.admin {
			a.adminAddrMu.Lock()
			a.adminAddrV = lis.Addr()
			a.adminAddrMu.Unlock()
		}
		a.log.Info("gortexa serving extra listener", "addr", lis.Addr().String(), "admin", es.admin)
		go func(s *http.Server, l net.Listener) { errCh <- s.Serve(l) }(es.srv, lis)
	}

	go func() { errCh <- a.httpSrv.Serve(ln) }()

	select {
	case <-ctx.Done():
		return a.Shutdown(context.Background())
	case err := <-errCh:
		if err == http.ErrServerClosed {
			// A concurrent Shutdown closed the listener. Wait for it (shutdownOnce
			// blocks until the drain and flush hooks finish) and surface its
			// error, so Run never returns mid-drain.
			return a.Shutdown(context.Background())
		}
		// Serve failed (e.g. a late listener error). Tear down the loopback gRPC
		// server/conn and run the shutdown hooks before returning, so this exit
		// path doesn't leak the loopback goroutine or skip telemetry flush.
		_ = a.Shutdown(context.Background())
		return err
	}
}

// Shutdown gracefully stops the app. It is idempotent; every call waits for the
// first to finish and returns its result. By default, allow ShutdownDelay plus
// two ShutdownTimeout windows (drain and hooks). ShutdownTotalTimeout and
// the caller's deadline cap all three phases. Hooks run even on expiry and
// must respect their context. Blocking user code cannot be forcibly stopped.
// On entry the health registry starts draining: /readyz answers 503 and gRPC
// health reports NOT_SERVING, ending any Watch stream.
func (a *App) Shutdown(ctx context.Context) error {
	return a.shutdown(ctx, true)
}

// A failed bind never published the main listener. There is no readiness
// change to propagate, but resources and shutdown hooks still need draining.
func (a *App) shutdown(ctx context.Context, waitForProbes bool) error {
	a.shutdownOnce.Do(func() {
		if total := a.cfg.Server.ShutdownTotalTimeout; total > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, total)
			defer cancel()
		}
		a.health.Drain()
		// Pre-stop grace: stay reachable (answering 503 / NOT_SERVING) long
		// enough for load balancers to see the flip before the listener goes.
		if d := a.cfg.Server.ShutdownDelay; waitForProbes && d > 0 {
			timer := time.NewTimer(d)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
			}
		}
		tctx := ctx
		if a.cfg.Server.ShutdownTimeout > 0 {
			var cancel context.CancelFunc
			tctx, cancel = context.WithTimeout(ctx, a.cfg.Server.ShutdownTimeout)
			defer cancel()
		}
		if a.httpSrv != nil {
			if err := a.httpSrv.Shutdown(tctx); err != nil {
				// Graceful shutdown timed out (e.g. a hung MCP SSE stream that
				// never goes idle). Force-close so connections and their
				// goroutines don't leak — mirrors the grpcSrv.Stop fallback below.
				// Hitting the drain deadline is an outcome of a *bounded*
				// shutdown, not a failure of it, so it is logged rather than
				// returned: Run's documented caller treats any error as fatal and
				// exits non-zero, which would turn every rolling deploy that still
				// has a stream open into an apparent crash. shutdownErr stays
				// reserved for shutdown-hook (telemetry flush) failures.
				_ = a.httpSrv.Close()
				a.log.Warn("gortexa: drain deadline exceeded, force-closing", "error", err)
			}
		}
		// Stop secondary listeners the same way (Shutdown on a never-served
		// server is a safe no-op, covering a pre-serve exit). A caller-provided
		// listener serve() never handed to Serve is closed here, since no
		// http.Server tracks it.
		for _, es := range a.extraSrvs {
			if es.lis != nil && es.claimed.CompareAndSwap(false, true) {
				_ = es.lis.Close()
			}
			if err := es.srv.Shutdown(tctx); err != nil {
				_ = es.srv.Close()
				a.log.Warn("gortexa: extra listener drain deadline exceeded, force-closing", "error", err)
			}
		}
		// Close the loopback under the same lock that guards its creation, and
		// mark it closed so a concurrent Loopback() can't create a conn we miss.
		a.loopbackMu.Lock()
		a.loopbackClosed = true
		loopbackConn := a.loopbackConn
		a.loopbackMu.Unlock()
		if loopbackConn != nil {
			_ = loopbackConn.Close()
		}
		if a.grpcSrv != nil {
			// Drain in-flight RPCs gracefully, but fall back to a hard stop if
			// the bounded shutdown deadline expires.
			stopped := make(chan struct{})
			go func() {
				a.grpcSrv.GracefulStop()
				close(stopped)
			}()
			select {
			case <-stopped:
			case <-tctx.Done():
				// Hard-stop off this goroutine: grpc's Stop and GracefulStop share
				// one mutex that the abandoned GracefulStop holds while it waits on
				// still-running handlers, so calling Stop inline would block here
				// until those handlers return — turning the bounded shutdown into
				// an unbounded one and skipping the telemetry-flush hooks below.
				go a.grpcSrv.Stop()
			}
		}
		if a.loopbackLis != nil {
			_ = a.loopbackLis.Close()
		}
		// Run shutdown hooks (OTel trace/metric/log flush) with their own bounded
		// budget derived from the caller's ctx, not tctx — which the HTTP/gRPC
		// drain above may have already exhausted, leaving the flush no time.
		hookCtx := ctx
		if a.cfg.Server.ShutdownTimeout > 0 {
			var hookCancel context.CancelFunc
			hookCtx, hookCancel = context.WithTimeout(ctx, a.cfg.Server.ShutdownTimeout)
			defer hookCancel()
		}
		for _, fn := range a.shutdownFns {
			if err := fn(hookCtx); err != nil && a.shutdownErr == nil {
				a.shutdownErr = err
			}
		}
	})
	return a.shutdownErr
}
