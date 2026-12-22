// Package health provides a concurrency-safe three-state health registry
// (Healthy / Degraded / Unhealthy) and a bridge to the standard gRPC health
// protocol. Degraded is still considered serving; only Unhealthy is not.
package health

import (
	"context"
	"log/slog"
	"maps"
	"net"
	"net/netip"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/health/grpc_health_v1"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"

	"github.com/yshengliao/gortexa/observability"
)

// State is a component's health.
type State int

const (
	Healthy State = iota
	Degraded
	Unhealthy
)

func (s State) String() string {
	switch s {
	case Healthy:
		return "healthy"
	case Degraded:
		return "degraded"
	case Unhealthy:
		return "unhealthy"
	default:
		return "unknown"
	}
}

// Serving reports whether the state should accept traffic.
func (s State) Serving() bool { return s != Unhealthy }

// Check reports the current state of one component.
type Check func(ctx context.Context) State

// Ping adapts a context-aware probe such as sql.DB.PingContext or
// pgxpool.Pool.Ping. A failed or cancelled probe reports Unhealthy.
func Ping(probe func(context.Context) error) Check {
	return func(ctx context.Context) State {
		if probe == nil || ctx.Err() != nil || probe(ctx) != nil || ctx.Err() != nil {
			return Unhealthy
		}
		return Healthy
	}
}

// checkTimeout bounds a single check invocation. A check is expected to be
// fast; without a ceiling a blocking check (a DB/Redis ping with no internal
// deadline) would stall the serving Check RPC or a long-lived Watch stream for
// as long as the caller's own deadline allows. Snapshot runs checks
// concurrently, each under its own ceiling, so one slow check can't hold up the
// others. The check must honour the ctx it is given for the ceiling to take
// effect.
const checkTimeout = 5 * time.Second

// evalCheck runs one check under a bounded context so a hung check can't stall
// the caller. A panicking check reports Unhealthy: the metrics exporter calls
// checks from a bare goroutine, where an unrecovered panic kills the process.
func evalCheck(ctx context.Context, name string, c Check) (st State) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	defer func() {
		if p := recover(); p != nil {
			slog.ErrorContext(ctx, "health: check panicked", "check", name, "panic", p)
			st = Unhealthy
		}
	}()
	return c(ctx)
}

// Registry holds named checks and aggregates them.
type Registry struct {
	mu     sync.RWMutex
	checks map[string]Check
	gen    atomic.Uint64 // bumped by Register/Replace; invalidates evalSnap

	// evalMu guards the shared snapshot served by CachedSnapshot. Holding it
	// across the evaluation is deliberate: it coalesces all callers that arrive
	// in the same interval onto a single registry evaluation instead of one each.
	evalMu   sync.Mutex
	evalAt   time.Time
	evalGen  uint64
	evalSnap map[string]State

	drainOnce sync.Once
	drained   chan struct{}
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{checks: make(map[string]Check), drained: make(chan struct{})}
}

// Drain marks the server as shutting down. From then on the gRPC health service
// reports NOT_SERVING and ends every Watch stream, so a load balancer stops
// routing here and no health stream pins the graceful drain. It is idempotent.
func (r *Registry) Drain() { r.drainOnce.Do(func() { close(r.drained) }) }

// Draining reports whether Drain has been called.
func (r *Registry) Draining() bool {
	select {
	case <-r.drained:
		return true
	default:
		return false
	}
}

// Register adds a named check. A duplicate name panics: registration is
// boot-time and single-threaded, so a collision is a wiring mistake the
// operator should see at startup — silently overwriting leaves the losing
// dependency unmonitored while /readyz keeps answering 200 for the winner.
// Use Replace when substituting a check is the actual intent.
func (r *Registry) Register(name string, c Check) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, dup := r.checks[name]; dup {
		panic("health: duplicate check registered: " + name)
	}
	r.checks[name] = c
	r.gen.Add(1)
}

// Replace installs a check under a name that may already be taken. It is the
// explicit form of what Register used to do by accident.
func (r *Registry) Replace(name string, c Check) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.checks[name] = c
	r.gen.Add(1)
}

// Snapshot evaluates every check concurrently, each under its own checkTimeout.
func (r *Registry) Snapshot(ctx context.Context) map[string]State {
	r.mu.RLock()
	checks := make(map[string]Check, len(r.checks))
	maps.Copy(checks, r.checks)
	r.mu.RUnlock()

	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		out = make(map[string]State, len(checks))
	)
	for n, c := range checks {
		wg.Go(func() {
			st := evalCheck(ctx, n, c)
			mu.Lock()
			out[n] = st
			mu.Unlock()
		})
	}
	wg.Wait()
	return out
}

