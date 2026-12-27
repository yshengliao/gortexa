# Changelog

All notable changes to this project are documented in this file. The format is
based on [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this
project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html)
(pre-1.0: a minor bump may break the API; every break is listed under
**Breaking**).

The `api/` module is versioned separately (`api/vX.Y.Z` tags); an entry that
touches it names the api version it needs.

## [Unreleased]

## [0.30.5] - 2026-12-27

### Security

- Update pgx to v5.14.1 in the framework and development tools. With
  `sslmode=verify-ca` and no configured root certificate, pgx now checks
  the database hostname against the server certificate
  ([CVE-2026-160082](https://github.com/jackc/pgx/security/advisories/GHSA-w722-7wvf-5whx)).
  If a connection stops working, use a hostname covered by the certificate
  and prefer `sslmode=verify-full`. The pool still uses the extended query
  protocol.
- Update grpc-gateway to v2.35.0 to limit memory use when parsing
  `Content-Type` parameters
  ([GHSA-q7q4-65hp-vgv3](https://github.com/grpc-ecosystem/grpc-gateway/security/advisories/GHSA-q7q4-65hp-vgv3)).

### Upgrade

- Rebuild and redeploy affected services. No schema migration or protobuf
  regeneration is required.

## [0.30.4] - 2026-12-25

### Fixed

- `gortexa create --framework-version` reports the project it built and
  no longer suggests changing to a temporary directory. Plain `create`
  still writes the next command to standard output.
- `gortexa bench --out` checks for an existing path or a missing parent
  before reading a baseline or starting the benchmarks. It still creates
  the output exclusively, so a file created during measurement is safe.

### Upgrade

- Install the new CLI in a separate directory to try these changes.
  Services using v0.30.3 can keep their current module version.

## [0.30.3] - 2026-12-25

### Fixed

- `kernel.New` rejects nil shutdown hooks before it takes ownership of
  resources. A nil hook could interrupt shutdown and skip later callbacks.
- `pgtest.Guard` validates the database name pattern before matching the
  entire name. A malformed pattern can no longer match a partial name.
- Client-visible authentication and validation messages now remain valid
  UTF-8 across gRPC, HTTP and MCP. Rejected authentication attempts use
  the original request context for the denial counter.
- In-memory entries expire at their deadline. Reads without a TTL still
  avoid reading the clock.
- Configuration validation rejects non-finite sampling ratios. The tracing
  sampler treats a directly supplied NaN as zero.

### Upgrade

- Omit unset shutdown hooks, use a finite `observ.sample_ratio` and check
  that test database patterns compile on their own and cannot match an
  empty string. No database migration is required.

## [0.30.2] - 2026-12-24

### Added

- `auth/passkey/ceremony` verifies account-bound WebAuthn registration
  and authentication. `passkey.NewSessions` supports session rotation,
  single-use step-up authorisation and account-wide invalidation.
- The storage crash recovery tests cover competing workers, pending work
  after a publisher crash and stale results on three table layouts.

### Upgrade

- Existing services need no schema changes. To adopt Passkeys, provision
  session storage separately from challenges. Verify enrolment and recovery
  independently. See [session and rollback requirements](README.md#passkey-sessions-in-v0302).
- `InvalidateAccount` clears sessions, including pending logins. It does
  not cancel ceremony tickets. Recheck the account revision and credential
  or enrolment grant in the transaction that saves the result.
- Use a DNS domain as the RP ID. Numeric host suffixes are rejected.
  Local development with `localhost` remains available.
- Test coverage uses PostgreSQL 18 streaming replication and Chrome’s
  virtual CTAP2 authenticator. Aurora PostgreSQL, Touch ID and physical
  security keys remain untested. Check the target platform and recovery
  policy before enabling production sign-in.

## [0.30.1] - 2026-12-24

### Added

- `pghealth.ReadReplica` checks a write marker and reads application data in
  one read-only snapshot. `FreshReplicaReadiness` fails closed.
- `storage.NewLeaseWorkflow` binds ownership and allowed transitions to a
  versioned claim. `outbox.NewMapped` supports existing event tables and
  optional delivery past parked messages.
- `auth/passkey.NewPostgresStore` stores single-use WebAuthn ceremony state.
  Applications still verify credentials and manage sessions.

### Fixed

- Joining a typed-nil `*apperr.Error` with a plain error no longer panics
  when gRPC, HTTP or MCP converts the result to a safe internal error.

### Upgrade

- All additions are opt-in. Keep the existing queue constructors unless
  every writer follows the new contract. Configure `SkipParked` consistently
  across dispatchers. One permissive worker can change delivery order for
  the whole table. Review the
  [rollout and rollback notes](README.md#upgrading-to-v0301).

## [0.30.0] - 2026-12-24

### Added

- `pghealth.ReplicaReadiness` requires a read-only session in recovery.
  `ReadinessFrom` accepts a store with `QueryRow`. Use `pglock.LockTx` to
  wait for an existing bigint advisory lock within a caller-owned transaction.
- `pgtest.GuardCluster` checks a direct fixture's port, cluster ID and writer
  role. `WithSchema` rolls back a schema and its contents after the test.
- Configure half-open concurrency and neutral business replies with
  `NewSingleAttemptClientWithBreaker`. `Preflight` checks admission without
  reserving a slot. `ReceiptMiddleware` distinguishes pending and conflicting
  requests. `outbox.Backlog` serves local counts with a freshness flag.
- Use `signature.BoundMessage` for an application-specific signing contract,
  `OperatorOnlyWithDenial` and `audit.WriteScoped` for access decisions, and
  `RecoverWithJSON` for a custom public error body.
- `envload.WithEmptyAsUnset` enables alias fallback on selected canonical
  keys. Secrets and unknown fields are rejected.

### Changed

- A single HTTP attempt that fails while acquiring its connection now
  reports `NotSent`. A lost reply after acquisition remains `Unknown`.
  No automatic retries were added.
- `gortexa upgrade` reports a missing Go executable directly and adds a
  diagnostic for missing sibling modules on failed upgrades.

### Upgrade

- Review how callers handle `NotSent` before switching. Preserve v1 and v2
  routes and receipt formats. Roll out new middleware per route only after
  clients understand its response codes. Drain workers before rollback.
  Retain nonces, pending receipts and unresolved outcomes. No schema or
  nested API module change is required. See [the migration notes](README.md#transaction-recovery-in-v0300).

## [0.29.10] - 2026-12-23

### Added

- Opt in to signed nonces with `signature.SignV2`, `NewV2` and a shared
  `ReplayGuard`. The PostgreSQL implementation requires an application
  migration. Existing v1 signatures and constructors remain unchanged.
- Adapt trusted verifiers with `signature.FromVerifier`. Count v2 denials
  through `OnFailure` and optional bounded SLI failure counters.
- Add `httpmw.FreshRequestID`, `ConcurrencyLimit` and `RecoverJSON` for HTTP
  ingress. The existing request ID and empty 500 defaults are unchanged.

### Upgrade

- Deploy the nonce table, then the v2 route and clients. Rebuild and sign
  each allowed retry with a fresh nonce and the same idempotency key.
  Disable legacy access to protected operations. Drain traffic before
  rollback and retain nonce rows and receipts. See [the guide](README.md#signed-attempts-with-replay-protection-v02910).

## [0.29.9] - 2026-12-23

### Added

- `audit.Write` writes one JSON line to an `io.Writer` and reports partial
  writes and sink errors. Existing `audit.Record` callers keep their slog
  behaviour. Neither API guarantees durable storage.

### Changed

- Refresh the Go 1.27.5 builder digest for the Debian OpenSSL update.
  The runtime image is unchanged.
- Document the single optional JWT audience and test both legacy constructors.
  Health checks now have regression tests for missing snapshot entries and
  failed stream sends. Resource deletion tests verify the error category.

## [0.29.8] - 2026-12-23

### Fixed

- The installer no longer writes persistent Go settings or prints private
  module patterns. It respects GOBIN and checks the local tag or branch and
  tool manifests when GORTEXA_REF is set. Use a fresh checkout if they differ.
- The quickstart isolates tools and the CLI from existing installations and
  binds the local prototype to loopback. Existing services keep their listener
  settings. To roll back, restore the previous PATH and GOBIN.
- CI verifies the linter archive, drops public checkout credentials and
  checks the generated service and MCP tools on release tags.


## [0.29.7] - 2026-12-22

### Fixed

- `gortexa check` now builds all packages from the module root before vet
  and race tests. This catches link failures outside the example directory.
- Build, vet and race checks use the module’s vendor tree when present.
  `gortexa upgrade` refuses to modify vendored projects even if
  `vendor/modules.txt` is missing. Review and refresh vendor files manually.

## [0.29.6] - 2026-12-22

### Changed

- Keep miniredis and its Lua dependency in a local Redis test module.
  Run `make test` for the complete suite. A root-only `go test ./...`
  no longer includes the Redis emulator tests.
- Compare public Go APIs against the preceding checkpoint and retain
  customisation and rollback tests before the proposed pre-1.0 freeze.
- Run vulnerability checks with the scanner pinned in the tools module.

## [0.29.5] - 2026-12-22

### Added

- Add a caller-owned PostgreSQL outbox with fenced delivery, optional
  ordering, bounded backoff, parked IDs, redrive and retention.
- Exercise signed replays, provider outages and lost replies with isolated
  command fixtures. Check the PostgreSQL identity before test setup.

## [0.29.4] - 2026-12-22

### Added

- Add opt-in per-instance HTTP counters and latency histograms, pool, worker
  and outbox gauges, and fixed-field audit events for signed operations.
- Configure both OTLP gRPC signals together. Check the trace in an isolated
  Jaeger instance and validate Prometheus exposition with promtool.

## [0.29.3] - 2026-12-22

### Added

- Worker heartbeat readiness, optional PostgreSQL writer and saturation
  probes, transaction advisory locks and shared work on dedicated sessions.
- Application environment loading with exact aliases, atomic groups and
  value-free source reports. Effective configuration fingerprints exclude
  credentials unless a comparison key is explicitly supplied.

## [0.29.2] - 2026-12-22

### Added

- Opt-in tenant and operator request signatures with key rotation and bounded
  body reads, plus scoped HTTP idempotency with fenced PostgreSQL claims.
- Migrate imports of these three subpackages explicitly, preserving other
  application import paths.

## [0.29.1] - 2026-12-22

### Added

- Opt-in single-attempt HTTP client with explicit outcome classification and
  a per-provider circuit breaker. Existing clients retain their defaults.
- PostgreSQL work leases, version-checked finalisation, status verification
  and bounded database retries. Applications supply their own table.

## [0.29.0] - 2026-12-22

### Added

- The CLI adds `update`, `outdated`, `upgrade`, `migrate`,
  `config validate`, `check`, `audit` and `bench`. Use a separate installation
  directory for custom CLI builds. Scaffold migration requires a pristine
  baseline commit and writes to a new directory.
- New projects can opt into a released module with `create --framework-version`.
  The default scaffold continues to embed its framework.

- `mq.ValidateTopicToken` checks a single component such as a tenant ID
  before subject assembly. `ValidateLiteralTopic` still accepts dotted subjects.
- The manual Performance workflow runs serial benchmarks including authenticated
  gRPC latency, concurrent writes, MCP negotiation and rate-limit identities.

### Changed

- The in-memory sample and newly generated services select IDs before cloning
  the requested page. Existing generated services keep their own logic.
- Rate limiting reads only the trusted peer metadata value on the gateway and
  uses native TCP addresses directly. MCP skips redundant JSON parsing.

### Breaking

- With the framework chain enabled, replace singleton gRPC interceptor
  options with grpc.ChainUnaryInterceptor or grpc.ChainStreamInterceptor.
  Startup rejects options that would wrap authentication and recovery.
- Redis rejects negative TTLs with InvalidArgument, matching the memory
  cache. Skip expired writes or delete the key explicitly. Use zero only
  for values that should persist.
- Extra listeners require an explicit handler. Pass a dedicated mux instead
  of relying on the process-wide default. Nil gRPC server options also fail
  during construction.

### Fixed

- CLI upgrades check staged and unstaged module changes in nested Git projects.
- MCP honours Accept weights, exclusions and repeated fields. A null method
  is an invalid request. Schema generation reports missing service descriptors
  and unsupported ListValue fields.
- Bind failures skip the readiness delay while still closing resources and
  running hooks. Cancellation during binding is a normal shutdown.
  In-process health watches share the global limit only.
- Missing JWT verifiers fail closed. Explicit gRPC Unknown statuses are neutral
  for circuit breaking. Ordinary Go errors still count as failures.
- A failed log sink no longer skips later sinks. Export diagnostics stay local.
- RESP accepts the full signed 64-bit range. Failed benchmarks fail the make target.
- The sample service rejects missing resource IDs before lookup or deletion.
  Resource tests now run independently. The installer recognises versioned
  development toolchains and future Go major versions.

- The sample server and runtime image use TLS for OTLP by default. For a
  local plaintext collector, set `GORTEXA_OBSERV__OTLP_INSECURE=true` for
  the local process only. Check existing YAML files when upgrading.
- Core NATS rejects cancelled or expired contexts before publishing or
  subscribing. Cancellation interrupts a flush even without a deadline.
  A flush error after enqueue leaves delivery uncertain.
- Compose mounts the Collector configuration at the contrib image's default
  path. The fast-burn rule uses `rpc_status_code`. Missing status labels and
  failed Collector scrapes raise separate warnings.

## [0.28.12] - 2026-12-22

### Fixed

- External gRPC streams keep the first-message deadline until the full
  five-byte prefix and declared payload arrive, including fragmented reads.
  Subsequent messages are unaffected.
- Concurrent JWKS lookups for an unknown key ID now wait for the in-flight
  refresh. Cached keys remain available while the issuer responds.

## [0.28.11] - 2026-12-22

### Added

- Configure the sample server through `server.rate_limit`,
  `server.circuit_breaker` and `server.load_shedding`. Defaults are unchanged.
- `kernel.WithResource` closes resources in reverse registration order after
  drain and before shutdown hooks, sharing the hook deadline. Adapt pool
  probes with `health.Ping`.
- `httpcompat.NewServeMuxWithErrorEnvelope` and `httpcompat.WriteError` let
  gateway and plain HTTP handlers wrap the same client-safe error body.

### Security

- DB spans omit SQL and driver error text by default. Dashboards using
  `db.statement` should count `db.query` spans instead. Opt in to SQL only
  for safe parameterised statements via `NewDBTracer(tp).WithStatement()`.
  This does not enable driver error text.
- Exclude local review notes from the Docker build context.

## [0.28.10] - 2026-12-21

### Added

- `kernel.WithHTTP1Only()` restricts a plain HTTP main listener to HTTP/1.
  The default still serves HTTP/1.1 and h2c. Wire tests cover header budgets
  and reject HTTP/2 prefaces before the application handler.
- `server.shutdown_total_timeout` optionally caps the combined pre-stop delay,
  drain and hook contexts. Zero keeps the previous per-phase deadlines.
- Compose `httpmw.RequestID`, `Tracing`, `AccessLog` and `Recover` on plain
  HTTP routes. Use `httpmw.RequestIDFrom` to read the validated ID.

### Changed

- Skills now live in `.agents/skills`. Claude Code uses individual links.
  Run `gortexa skills install --copy` where Git checks out symlinks as text.
  Installation stops on conflicting local content. Update scripts that
  reference `.skills`, `.codex/skills` or `.github/skills` to the shared path.

## [0.28.9] - 2026-12-21

### Added

- `kernel.WithHTTPHandler` gives an application all HTTP paths. Pair it with
  `WithoutInterceptors` for an HTTP-only main port or `WithInterceptors` to
  keep native gRPC. Private probes remain opt-in via `WithAdminListener`.
- `config.BuildForExternalAuth` validates application-authenticated services
  without requiring JWT credentials or an issuer. JWT defaults are unchanged.
- `server.max_header_bytes` sets the main HTTP header budget.
  `kernel.WithExtraListenerConfig` sets independent timeouts and header limits.
- `httpmw.AllowCIDRs` checks direct clients and trusted proxy chains. The
  consumer integration test exercises bearer authentication and CIDR checks
  over HTTP/1.1 and cleartext HTTP/2, including public and private probe paths.

## [0.28.8] - 2026-12-21

### Changed

- Runtime: update gRPC to v1.86.0 (#154) and golang-jwt/jwt/v5 to v5.4.0 (#155).
- Tools: update govulncheck to v1.11.0 (#153), the gRPC-Gateway generators to
  v2.35.0 (#156) and Buf to v1.76.0 (#158). Regenerate gateway handlers and
  OpenAPI from the unchanged proto contracts.
- Bindings: regenerate with protoc-gen-go v1.36.12 (#157, api/v0.28.1), then
  v1.37.0-rc.1 as required by Buf (#158, api/v0.28.2). Only generator comments
  changed in the API bindings. The framework and api module both retain the
  stable v1.36.12 protobuf runtime.

## [0.28.7] - 2026-12-21

### Added

- cache: TLS 1.2+ support for the `redis` cache driver via `rediss://` URLs
  and `cache.tls.{enabled,server_name,ca_file,insecure_skip_verify}`, wired
  through `internal/resp.Options.TLSConfig`. (#140)

- auth: opt-in `iat` validation (`auth.WithIssuedAt()`, `auth.WithMaxTokenAge()`,
  `NewVerifierWithOptions`, `NewKeySetVerifierWithOptions`) and matching
  `auth.require_iat` / `auth.max_token_age` configuration fields (default off for
  backward compatibility). (#141)

- server: opt in to per-client rate limiting behind trusted reverse proxies
  with `server.trusted_proxies`. The default still uses the direct peer.

### Security

- config: reject unknown auth options during loading, including misspelt
  `auth.audience` and single-underscore `GORTEXA_AUTH_*` settings.
- tracing: extract only W3C trace context on gRPC servers. Limit span strings
  to 1,024 code points and detach large MCP attributes from their source buffers.
- container: pin the non-root Distroless Debian 13 runtime with the
  DSA-6572-1 CA update and build with `-mod=readonly`.
- tools: update `github.com/google/cel-go` to v0.30.0 (GO-2026-6094).
- dev: pin Grafana 13.4.0 by digest and disable anonymous editing and viewing.
  Set `GORTEXA_GRAFANA_ADMIN_PASSWORD` to include Grafana in `make dev`.

## [0.28.6] - 2026-12-20

### Security

- toolchain: bump `go.mod` and `tools/go.mod` `toolchain` to `go1.27.5` and refresh
  the `deploy/Dockerfile` `golang:1.27.5` base image digest to pick up stdlib fixes
  (GO-2026-6859, GO-2026-7037, GO-2026-7038, GO-2026-7039, GO-2026-7049,
  GO-2026-7051, GO-2026-7052).
- deps: upgrade `golang.org/x/net` to `v0.64.0` (module GO-2026-7051, GO-2026-7052)
  and the OpenTelemetry group to `v1.48.0` / `otelhttp v0.73.0` / `otelgrpc v0.73.0` /
  `otelslog v0.21.1` / `otlploggrpc v0.24.0` (with `otel/sdk/log` graduating from
  `v0.22.0` to `v1.48.0`, eliminating GO-2026-6974 in both the root module and `tools/`).

### Changed

- deps: fold Dependabot updates for `koanf/parsers/dotenv` `v1.1.3` (#146),
  `alicebob/miniredis/v2` `v2.40.0` (#147), `nats-io/nats.go` `v1.55.0` (#148),
  `go.yaml.in/yaml/v3` `v3.0.6` (#145), `grpc-gateway/v2` `v2.34.0`, and
  `google.golang.org/grpc` `v1.85.0` (#150), updating `client/http_test.go` for
  `otelhttp v0.73.0`.
- ci: add a daily scheduled `vuln` job (`0 6 * * *`) in `.github/workflows/ci.yml`
  and guard `cd api` in `make vuln` so `make vuln` runs daily and also works in
  scaffolded projects without `api/`.

## [0.28.5] - 2026-11-08

Security patch release from the fifth independent review round: a
dependency audit plus a code review of every package, with 6 P1 (Medium) and
8 P2 (Low) findings fixed across #128–#138. Nothing in `api/` changed, so the
api module stays at `api/v0.28.0`. Companion documentation shipped in
gortexa-docs #27 (new limits and v0.28.5 pins), #28 (shutdown delay, readyz,
mq topics, AckWait), #29 (build fix) and #30 (Deployment → Security notes for
the informational findings). Follow-ups tracked as #140 (TLS for the redis
cache driver) and #141 (optional `iat` validation).

### Breaking

- kernel: the public port's `/readyz` body is now `{"status": ...}` only. The
  per-check inventory (`checks`, one entry per registered dependency with its
  live state) is served solely by the admin listener's `/readyz`
  (`kernel.WithAdminListener`); on the public port it listed every dependency
  by name and live state to unauthenticated callers. The `readiness not
  serving` log line still carries `checks`. (#138)

### Security

- cache: the in-memory backend is bounded by `cache.max_entries` (default
  100000; negative removes the bound). The default driver was an unbounded
  map, so a handler caching per-request-derived keys let a client grow the
  heap until OOM. A full cache evicts an existing entry (an expired one when
  found among the first few visited, otherwise an arbitrary one) to admit a
  new key; updating a live key never evicts. A negative TTL is refused as
  `InvalidArgument` instead of storing the entry forever. (#134)
- health: `Health.Watch` streams are also capped per client address (64;
  IPv6 keyed by its /64), under the existing global cap of 1024. Watch is
  unauthenticated and exempt from load shedding, so one source could fill
  every slot and sit on it, after which every other client's Watch failed
  with `ResourceExhausted` — which a gRPC client using client-side health
  checking reads as the backend being down. A stream with no network peer
  (an in-process caller) is subject to the global cap only. (#133)
- MCP: a JSON-RPC batch serves `tools/list` and `initialize` at most once
  each (further copies get a `-32600` element). Both are answered without
  Invoke, so the interceptor chain never governed them, and `tools/list`
  returns the whole catalogue: a batch of 100 was a ~45x unauthenticated
  response amplifier that re-marshalled every schema per element. The
  `tools/list` result is now serialized once. A string `id` longer than 256
  bytes is rejected like a numeric id longer than 32 characters, since the
  id is echoed and copied into a span attribute before the chain runs; the
  tracer provider also caps span attribute values at 4 KiB. (#132)
- interceptor: the validation cause the Logger records is bounded. The
  client-facing message was already capped at 10 violations / 512 bytes, but
  the full `*protovalidate.ValidationError` was still wrapped as the cause and
  rendered in the ERROR record one line per violation, so a request with a
  large repeated field produced a multi-megabyte log line per request. The
  cause is now the bounded rendering, and `error.cause` is truncated to 2 KiB
  for any wrapped error. (#131)
- auth: the JWKS refresh no longer runs under the key-set lock. A token
  naming an unknown kid triggers a refresh on the request path (once per 30s
  gap), and the HTTP fetch, bounded only by its 5s timeout, used to hold the
  mutex every other verification needs, so a slow issuer stalled all token
  checks, including those signed by known keys. The refresh gap is claimed
  under the lock, the fetch runs outside it, and concurrent callers are
  served from the current set meanwhile. (#130)
- kernel: external gRPC streams on the h2c port now have a first-message
  deadline (`server.grpc_first_message_timeout`, default 30s; negative
  disables). grpc-go's ServeHTTP mode reads the request message before the
  interceptor chain runs, so a client that sent HEADERS and nothing else held a
  handler goroutine that load shedding, rate limiting and auth never saw and
  that no server timeout ended (`read_timeout` is disabled by design,
  `idle_timeout` only fires on a stream-less connection). The deadline is
  cleared on the first body read, so slow bodies and long-lived streams are
  unaffected. The per-connection HTTP/2 stream budget is pinned to 250. (#129)
- Dependencies: `golang.org/x/net` v0.62.0 in the root module (GO-2026-6866,
  GO-2026-6860; `html` package, not reachable from gortexa). The `tools/`
  module moves to `golang.org/x/net` v0.62.0, `github.com/klauspost/compress`
  v1.20.3 and `golang.org/x/vuln` v1.9.0, closing 13 advisories that were
  reachable from the pinned dev tools (GO-2026-6617 HTTP/2 HPACK race,
  GO-2026-6865, and the Go 1.27.0/1.27.1 stdlib set). `tools/go.mod` now
  carries `toolchain go1.27.3` like the root module, so the dev tools build on
  the patched standard library (GO-2026-6809, GO-2026-6617). `api/go.mod` is
  left untouched: any change there is an api release, and the module has no
  reachable stdlib exposure. (#128)
- `make vuln` now also scans the `api/` module and the pinned tool binaries in
  `tools/` (`govulncheck tool`); previously only the root module was covered,
  which is why the tools advisories above went unnoticed by CI. (#128)
- mq: `Publish` on both drivers (and every JetStream topic) rejects a topic
  with a wildcard (`*`, `>`) or empty token as `InvalidArgument`; a topic
  built from request data could otherwise widen a subject. The core-NATS
  `Subscribe` deliberately still accepts wildcards. New
  `mq.ValidateLiteralTopic` exposes the check for request-derived topics. (#138)
- mq/jetstream: the consumer sets `AckWait` explicitly (30s) and the driver
  extends it (`InProgress`) every 15s while the handler runs, so a slow handler
  is not redelivered mid-flight and processed twice; the handler context is
  cancelled after 10 minutes so a hung handler cannot hold its ack-pending
  slot forever. (#138)
- kernel: see Breaking for the public `/readyz` body.
- config: a YAML integer that does not fit the target's sized integer field
  fails loading instead of being truncated (`db.max_conns: 4294967306` used
  to become 10 silently). `Secret` implements `encoding.TextMarshaler`, so
  yaml.v3, encoding/xml and encoding/csv emit the mask, not the raw value. (#137)
- MCP: `SetAllowedOrigins` swaps the browser-origin allowlist atomically; a
  reload after `Run` was a data race against every request and briefly
  rejected all browser origins. The default mask floor for
  `genai_capture_content` now covers the common spellings (access / refresh /
  id / api token, client secret, secret / private key, cookie, credentials,
  session id, password hash, x-api-key), and key folding also drops hyphens. (#137)
- cli: `gortexa create` no longer echoes `--repo` with embedded credentials
  to the console. (#137)
- apperr: the caller-provided message that `InvalidArgument` and
  `Unauthenticated` forward is capped at 4 KiB (rune-safe, marked). A handler
  embedding a request field in the message otherwise reflected an arbitrarily
  large value into the gRPC status trailer, the HTTP body and the MCP
  envelope. Applies to `*apperr.Error` and to a forwarded downstream status. (#136)
- storage: a typed-nil `*DBTracer` passed to `BuildPoolConfig`/`NewPool` is
  dropped instead of being wired into pgx, where it passed the interface
  nil-check and panicked on the first query. (#136)

### Added

- config: `server.shutdown_delay` (`ServerConfig.ShutdownDelay`, default `0s`)
  keeps the listener open, answering 503 / `NOT_SERVING`, between the
  readiness flip and the listener close, so load balancers observe the flip
  before connections are refused. It runs before the drain, so
  `shutdown_timeout` starts after it. (#138)
- mq: `ValidateLiteralTopic`. (#138)

### Changed

- interceptor: the circuit breaker treats gRPC codes it has no model for
  (`Aborted`, `ResourceExhausted`, `NotFound`, `Unknown`, `DataLoss`, …) as
  neutral instead of success, so they no longer reset the consecutive-failure
  counter and hide an outage. Failures remain `Unavailable`, `Internal` and
  `DeadlineExceeded`; a plain `error` still resolves to `Internal` and counts. (#136)

## [0.28.4] - 2026-11-04

### Breaking

- HTTP gateway: grpc-gateway v2.33.0 drops client-supplied `Grpc-Metadata-*`
  headers, including custom keys. Canonical `Authorization` and `X-Request-Id`
  headers continue to work. (#122)
- `apperr.Register`: a gRPC code may now be shared by several categories — the
  first registered owns it and the others travel across the loopback as an
  `ErrorInfo{Domain: "gortexa.apperr"}` status detail — instead of panicking on
  a duplicate code. Registering a category on `codes.OK` or `codes.Unknown` now
  panics. (#110)
- `(*apperr.Error).With` is copy-on-write: it returns a new `*Error` and leaves
  the receiver untouched, so code that called `err.With(k, v)` without using the
  result loses the field. (#110)
- MCP: `GET /mcp` answers `405 Method Not Allowed` (`Allow: POST`) instead of
  opening an idle SSE stream. (#110)
- MCP schema export: `OpenAISchema.Type` is now `any` (a string, or
  `["<type>","null"]` for nullable properties), `OpenAISchema.Enum` is `[]any`,
  and `GeminiSchema.AdditionalProperties` is removed (maps and Structs are
  described in prose for Gemini). (#110)
- `health.Registry`: new `Drain`, `Draining` and `CachedSnapshot`; `/readyz` and
  the gRPC health `Check`/`Watch` serve a shared snapshot re-evaluated at most
  once per watch interval, so a check's result is no longer fresh per probe.
  (#110)
- Rate limiter: IPv6 peers are keyed by their /64 (IPv4 and IPv4-mapped
  addresses as-is), and a full shard evicts a sampled least-recently-seen peer
  instead of rejecting the newcomer. (#110)
- sqlc `Querier` (`internal/storage/db`): `ListResources` takes a `page_token`
  (keyset pagination) and `UpdateResource` takes nullable arguments (a NULL
  leaves its column untouched), changing both parameter structs. (#110)
- `observability.SetupLogs` installs the logger it returns as the `slog`
  default. (#110)
- MCP: a request whose `MCP-Protocol-Version` header names an unsupported
  revision gets `400 Bad Request`, and JSON-RPC batches get `400` under
  2025-06-18 and later, which removed batching. Requests without the header are
  treated as 2025-03-26 and behave as before. (#112)

### Added

- `auth.NewJWKS`, `auth.NewStaticKeySet` and `auth.NewKeySetVerifier`: verify
  RS256 (RSA >= 2048) and ES256 (P-256) tokens by `kid` against a JWKS or a
  static key set. The JWKS fetch is https-only (http on loopback), capped and
  time-limited, refreshes on an unknown `kid` or after 15 minutes (at most once
  per 30s) and keeps the last good keys on failure. (#116)
- Config `auth.jwks_url` switches verification to the JWKS and makes
  `auth.jwt_secret` optional; `cmd/server` wires it. (#116)
- `scaffold` CI job: builds the CLI from the change, scaffolds a project from the
  checkout and runs its own gates, before and after `gortexa gen`. (#118)
- CI compatibility check: `gorelease` (pinned in `tools/go.mod`) compares the
  module against the latest release tag and fails a PR that breaks the API
  without a line under **Breaking** here. (#114)

### Changed

- MCP: supports revisions 2025-11-25 (now the default offered at
  `initialize`) and 2025-06-18 alongside 2025-03-26 and 2024-11-05, and
  validates the `MCP-Protocol-Version` header. (#112)
- Kernel shutdown drains readiness first (`/readyz` 503, gRPC health
  `NOT_SERVING`, `Watch` streams ended), concurrent `Shutdown` calls wait for
  the first, and each phase gets its own `ShutdownTimeout`. (#110)
- Health checks run concurrently under a per-check ceiling; a panicking check
  reports Unhealthy. (#110)
- OTel gRPC StatsHandler records unknown methods as `_OTHER` to bound metric
  cardinality; `log.level` also applies to the OTel log exporter. (#110)
- MCP tool schemas: properties not marked `ai_field.required` are nullable for
  OpenAI strict mode; tool names follow the MCP/OpenAI/Gemini intersection. (#110)
- JetStream bounds redelivery (max deliveries, growing back-off, InvalidArgument
  is terminal) and both NATS drivers log handler failures. (#110)
- `gortexa create` runs `go mod tidy` and `gofmt` on the scaffold and redacts
  credentials from the recorded source URL; `gortexa gen` rejects domain and
  entity names Go would treat specially. (#110, #118)
- The `gortexa:import` marker now ends the import block so inserted imports stay
  goimports-clean; scaffolds with the older layout keep working. (#118)

### Fixed

- `cmd/server`: exempt only the exact `grpc.health`/`grpc.reflection` services
  from auth, closing a bypass for user services in those namespaces. (#110)
- `apperr`: context cancellation and deadline errors map to Canceled and
  DeadlineExceeded instead of Internal; custom categories survive the loopback.
  (#110)
- HTTP gateway no longer forwards gRPC trailers, drops inbound
  `traceparent`/`tracestate`/`baggage` metadata, and CORS always sets
  `Vary: Origin` with an allowlist. (#110)
- Circuit breaker counts only calls admitted into the current closed episode.
  (#110)
- In-memory cache returns Unavailable after `Close`, matching Redis;
  `client.NewHTTPClient` defaults a negative timeout to 30s; the RESP client
  bounds bulk allocations. (#110)
- Config: comma lists are trimmed; a malformed dotenv file no longer echoes its
  contents in the error. (#110)
- `auth.Sign` rejects a non-positive TTL. (#110)
- CI catches an untidy `go.mod` and guards the api module steps; SLO alert and
  dev compose exposure fixed. (#110)

### Security

- Disable MPTCP on framework-created main and admin listeners, even when enabled
  by `GODEBUG`, to mitigate the demonstrated CVE-2026-98432 exploit. A patched
  Linux host kernel is still required; caller-provided listeners remain the
  caller's responsibility.
- Pin Go 1.27.3 and update `golang.org/x/net` to v0.60.0 to pick up the
  standard-library and HTTP/2 security fixes required by `govulncheck`. (#124)
- Closed the `grpc.*` namespace auth bypass, stopped leaking gRPC trailers and
  trusted trace baggage over HTTP, removed the unauthenticated MCP SSE stream,
  and kept dotenv secrets and URL credentials out of errors and manifests.
  (#110)

### Dependencies

- `google.golang.org/grpc` 1.83.1 → 1.83.2 in `tools/` (#117)
- `golang.org/x/time` 0.15.0 → 0.16.0 (#109)
- `buf.build/gen/go/bufbuild/protovalidate/protocolbuffers/go` →
  1.36.12-20260825204119-511051f7f437.2 (#108)
- `github.com/alicebob/miniredis/v2` 2.38.0 → 2.39.0 (#107)
- `github.com/knadh/koanf/parsers/dotenv` 1.1.1 → 1.1.2 (#106)
- `github.com/knadh/koanf/parsers/yaml` 1.1.0 → 1.1.1 (#105)
- Added `golang.org/x/exp/cmd/gorelease` to `tools/go.mod` (#114)

## [0.28.3]

Released 2026-09-06. Earlier history is in the
[GitHub releases](https://github.com/yshengliao/gortexa/releases) and the tag
compare links below.

[Unreleased]: https://github.com/yshengliao/gortexa/compare/v0.30.2...HEAD
[0.30.2]: https://github.com/yshengliao/gortexa/compare/v0.30.1...v0.30.2
[0.30.1]: https://github.com/yshengliao/gortexa/compare/v0.30.0...v0.30.1
[0.30.0]: https://github.com/yshengliao/gortexa/compare/v0.29.10...v0.30.0
[0.29.10]: https://github.com/yshengliao/gortexa/compare/v0.29.9...v0.29.10
[0.29.9]: https://github.com/yshengliao/gortexa/compare/v0.29.8...v0.29.9
[0.29.8]: https://github.com/yshengliao/gortexa/compare/v0.29.7...v0.29.8
[0.29.7]: https://github.com/yshengliao/gortexa/compare/v0.29.6...v0.29.7
[0.29.6]: https://github.com/yshengliao/gortexa/compare/v0.29.5...v0.29.6
[0.29.5]: https://github.com/yshengliao/gortexa/compare/v0.29.4...v0.29.5
[0.29.4]: https://github.com/yshengliao/gortexa/compare/v0.29.3...v0.29.4
[0.29.3]: https://github.com/yshengliao/gortexa/compare/v0.29.2...v0.29.3
[0.29.2]: https://github.com/yshengliao/gortexa/compare/v0.29.1...v0.29.2
[0.29.1]: https://github.com/yshengliao/gortexa/compare/v0.29.0...v0.29.1
[0.29.0]: https://github.com/yshengliao/gortexa/compare/v0.28.12...v0.29.0
[0.28.12]: https://github.com/yshengliao/gortexa/compare/v0.28.11...v0.28.12
[0.28.11]: https://github.com/yshengliao/gortexa/compare/v0.28.10...v0.28.11
[0.28.10]: https://github.com/yshengliao/gortexa/compare/v0.28.9...v0.28.10
[0.28.9]: https://github.com/yshengliao/gortexa/compare/v0.28.8...v0.28.9
[0.28.8]: https://github.com/yshengliao/gortexa/compare/v0.28.7...v0.28.8
[0.28.7]: https://github.com/yshengliao/gortexa/compare/v0.28.6...v0.28.7
[0.28.6]: https://github.com/yshengliao/gortexa/compare/v0.28.5...v0.28.6
[0.28.5]: https://github.com/yshengliao/gortexa/compare/v0.28.4...v0.28.5
[0.28.4]: https://github.com/yshengliao/gortexa/compare/v0.28.3...v0.28.4
[0.28.3]: https://github.com/yshengliao/gortexa/compare/v0.28.2...v0.28.3