// CachedSnapshot returns a snapshot shared by every caller, re-evaluating it at
// most once per watchInterval. The unauthenticated probe surfaces (/readyz, the
// gRPC Check and Watch) serve from it: without sharing, each probe would drive
// a full registry evaluation — unbounded dependency work (a DB/Redis ping, per
// the checkTimeout note above) driven by callers the chain never admits or
// counts. The evaluation is detached from the caller's context so one caller
// disconnecting mid-evaluation cannot cancel the checks the others are waiting
// on; evalCheck still bounds each one. Register and Replace invalidate it. The
// returned map must not be modified.
func (r *Registry) CachedSnapshot(ctx context.Context) map[string]State {
	r.evalMu.Lock()
	defer r.evalMu.Unlock()
	gen := r.gen.Load()
	if r.evalSnap != nil && r.evalGen == gen && time.Since(r.evalAt) < watchInterval {
		return r.evalSnap
	}
	r.evalSnap = r.Snapshot(context.WithoutCancel(ctx))
	r.evalAt, r.evalGen = time.Now(), gen
	return r.evalSnap
}

// worst folds a snapshot to its worst state. An empty snapshot is Healthy.
func worst(states map[string]State) State {
	w := Healthy
	for _, s := range states {
		if s > w {
			w = s
		}
	}
	return w
}

// Overall returns the worst state across all checks. An empty registry is Healthy.
func (r *Registry) Overall(ctx context.Context) State {
	return worst(r.Snapshot(ctx))
}

// State evaluates a single named check. ok is false when no such check is
// registered (used to answer the gRPC health protocol's per-service queries).
func (r *Registry) State(ctx context.Context, name string) (state State, ok bool) {
	r.mu.RLock()
	c, ok := r.checks[name]
	r.mu.RUnlock()
	if !ok {
		return Healthy, false
	}
	return evalCheck(ctx, name, c), true
}

// Names returns the registered check names, sorted.
func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.checks))
	for n := range r.checks {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// GRPCHealthServer returns an adapter implementing grpc.health.v1.Health.
func (r *Registry) GRPCHealthServer() grpc_health_v1.HealthServer {
	return &grpcHealth{reg: r}
}

type grpcHealth struct {
	grpc_health_v1.UnimplementedHealthServer
	reg *Registry

	// watchers counts live Watch streams, bounded by maxWatchers.
	watchers atomic.Int64
	// perPeer counts live Watch streams per client address, bounded by
	// maxWatchersPerPeer, so one source cannot spend the whole global budget.
	perPeerMu sync.Mutex
	perPeer   map[string]int
}

func serving(s State) grpc_health_v1.HealthCheckResponse_ServingStatus {
	if s.Serving() {
		return grpc_health_v1.HealthCheckResponse_SERVING
	}
	return grpc_health_v1.HealthCheckResponse_NOT_SERVING
}

// statusFor resolves the serving status for a health request's service field
// over the shared snapshot: an empty service is the overall server health; a
// non-empty service names a registered check and is SERVICE_UNKNOWN if absent.
// A draining server is NOT_SERVING whatever its checks say.
func (g *grpcHealth) statusFor(ctx context.Context, service string) grpc_health_v1.HealthCheckResponse_ServingStatus {
	if g.reg.Draining() {
		return grpc_health_v1.HealthCheckResponse_NOT_SERVING
	}
	snap := g.reg.CachedSnapshot(ctx)
	if service == "" {
		return serving(worst(snap))
	}
	st, ok := snap[service]
	if !ok {
		return grpc_health_v1.HealthCheckResponse_SERVICE_UNKNOWN
	}
	return serving(st)
}

func (g *grpcHealth) Check(ctx context.Context, req *grpc_health_v1.HealthCheckRequest) (*grpc_health_v1.HealthCheckResponse, error) {
	st := g.statusFor(ctx, req.GetService())
	if st == grpc_health_v1.HealthCheckResponse_SERVICE_UNKNOWN {
		return nil, status.Error(codes.NotFound, "unknown health service")
	}
	return &grpc_health_v1.HealthCheckResponse{Status: st}, nil
}

// watchInterval is how often Watch re-evaluates health to detect a change.
const watchInterval = time.Second

// maxWatchers bounds concurrent Watch streams. Watch is deliberately exempt
// from auth and from load shedding — a probe has to answer while the server is
// shedding — so the chain's concurrency governor never sees these streams and
// health has to carry its own ceiling. It sits far above any real prober fleet,
// so it engages only when an anonymous caller is hoarding streams.
const maxWatchers = 1024

// maxWatchersPerPeer bounds the Watch streams one client address may hold.
// The global cap alone is a lever against other clients: Watch is
// unauthenticated and exempt from load shedding, so one source that fills the
// 1024 slots and sits on them makes every later Watch fail with
// ResourceExhausted, and a gRPC client using client-side health checking
// treats that as the backend being down. A fleet of probers behind one NAT is
// still far below this; only a hoarder reaches it. An IPv6 peer is keyed by
// its /64, as the rate limiter does.
const maxWatchersPerPeer = 64

// acquireWatcher claims a slot under both caps for the stream's peer, or
// reports which one refused. A stream with no network peer (an in-process
// caller) is subject to the global cap only.
func (g *grpcHealth) acquireWatcher(ctx context.Context) (release func(), err error) {
	if g.watchers.Add(1) > maxWatchers {
		g.watchers.Add(-1)
		return nil, status.Error(codes.ResourceExhausted, "too many health watchers")
	}
	key, ok := watcherPeerKey(ctx)
	if !ok {
		return func() { g.watchers.Add(-1) }, nil
	}
	g.perPeerMu.Lock()
	if g.perPeer == nil {
		g.perPeer = map[string]int{}
	}
	if g.perPeer[key] >= maxWatchersPerPeer {
		g.perPeerMu.Unlock()
		g.watchers.Add(-1)
		return nil, status.Error(codes.ResourceExhausted, "too many health watchers from this client")
	}
	g.perPeer[key]++
	g.perPeerMu.Unlock()
	return func() {
		g.perPeerMu.Lock()
		if g.perPeer[key] <= 1 {
			delete(g.perPeer, key) // never grows past the set of live peers
		} else {
			g.perPeer[key]--
		}
		g.perPeerMu.Unlock()
		g.watchers.Add(-1)
	}, nil
}

// watcherPeerKey derives the per-peer key from the stream's network peer: the
// host without its ephemeral port (so reconnecting does not mint a new key),
// IPv6 aggregated to its /64. ok is false when there is no network peer.
func watcherPeerKey(ctx context.Context) (key string, ok bool) {
	p, found := peer.FromContext(ctx)
	if !found || p.Addr == nil || p.Addr.Network() == "bufconn" {
		return "", false
	}
	host := p.Addr.String()
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	a, err := netip.ParseAddr(host)
	if err != nil {
		return host, true
	}
	a = a.Unmap()
	if a.Is4() {
		return a.String(), true
	}
	return netip.PrefixFrom(a.WithZone(""), 64).Masked().String(), true
}

func (g *grpcHealth) Watch(req *grpc_health_v1.HealthCheckRequest, stream grpc_health_v1.Health_WatchServer) error {
	release, err := g.acquireWatcher(stream.Context())
	if err != nil {
		return err
	}
	defer release()

	service := req.GetService()
	// -1 is an impossible ServingStatus, so the first evaluation always sends.
	last := grpc_health_v1.HealthCheckResponse_ServingStatus(-1)
	send := func() error {
		st := g.statusFor(stream.Context(), service)
		if st == last {
			return nil
		}
		last = st
		return stream.Send(&grpc_health_v1.HealthCheckResponse{Status: st})
	}
	if err := send(); err != nil {
		return err
	}
	ticker := time.NewTicker(watchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-stream.Context().Done():
			return nil
		case <-g.reg.drained:
			// Tell the watcher, then end the stream: a Watch open across
			// shutdown would otherwise hold the graceful drain for its whole
			// budget.
			return send()
		case <-ticker.C:
			if err := send(); err != nil {
				return err
			}
		}
	}
}

// StartMetricsExport records component health states every interval until ctx is
// cancelled. The goroutine exits on ctx.Done so it never outlives the server
// (goleak-safe); pass interval <= 0 for the 15s default.
func (r *Registry) StartMetricsExport(ctx context.Context, metrics *observability.GovernanceMetrics, interval time.Duration) {
	if metrics == nil {
		return
	}
	if interval <= 0 {
		interval = 15 * time.Second
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				snapshot := r.Snapshot(ctx)
				for component, state := range snapshot {
					// The state belongs in the value, never in an attribute: under
					// cumulative temporality the SDK re-exports every attribute set it
					// has ever seen, so a "state" label would leave one frozen series
					// per state a component ever reached and latch alerts forever.
					// One series per component keeps the last value current.
					metrics.HealthStateGauge.Record(ctx, int64(state), metric.WithAttributes(attribute.String("component", component)))
				}
			}
		}
	}()
}
