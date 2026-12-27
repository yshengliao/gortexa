# Gortexa

[![Go](https://img.shields.io/badge/Go-1.27-00ADD8?logo=go&logoColor=white)](https://go.dev/)
[![Docs](https://img.shields.io/badge/docs-gortexa.sheng.page-2563EB)](https://gortexa.sheng.page)
[![Status](https://img.shields.io/badge/status-active-brightgreen)](#)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)
[![AI generated](https://img.shields.io/badge/AI%20generated-Mythos%205.1%20%7C%20Fable%205.1%20%7C%20Opus%204.8%20%7C%20Gemini%203.1%20Pro%20%7C%20Codex%205.5-8A2BE2)](#provenance)

A contract-first, batteries-included **gRPC framework** for Go 1.27. Protobuf is
the single source of truth; **one h2c port** multiplexes three protocols:

- **gRPC** (native, over cleartext HTTP/2)
- **HTTP/JSON** via grpc-gateway (`google.api.http` annotations)
- **MCP** (Model Context Protocol, Streamable HTTP; revisions 2025-11-25,
  2025-06-18, 2025-03-26 and 2024-11-05) for AI agents

…all sharing one interceptor chain, one error model, and one auth path.

**Documentation: [gortexa.sheng.page](https://gortexa.sheng.page)** — quickstarts, concepts, configuration, and per-component usage after `go get` ([Components](https://gortexa.sheng.page/components/)).

## Highlights

- **Single-port multiplexing** — Content-Type / path dispatch on native h2c
  (`http.Server.Protocols`, no deprecated `x/net/h2c`). External gRPC rides
  grpc-go's `ServeHTTP` handler mode (Go's HTTP/2 stack), which upstream marks
  Experimental — a few transport-level features differ from a dedicated gRPC
  port. Split gRPC onto its own listener (e.g. cmux) if you need grpc-go's full
  transport semantics on the external surface.
- **Fixed-order interceptor chain** (recover → request-id → logger → load-shed →
  rate-limit → circuit-breaker → auth → validation), fail-loud if incomplete.
  OTel is a `StatsHandler`, covering unary **and** streaming. The order is fixed,
  but the auth stage is pluggable: set `interceptor.Config.Verifier` for the
  built-in JWT (HS256 with `auth.jwt_secret`, or RS256/ES256 against the
  issuer's JWKS with `auth.jwks_url`), or `Config.Authenticator` (an
  `auth.Authenticator`) for static bearer / mTLS / API-key. Add your own interceptors with
  `kernel.WithServerOptions(grpc.ChainUnaryInterceptor(...))` or
  `grpc.ChainStreamInterceptor`. With the stock chain enabled, singleton interceptor options are rejected at startup.
- **One error model, three transports** — a single mapping table drives gRPC
  status, HTTP status, and MCP error envelopes. Only invalid-argument and
  unauthenticated errors forward their message; everything else surfaces a
  registry-safe message, and internal causes never leak.
- **AI-skills layer** — `gortexa.ai.v1` annotations → provider-neutral IR →
  MCP / OpenAI-strict / Gemini tool schemas (golden-locked). The MCP bridge
  dispatches `tools/call` back through the **full interceptor chain** via an
  in-process loopback, so AI calls inherit auth/validation.
- **Batteries** — config (layered, fail-loud, masked secrets),
  3-state health → gRPC Health, slog + OTLP, a PgBouncer-safe pgx pool + sqlc,
  and pluggable cache / MQ abstractions. The cache defaults to a process-local
  in-memory backend (no external service; `cache.driver: redis` opts in to a
  distributed cache, served by a small in-tree zero-dependency RESP client with
  optional TLS via `rediss://` or `cache.tls`);
  MQ is NATS — core (default, at-most-once) or JetStream
  (`mq.driver: jetstream`; durable, at-least-once with redelivery on handler
  error, so handlers must be idempotent). Delivery semantics are uniform:
  `mq.group_id` empty (default) fans out, non-empty load-balances (queue
  group / durable consumer); `mq.url` accepts a comma-separated server list.

## Quickstart

In an empty directory, run `bash --noprofile --norc` on its own first. A failed check exits this child shell. Install Git, curl, OpenSSL and jq first. A direct `go install` can overwrite a customised CLI without a backup. These steps put the CLI and tools in a new directory. Keep the same shell open for the rest of this guide.

```bash
set -euo pipefail
GORTEXA_VERSION="v0.30.5"
export GOTOOLCHAIN=auto
work=$(mktemp -d "$HOME/gortexa.XXXXXXXX")
git clone --depth 1 --branch "$GORTEXA_VERSION" https://github.com/yshengliao/gortexa.git "$work/src"
git -C "$work/src" rev-parse HEAD
cat "$work/src/install.sh"
```

Compare the commit with the [release tag](https://github.com/yshengliao/gortexa/tree/v0.30.5) and review the installer before continuing. It checks the local tag and tool manifests. Its Go proxy settings apply only to the installer process. It leaves persistent Go settings alone. The installer uses proxy.golang.org with direct fallback and sum.golang.org. If policy requires an internal mirror, replace the installer step with `go -C "$work/src/tools" install tool` under your approved Go settings.

```bash
mkdir "$work/bin"
export GOBIN="$work/bin"
(cd "$work/src" && GORTEXA_REF="$GORTEXA_VERSION" bash install.sh)
go install github.com/yshengliao/gortexa/cmd/gortexa@"$GORTEXA_VERSION"
export PATH="$GOBIN:$PATH"
test "$(command -v gortexa)" = "$GOBIN/gortexa"
gortexa version
gortexa doctor
```

Use `echo "$GOBIN"` to find the directory to add to your PATH if you want to use these binaries in future sessions.

Scaffold a project, generate a CRUD API, and run it on one h2c port (`:8080`):

```bash
gortexa create myapp --module github.com/me/myapp --ref "$GORTEXA_VERSION"
cd myapp
gortexa gen billing/v1 Invoice
export GORTEXA_SERVER__ADDR=127.0.0.1:8080
export GORTEXA_AUTH__JWT_SECRET="$(openssl rand -hex 32)"
gortexa run
```

Or work in this repo directly with `make` (`bootstrap` installs the pinned toolchain; `gen` runs buf lint → breaking → generate; `test` runs race tests with in-process fakes):

```bash
make bootstrap
make gen
make test
GORTEXA_SERVER__ADDR=127.0.0.1:8080 GORTEXA_AUTH__JWT_SECRET="$(openssl rand -hex 32)" make run
```

Then, against the running server (health is open; `/v1/resources/x` returns 401 — auth is shared with gRPC):

```bash
curl 127.0.0.1:8080/healthz
curl -XPOST 127.0.0.1:8080/mcp -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'
curl 127.0.0.1:8080/v1/resources/x
```

## Use as a module

Choose one set of commands. For a new project, start in an empty directory
and replace `example.com/myservice` with your module path.

```bash
go mod init example.com/myservice
go get github.com/yshengliao/gortexa@v0.30.5
```

Use this command only to add Gortexa for the first time. For an existing dependency, preview `gortexa upgrade --dry-run --to v0.30.5` instead. If you vendor dependencies, save local edits, run `go mod vendor` in a clean copy after adding imports and review the diff.

```bash
go get github.com/yshengliao/gortexa@v0.30.5
```

Save the example as `main.go` in the new project's root or a fresh directory
such as `cmd/demo` in an existing project. It serves gRPC health checks,
`/healthz` and `/readyz` on one h2c port without code generation, a gateway
or an MCP bridge. Keep this example on a private port. `kernel.New` requires
an explicit interceptor policy. Switch to `WithInterceptors` to enable the
eight-stage chain before registering application services.

```go
package main

import (
	"context"
	"log"
	"os/signal"
	"syscall"

	"github.com/yshengliao/gortexa/config"
	"github.com/yshengliao/gortexa/health"
	"github.com/yshengliao/gortexa/kernel"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// Local health demo only. No authentication or validation interceptors.
	cfg, err := config.BuildForExternalAuth(config.WithEnviron(func() []string {
		return []string{"GORTEXA_SERVER__ADDR=127.0.0.1:8080"}
	}))
	if err != nil {
		log.Fatal(err)
	}
	app, err := kernel.New(kernel.WithConfig(cfg), kernel.WithoutInterceptors())
	if err != nil {
		log.Fatal(err)
	}
	app.Health().Register("self", func(context.Context) health.State { return health.Healthy })

	if err := app.Run(ctx); err != nil {
		log.Fatal(err)
	}
}
```

In the directory containing the new `main.go`, fetch the packages it imports.

```bash
go get .
```

Return to the module root and review `go.mod` and `go.sum`. If you use
`vendor/`, refresh it with `go mod vendor` in a clean checkout and inspect
the diff. Build and test the whole module to catch errors outside the example.

```bash
go build ./...
go test ./...
```

Choose packages to suit your service.

- **Non-AI service**: `config.MustBuild` for layered config, `interceptor.NewSet`
  for the governed chain, `httpcompat` for the grpc-gateway mux, `apperr` for
  the three-transport error model, and `mq` / `cache` / `storage` / `client`
  as batteries. See `cmd/server/main.go` for the full wiring, and
  [gortexa.sheng.page/components](https://gortexa.sheng.page/components/) for
  each package's purpose, import path and a minimal example.
- **AI service**: annotate your protos with the gortexa.ai.v1 annotations (their Go
  bindings ship in the companion `github.com/yshengliao/gortexa/api` module) and
  wire `mcp.NewBridge` to expose the annotated RPCs as MCP tools behind the same
  interceptor chain.

Notes:

- A project created by `gortexa create` contains the framework source under its
  own module path, but it no longer conflicts with the published one. The
  gortexa.ai.v1 annotations are not copied: they come from the small
  `github.com/yshengliao/gortexa/api` module that both the project and the
  framework depend on, so the descriptor is registered exactly once. The sample
  service is moved into the project's own proto namespace (`<project>.resource.v1`
  at `proto/<project>/resource/v1`) rather than the layout's `resource.v1`, so two
  projects — or a project and the framework's own sample — can be linked into one
  binary. Both used to panic at init: protobuf's global registry is keyed on the
  proto file path and package, neither of which the module rewrite changes.
- Depending on the framework is therefore safe, but remember what the project
  already has: it carries its own copy of the framework packages, so importing
  `github.com/yshengliao/gortexa/...` as well gives you two independent copies of
  that code. Reach for it when you want something your copy does not have.
- Pair versions: a `gortexa` CLI ≥ v0.28 generates code for projects scaffolded
  from ≥ v0.28 (and vice versa). The framework package layout changed in v0.27,
  and v0.28 moved the annotations bindings into the api module and namespaced the
  sample. A project records what it was scaffolded from in
  `.gortexa/project.json`; `gortexa doctor` prints it, and `gortexa gen` reads the
  proto namespace from it — a project without that file predates v0.28 and keeps
  the flat proto layout its existing services already use.

## Developer CLI

`gortexa` (in `cmd/gortexa`) makes the framework batteries-included:

| Command | What |
|---|---|
| `gortexa create <path>` | Scaffold a new project (clone the layout, rewrite the module path). |
| `gortexa gen <domain>/<v> [Entity]` | Generate a CRUD API end-to-end: proto + logic stub + server wiring, then regenerate. |
| `gortexa regen` | Regenerate from proto (buf lint → breaking → generate). |
| `gortexa run` | Build and run the dev server. |
| `gortexa export --format=mcp\|openai\|gemini` | Export the project's `gortexa.ai.v1` tool schemas as provider-ready JSON. |
| `gortexa tools install` / `sync` | Install / re-pin the dev toolchain (`tools/go.mod` directives). |
| `gortexa skills install` / `list` | Wire the AI-assist skills into Claude/Codex/Copilot/Antigravity. |
| `gortexa doctor` | Check the Go toolchain and proto tools. |

### Maintenance commands since v0.29.0

If you use a customised CLI, keep it in its current directory. Install the
new CLI in a separate directory and check its version before migration.

```sh
cli_dir=$(mktemp -d) || exit 1
GOBIN="$cli_dir" go install github.com/yshengliao/gortexa/cmd/gortexa@v0.30.5
export PATH="$cli_dir:$PATH"
gortexa version
```

| Command | Scope |
|---|---|
| `gortexa update --check` | Show the CLI target. Use a fresh `GOBIN` for parallel installations. Explicit `--replace` retains the installed binary as `.previous` and refuses an existing backup or symlink. |
| `gortexa outdated --all-modules` | Query available Go updates in the project, api and tools. `--json` streams Go module objects. |
| `gortexa upgrade --dry-run --to v0.30.5` | Build the application or library and compile tests with temporary module files. Tests are not executed. Omit `--dry-run` to apply changes to go.mod and go.sum, including transitive dependencies. |
| `gortexa migrate --dry-run --to v0.30.5` | Plan conversion of a copied scaffold. Supply the original scaffold commit with `--baseline` to check for changes. |
| `gortexa config validate --file etc/config.yaml` | Check effective framework settings. Only use `--external-auth` for application-owned authentication. |
| `gortexa check` | Check tidy diffs, build from the module root, run vet and race tests. Add `--audit` or `--integration` as needed. Use isolated test services for integration tests. |
| `gortexa audit --scan symbol` | Run govulncheck on the selected project. Package and module scans have broader scope than reachable calls. |
| `gortexa bench --scenario http --out before.txt` | Save raw timings. Compare a subsequent run with `--compare before.txt --ci --report markdown`. |

From v0.29.7, `gortexa check` builds all packages in the selected module
even when invoked from `cmd/demo`. Run it separately for independent modules.
If the module has a `vendor/` directory, the build, vet and race tests use
`-mod=vendor`. A successful `-mod=readonly` build ignores that directory.
`upgrade` leaves vendored projects to their maintainers. Preserve any local
vendor changes before regenerating dependencies in a clean checkout.
Review the diff and run the project's normal build and tests.

Run `upgrade` at the module root. Review workspace overrides before using
`GOWORK=off`. Outside Git, local edits cannot be detected. Commit or preserve local edits to
`go.mod` and `go.sum` first, including in a monorepo. Keep a copy of both
files outside the module if you do not use version control. The two files are
published separately. If an upgrade is interrupted, restore both from the
same revision before retrying. Rebuild and test with your deployment tags.

For a new service, `gortexa create shop --framework-version v0.30.5` opts into
the published module. Plain `create` keeps the embedded framework. For an
existing scaffold, install the matching tagged tools, use a clean standalone Git root and the full ID of a trusted,
unmodified scaffold commit. Keep the original checkout for rollback.

```sh
gortexa migrate --baseline "$PRISTINE_COMMIT" --to v0.30.5 --dry-run
gortexa migrate --baseline "$PRISTINE_COMMIT" --to v0.30.5 --out ../shop-next
(cd ../shop-next && gortexa check)
```

The new checkout has its own Git history. Migration copies tracked application
files, rewrites Go imports and regenerates bindings. It excludes ignored files
and replaces embedded runtime packages with the module. Review the printed
paths, port local forks separately and restore environment settings securely.
An incorrect baseline can hide earlier customisations. If you cannot identify
a pristine revision, keep the scaffold and migrate manually. Verify application
behaviour before switching over. For a module upgrade, review both module
files and run the service tests before deployment. Preserve the previous
module files together for rollback. Avoid `gen --force` on customised logic.

## Layout

| Path | What |
|---|---|
| `proto/` | Proto SSOT (`resource/v1`, `gortexa/ai/v1`). Edit here, then `make gen`. In a scaffolded project the sample lives under the project's namespace instead. |
| `gen/` | Generated code — **never hand-edit**, produced by `make gen`. Committed so the published module is self-contained for consumers; CI guards drift. |
| `api/` | The `github.com/yshengliao/gortexa/api` module: the generated gortexa.ai.v1 bindings, and nothing else. Separate so a project and the framework share one copy of the annotations descriptor instead of each registering their own. `gortexa create` prunes it and depends on it. |
| `apperr/ auth/ cache/ client/ config/ health/ httpcompat/ interceptor/ kernel/ mcp/ mq/ observability/ storage/ testutil/` | Importable framework packages (`go get github.com/yshengliao/gortexa`). |
| `internal/` | Non-API internals: `logic` (sample business logic, `gortexa gen` writes here), `resp` (RESP client backing the redis cache), `storage/db` (sqlc output). |
| `cmd/server/` | Sample server wiring everything onto one port. |
| `cmd/gortexa/` | The `gortexa` developer CLI (create / gen / regen / run / tools / skills / doctor). |
| `tools/` | Pinned dev toolchain as go.mod `tool` directives (buf, protoc plugins, sqlc, …). |
| `.agents/skills/` | Cross-tool AI skills (proto-regen, generating-apis, scaffolding-projects, …) for Claude/Codex/Copilot/Antigravity. |

## Notes

- Requires Go 1.27 (auto-downloaded via `GOTOOLCHAIN`, which itself needs an
  installed Go >= 1.21). `make` exports the corrected module proxy env; the
  installer only adjusts its own process environment.
- Integration tests needing real NATS/Redis/Postgres+PgBouncer are behind
  the `integration` build tag (`make test-integration`); the default suite
  needs no services.
- Changes per release, including every API or behaviour break, are in
  [CHANGELOG.md](CHANGELOG.md).

### Local telemetry

Run `make dev` first. The OTLP exporters use TLS by default.
For the local plaintext Collector, scope the override to one invocation
and keep all enabled OTLP endpoints on loopback:

```sh
GORTEXA_SERVER__ADDR=127.0.0.1:8080 \
GORTEXA_OBSERV__OTLP_INSECURE=true \
GORTEXA_OBSERV__TRACING_OTLP=127.0.0.1:4317 \
GORTEXA_OBSERV__METRICS_OTLP=127.0.0.1:4317 \
GORTEXA_OBSERV__LOGS_OTLP=127.0.0.1:4317 make run
```

For remote export, set `GORTEXA_OBSERV__OTLP_INSECURE=false` explicitly
if upgrading from an older configuration that enabled plaintext.
Run `make test-monitoring` with Docker Compose v2, jq and curl to check
the exported RPC labels and Prometheus rules without starting the full stack.

### Local Grafana

`make dev` starts the backing services without Grafana by default. To include
Grafana, supply a unique, non-empty `GORTEXA_GRAFANA_ADMIN_PASSWORD` in the
environment before running `make dev`. For example, in Bash or Zsh:

```sh
read -rs GORTEXA_GRAFANA_ADMIN_PASSWORD
export GORTEXA_GRAFANA_ADMIN_PASSWORD
make dev
unset GORTEXA_GRAFANA_ADMIN_PASSWORD
```

Sign in as `admin` at <http://127.0.0.1:3000>. Compose mounts the password as
a secret for initial setup. Changing it later does not reset an existing
Grafana account. With Compose directly, enable `--profile grafana` and supply
the same environment variable. Anonymous access is disabled.

An older running Grafana container keeps its previous settings until recreated.
Save any local dashboards before replacing it. The development stack does not
persist Grafana data across container removal.

## Shared skills

Edit `.agents/skills/<name>/SKILL.md`. Codex, Copilot and Antigravity
read these files directly. Claude Code uses per-skill links. Run
`gortexa skills list` to inspect them and `gortexa skills install` to
restore links. Use `--copy` when symlinks are unavailable. Review and move
a conflicting local skill aside before replacing it.

## Deploying

Framework-created main and admin listeners explicitly disable MPTCP, including
when `GODEBUG` enables it. For `WithExtraListener`, disable it before binding with
`net.ListenConfig.SetMultipathTCP(false)`. For other Go listeners in the same
deployment, `GODEBUG=multipathtcp=0` disables the default; explicit socket settings
can override it. These are mitigations for the demonstrated CVE-2026-98432 exploit,
not a kernel fix. Update the Linux host kernel using its vendor's advisory,
reboot as required, and verify the running kernel, including hosts running containers.

Check each Linux node against the distribution's package tracker for both
[CVE-2026-98432](https://ubuntu.com/security/CVE-2026-98432) (IPv4) and
[CVE-2026-145930](https://ubuntu.com/security/CVE-2026-145930) (kernel TLS).
On the host, record the distribution from `/etc/os-release`, `uname -r` and the
installed package revision for that running kernel. Match the vendor's kernel
flavour and backports. The listener setting does not mitigate the kernel TLS
issue. A new container image does not change the host kernel.

- **Terminate TLS in front of it.** The port is cleartext h2c and the server
  does no TLS itself — bearer tokens transit it — so put it behind a reverse
  proxy, service mesh, or load balancer that terminates TLS before exposing it.
- **Authorization is the app's job.** The framework authenticates (verifies the
  JWT, with opt-in `auth.require_iat` and `auth.max_token_age` validation) and
  exposes the token's `Roles` via `auth.ClaimsFrom(ctx)`, but enforces
  no role/permission policy — add your own checks in your handlers.
- Register real dependency checks with `app.Health().Register(...)` so `/readyz`
  reflects DB/cache/MQ reachability; the sample only registers a static `self`.
- **Probes can target a private port.** `kernel.WithAdminListener(addr)` serves
  `/healthz` and `/readyz` on a separate plain-HTTP port, so an orchestrator can
  probe health without reaching the public h2c port; `WithExtraListener(lis, h)`
  serves any handler (pprof, custom metrics) on a caller-owned listener. Both
  are opt-in; the main single-port multiplexing is unchanged.
- **The gRPC server accepts W3C trace context and ignores inbound OTel
  baggage.** Use verified claims for identity. The request-ID interceptor can
  still add a request ID to outbound baggage. Span string attributes are
  limited to 1,024 Unicode code points each (at most 4 KiB of UTF-8).

### Plain HTTP services

Use `config.BuildForExternalAuth` for applications that validate credentials
themselves. Omit the sample JWT secret. Validate the application credentials
before starting the server. The builder does not install an authenticator.

Pair `kernel.WithHTTPHandler(h)` with `kernel.WithoutInterceptors()` to send
every main-port request through your handler, including probe paths and
gRPC-shaped requests. Use `WithAdminListener("127.0.0.1:9090")` for private
health probes. With `WithInterceptors(set)`, native gRPC still dispatches first.
Do not combine the custom handler with gateway or MCP handlers.

Wrap the authenticated handler with `httpmw.AllowCIDRs`. Pass allowed client
networks separately from `cfg.Server.TrustedProxies`. A trusted proxy must
supply a usable forwarded client address or the middleware returns 403.
See the [HTTP consumer integration test](kernel/http_consumer_test.go).

Set `server.max_header_bytes` for the main port. Extra listeners can opt into
independent header and timeout budgets with `kernel.WithExtraListenerConfig`.
Disable MPTCP before binding the supplied listener. Keep write deadlines off
for long-lived streams unless the application explicitly bounds their duration.

To require HTTP/1, add `kernel.WithHTTP1Only()` alongside
`WithHTTPHandler` and `WithoutInterceptors`. Without this option the plain
HTTP service accepts h2c as well. Header limits follow Go's transport
semantics and may include read-buffer overhead.

For plain HTTP, wrap your protected handler before passing it to the kernel.

```go
h := httpmw.Recover(logger)(protected)
h = httpmw.AccessLog(logger)(h)
h = httpmw.Tracing(h)
h = httpmw.RequestID(h)
```

Read the validated ID with `httpmw.RequestIDFrom(r.Context())`. Install
the OTel provider before serving. Keep gRPC on its existing StatsHandler.
Recovery sends an empty 500 before the response starts and aborts an
already-started response.

Allow `shutdown_delay` plus two `shutdown_timeout` windows by default.
To share a deadline, set `server.shutdown_total_timeout` (for example,
`35s`). Keep the delay and drain short enough to leave time for telemetry.
All hooks share the remaining context and must honour cancellation.

### Pools, health checks and HTTP errors

Pass `kernel.WithResource(func(ctx context.Context) error { return db.Close() })`
for each `*sql.DB` in acquisition order. Register each probe separately, e.g.
`app.Health().Register("reader", health.Ping(reader.PingContext))`.
On successful construction the app owns the closers. If construction fails,
close the pools yourself. Shutdown drains requests, closes resources in reverse
order, then runs ordinary hooks in registration order. All callbacks share
the hook deadline. A blocking Close without context support can overrun it.

DB spans omit SQL and driver errors by default. Only enable
`storage.NewDBTracer(tp).WithStatement()` for audited parameterised queries.

Use `httpcompat.NewServeMuxWithErrorEnvelope(reg, format)` for gateway errors
or `httpcompat.WriteError(w, r, reg, err, format)` for plain HTTP. The formatter
takes an `apperr.ErrorBody` and returns a JSON value. The registry controls
the HTTP status and safe message. Streaming errors retain their gRPC mapping.

### Rate limiting behind a reverse proxy

The sample server reads `server.rate_limit` (200 RPS, burst 100, 10m TTL),
`server.circuit_breaker` (5 failures, 10s open, 2 half-open probes) and
`server.load_shedding` (1024 in flight). Setting `rps`, `max_failures` or
`max_inflight` to zero disables that protection and logs a startup warning.
These settings apply to the sample interceptor chain. Plain HTTP handlers
must enforce their own limits.


By default, all clients behind the same proxy share its rate-limit bucket.
To separate clients on gRPC, HTTP/JSON and MCP, set `server.trusted_proxies`
to a list of proxy CIDRs, for example `["192.0.2.10/32", "2001:db8::10/128"]`.
The environment equivalent is
`GORTEXA_SERVER__TRUSTED_PROXIES=192.0.2.10/32,2001:db8::10/128`.

List only proxies you control. Configure the edge to overwrite any inbound
`X-Forwarded-For` with the observed client IP and each internal proxy to append
its direct peer IP. Use plain IPs without ports. Gortexa checks the TCP
peer, then walks the header from right to left to the first untrusted IP.
Missing, oversized or invalid chains and chains with only trusted hops fall
back to the direct peer. Use canonical network prefixes with non-zero length.
The resolved IP is for rate limiting only. It does not change the socket peer
or grant access. IPv6 clients still share a bucket per /64.

### Redis TLS and JWT age limits

Both controls are opt-in. The sample configuration in [etc/config.yaml](etc/config.yaml)
keeps the in-memory cache and leaves token age checks off.

- For Redis, use `cache.driver: redis` with a `rediss://host:6379/0` address,
  or set `cache.tls.enabled: true` with a plain host and port. TLS requires
  version 1.2 or later. Use `cache.tls.server_name` for the certificate name
  and `cache.tls.ca_file` for a private CA bundle. Keep
  `cache.tls.insecure_skip_verify` off outside development. Prefer
  `cache.password` over credentials in a URL, especially in struct literals.
- Set `auth.audience` for isolation between services that share an issuer and
  signing key. Unknown options under `auth` fail startup in YAML, dotenv and
  process environment. Use a double underscore in `GORTEXA_AUTH__AUDIENCE`.
- Set `auth.require_iat: true` to require an issued-at claim and reject times
  more than 60 seconds ahead. A positive `auth.max_token_age` such as `24h`
  also requires the claim and applies a strict age limit even before expiry.
  For library use, pass `auth.WithIssuedAt()` or `auth.WithMaxTokenAge(d)` to
  `auth.NewVerifierWithOptions` or `auth.NewKeySetVerifierWithOptions`.

<details>
<summary>繁體中文設定說明</summary>

兩項功能預設皆關閉。Redis 可使用 `rediss://host:6379/0`，或搭配主機名稱與連接埠設定
`cache.tls.enabled: true`，最低支援 TLS 1.2。私有 CA 可使用 `cache.tls.ca_file`，
憑證名稱可用 `cache.tls.server_name` 指定。密碼建議獨立放在 `cache.password`，
正式環境請勿啟用 `cache.tls.insecure_skip_verify`。

共用簽章金鑰與 issuer 的服務，請分別設定 `auth.audience`。系統會拒絕不明的
`auth` 設定，環境變數請用雙底線，例如 `GORTEXA_AUTH__AUDIENCE`。

反向代理後方的用戶端預設共用代理的限流額度。若要依來源 IP 分開限流，請將
`server.trusted_proxies` 限定為受控代理的 CIDR，並讓最外層代理覆寫用戶端傳入的
`X-Forwarded-For`。後續代理各自附加直接來源 IP，框架會從右往左取第一個不在信任清單中的 IP。

啟用 `auth.require_iat` 後，JWT 必須包含簽發時間，且不得超前超過 60 秒。
設定 `auth.max_token_age: 24h` 也會要求簽發時間，並嚴格拒絕已簽發超過 24 小時的
token，即使尚未過期。程式可透過上述兩種建構函式傳入 `auth.WithIssuedAt()` 或
`auth.WithMaxTokenAge(d)`。

</details>

## Plan for v0.29.x

Each v0.29.x release has its own acceptance checks. See the
[changelog](CHANGELOG.md) for shipped changes. Keep extensions opt-in and preserve existing consumer behaviour
throughout the patch series.

| Target | Work | Acceptance evidence |
|---|---|---|
| v0.29.0 | CLI maintenance, performance and monitoring | Two generations of scaffolds, custom code preservation, six benchmark comparisons, end-to-end metrics |
| v0.29.1 | Single-attempt HTTP calls and fenced database leases | A lost reply leaves one recorded attempt and an unknown outcome. A stale worker cannot finalise a newer claim. |
| v0.29.2 | Tenant request signing, operator scope and HTTP idempotency | Verified actor, rotation, tenant isolation and one handler execution for 50 overlapping retries |
| v0.29.3 | PostgreSQL readiness and advisory locks, required workers, configuration sources | Failover, lock loss, worker stalls and consistent override groups |
| v0.29.4 | Per-instance metrics, audit events and telemetry settings | Bounded route labels, registry isolation, redaction and endpoint validation |
| v0.29.5 | Optional outbox and fault-injection helpers | Isolated database checks, replay equivalence and redrive after a sink outage |
| v0.29.6 and later patches | Dependency review and API freeze | Consumer builds, compatibility checks, migration and rollback rehearsal |

### Security updates in v0.30.5

Rebuild and redeploy services that use the PostgreSQL pool or the HTTP
gateway. Updating the CLI alone leaves existing service binaries unchanged.

- **PostgreSQL.** With `sslmode=verify-ca` and no configured root certificate,
  pgx v5.14.1 checks the server hostname against the certificate. Before
  rollout, test a new connection using the same hostname as the service.
  If it fails, check the certificate names and the DSN. Prefer
  `sslmode=verify-full`.
- **HTTP gateway.** grpc-gateway v2.35.0 reduces memory use when parsing
  `Content-Type` parameters. Keep existing header limits in place.

The database schema and protobuf contracts are unchanged. If you roll
back to v0.30.4, the previous dependency versions return as well.

### CLI changes in v0.30.4

When creating a project with `--framework-version`, use the directory in
the final `Built` message. Plain `create` still prints the next command to
standard output.

For `bench --out`, choose a new filename in an existing directory. The CLI
checks for conflicts before reading a baseline and will not overwrite a
file created during the run. Write permissions and free space still matter
when it saves the results.

### Upgrading to v0.30.3

Before restarting, check that `observ.sample_ratio` is finite and omit
`WithShutdownHook` when the callback is nil. If `kernel.New` returns an
error, the caller still owns the resources it passed in.

In tests, give `pgtest.Guard` a complete regular expression that matches
the intended database name and cannot match an empty string. An in-memory
cache entry now becomes a miss at the exact expiry time.

### Passkey sessions in v0.30.2

The optional [ceremony adapter](auth/passkey/ceremony/ceremony.go) requires
an exact origin and user verification. The service supplies a trusted user
handle, enrolment authorisation and active credentials. Enforce unique
credential IDs per RP. Reject concurrent changes to the account when saving
the credential. Store the updated counter and activate the new session in
the same transaction. Expose the rotated token only after commit.

Create the [session table and indexes](auth/passkey/sessions.go) separately
from the challenge table. Rate-limit issuance and prune both stores. Bind
step-up to the operation and resource and consume it with the protected
write. On revocation or independently verified recovery, cancel outstanding
enrolment grants, revoke credentials and invalidate all sessions atomically.
Return 503 for a store outage. Do not log ceremony data or session tokens.

Use a DNS domain for the RP ID, or `localhost` for development. Index
`expires_at` on the challenge table. `InvalidateAccount` leaves ceremony
tickets intact. Check the current account revision and credential or
enrolment grant again in the transaction that saves the result.

The browser tests use Chrome’s virtual CTAP2 authenticator and a synthetic
recovery identity. Touch ID and physical security keys remain untested.
Verify your target device and recovery policy before enabling sign-in.
Replica tests use PostgreSQL 18 streaming replication. They do not establish
compatibility with Aurora PostgreSQL.

Before rollback, stop new producers. Count pending and parked events and
check custom states and active leases separately. Keep the old workers
stopped until all remaining records are compatible. The
[recovery contract](storage/recovery_contract_integration_test.go) checks
expiry under lock, concurrent claims and consumer deduplication after an
interrupted delivery.

### Upgrading to v0.30.1

Existing services can upgrade from v0.30.0 without a schema change.
The error mappers now handle a typed-nil `*apperr.Error` joined with a plain
error. The following APIs are opt-in.

- **Read after a write.** Commit a unique marker with the data. In
  `pghealth.ReadReplica`, check that marker through the supplied querier and
  read through the supplied transaction. Both use the same repeatable-read
  snapshot. Discard the result on any error. A readiness probe cannot grant
  permission for a later read. See the [replica test](storage/pghealth/role_integration_test.go).
- **Adapting a queue.** Map existing columns with
  [NewLeaseWorkflow](storage/workflow_integration_test.go). Use a distinct
  verification state for expired sends. Never repeat an external call on
  takeover. Every writer must advance the version when ownership changes.
  Enforce a non-negative version and require owner and expiry to be both
  null or both present. For backoff, update the due time in the same
  transaction before finalising. Roll back the entire transaction on error.
- **Delivering events.** [NewMapped](storage/mapped_outbox_integration_test.go)
  uses a caller-managed schema. Its `Schema()` returns an empty string.
  Supply the migration yourself. Map only plain bytea or JSONB columns
  and set `JSONB` for JSONB. Existing bytea domains can keep using `New`. Consumers
  should compare JSON values rather than raw bytes. With both metadata
  columns configured, call `EnqueueEvent` and `DispatchEvent`. Keep
  `SkipParked` off for strict per-key order. Configure it centrally for all
  dispatchers sharing the table. If enabled, redriven messages
  may arrive after later events. Deduplicate by stable event ID.
- **Passkeys.** [NewPostgresStore](auth/passkey/store.go) holds short-lived
  ceremony data. Use trusted account and session bindings and an exact
  configured origin. Call `Take` once, then verify the response with the
  WebAuthn library. Restart on error. Do not log handles or session data.
  Rate-limit issuance, schedule `Prune` and keep production login disabled
  until the session and recovery flows have been tested.
- **Rollback.** Stop new admissions, drain workers and preserve unknown
  outcomes. Route old workers only to tables and states they understand.
  Discard outstanding login ceremonies. Restore the previous application
  and module files together.

### Transaction recovery in v0.30.0

From v0.29.10, save the old binary and module files, then preview with
`gortexa upgrade --dry-run --to v0.30.5`. Check that Go is on PATH and that
relative replacements still point to their sibling modules. A local CLI
build without version metadata can report `dev`. Check `go version -m` on
the binary. A tagged installation avoids relying on the checkout.

- **Before sending.** Use `client.NewSingleAttemptClientWithBreaker` and
  `BreakerPolicy` to bound simultaneous half-open probes. `Preflight()` is
  advisory. A failed connection acquisition now returns `NotSent`. Check
  callers that previously treated this as `Unknown`. A lost reply remains
  uncertain. A neutral business reply cannot clear earlier failures.
- **On retry.** Behind authentication and authorisation, use
  `idempotency.ReceiptMiddleware` with `Required: true` and a verified scope.
  In-flight requests return an empty 202 with Retry-After and
  `Idempotency-Status: in-flight`. Wait for an `accepted` 202 and the
  application receipt before treating a command as accepted. A mismatched
  fingerprint returns 409. A handler's 202 is stored for the full TTL even
  with a custom Final predicate. Return a stable receipt ID and reconcile
  through a separate query. Persist the domain key in the business transaction.
- **During failover.** `pghealth.ReplicaReadiness` requires recovery and
  read-only mode. Check freshness separately. `pghealth.ReadinessFrom`
  accepts a store exposing QueryRow. Pass an existing transaction, bigint ID
  and wait budget to `pglock.LockTx`. Roll back on error. Adapt legacy column
  names with [updatable views](storage/alias_integration_test.go). Preserve
  the queue states and increment the fencing version on ownership changes.
  Refresh `outbox.Backlog` in the background and check Snapshot's freshness.
- **Before fixture DDL.** Use a direct loopback pool with `pgtest.GuardCluster`.
  Obtain the expected port and system identifier independently. Run
  `pgtest.WithSchema` operations through its transaction without committing.
- **On rollback.** Drain requests and workers before restoring the old files.
  Retain receipt and nonce tables. Do not reopen legacy routes if they bypass
  required replay checks. Keep unresolved outcomes for reconciliation.

`signature.BoundMessage` encodes [a separate application profile](httpmw/signature/bound.go).
It performs no authentication. Pin the profile per route, verify the key grant,
MAC and freshness, then consume the nonce atomically before returning a principal
from `FromVerifier`. The v1 and v2 signature formats are unchanged.
`OperatorOnlyWithDenial` exposes an authorisation decision to an audit hook.
Use `audit.WriteScoped` with the verified context and a policy-defined permission.
For a custom 500 body, `httpmw.RecoverWithJSON` accepts an encoder receiving only
the request ID. Invalid JSON or more than 64 KiB uses the framework envelope.
Use `envload.WithEmptyAsUnset("APP_HOST")` only for non-secret keys where
an empty canonical value should allow fallback. Whitespace remains significant.

### Transaction services in v0.29.1

These APIs are opt-in. Keep existing clients and pool settings for
ordinary HTTP traffic. Configure one `client.NewSingleAttemptClient` per
provider, with a positive `Timeout` and `MaxResponseBytes`. Each call uses a
fresh HTTP/1 connection, without redirects, environment proxies or retries.
Allow for the extra connection cost. A classifier must explicitly recognise
a complete reply before returning `Confirmed` or `Rejected`. A dropped reply or
unrecognised body stays `Unknown`. Reconcile before taking any further action.
An open circuit returns `NotSent` and `client.ErrCircuitOpen`.

A minimal caller-owned table for `storage.NewLeaseStore` follows.

```sql
CREATE TABLE work_items (
  id text PRIMARY KEY,
  status text NOT NULL DEFAULT 'pending',
  version bigint NOT NULL DEFAULT 0,
  due_at timestamptz NOT NULL DEFAULT clock_timestamp(),
  lease_until timestamptz
);
CREATE INDEX work_due ON work_items (due_at, id) WHERE status = 'pending';
```

1. Insert with a permanent, unique ID and call `InitialClaim` in the same
   transaction. Commit before contacting a provider.
2. Keep the external call outside `RetryTx`. On a known outcome, use
   `Finalize` in the same transaction as the domain change. Roll back all
   changes on any error, including `ErrStaleLease`. Never reset a version.
3. For unknown outcomes, let `VerifyNext` query provider status after expiry.
   Return an empty status when evidence is inconclusive. Never resend the
   original command from this callback. Expiry cannot cancel a remote effect.
4. To roll back, pause claimers and drain in-flight calls. Preserve pending
   records for reconciliation. The framework creates and drops no tables.

### Tenant commands in v0.29.2

The following packages are opt-in. Existing handlers and the
gRPC chain stay unchanged. Use TLS and configure independent secrets per
service. Keep the idempotency header at its default when combining the two
middlewares. Enforce the expected content type and resource authorisation
before looking up a cached response.

1. Pass a startup snapshot of `map[signature.Principal][]signature.Key` to
   `httpmw/signature.New`. Use 32 random bytes per key, supplied by a secret
   store. An empty operator identifies the tenant. Create a distinct grant
   and secret for each authorised (tenant, operator) pair. All grants must
   have an active key. Overlap validity intervals during rotation, then
   rebuild the middleware without the old key. No sample keys ship.
2. Sign the final request with `signature.Sign` after setting
   `Idempotency-Key`. Send `X-Tenant-ID`, optional `X-Operator-ID`,
   `X-Timestamp` (Unix seconds) and `X-Signature` (hex HMAC-SHA256).
   The signed fields, in order, are `v1`, method, escaped path, encoded
   query, tenant, operator, timestamp, idempotency key and lowercase hex
   SHA-256 of the body. Use LF separators, retain empty optional fields
   and omit the trailing newline. Go query encoding sorts keys and keeps
   the order of repeated values. IDs and command keys use 1–128 ASCII
   letters, digits or `-._~`. Headers outside this list are unsigned.
3. Mount `verify(signature.OperatorOnly(resourceTenant, true)(dedup(handler)))`
   on privileged routes. Resolve the resource tenant from the matched path
   or trusted state. Use `signature.FromContext` for the verified actor.
   A tenant route also needs to check its resource belongs to the principal.
4. Configure `httpmw/idempotency.Middleware` with `Scope: signature.Scope`,
   `Required: true`, explicit request and response limits, a lease longer
   than the bounded handler deadline, and a replay TTL. The default
   fingerprint includes method, route pattern, concrete path, canonical
   query, content type, content encoding and body. It ignores insignificant
   JSON whitespace but preserves member order and duplicate keys. Supply
   a custom fingerprint if other inputs affect the result.
5. For PostgreSQL, construct `httpmw/idempotency/pgstore.New` with the pool
   and a qualified table identifier. Apply the DDL returned by `Schema()`
   through your own migration. Restrict access to stored response bytes.
   Purge expired completed rows using `expires_at <= clock_timestamp()`.
   Keep pending records for reconciliation.

An overlapping request returns 409 and `Retry-After`. A mismatched request
returns 422. Replays preserve status and body, mark `Idempotency-Replayed:
true` and only restore Content-Type, Content-Language and ETag. The default
stores 2xx and 4xx. Override `Final` for transient client errors. A 5xx
permits a retry. Panics or oversized responses leave the lease in place
until expiry. Use bounded non-streaming handlers only.

A v1 command can be replayed inside the timestamp window. A lease can
expire while an external operation is still running. Persist the domain
idempotency key in the transaction that applies the change and reconcile
unknown provider outcomes before sending anything again. For rollback,
stop new commands, drain handlers and preserve both domain and replay records.

### Signed attempts with replay protection (v0.29.10)

Keep v1 clients on `Sign` and `New`. For a protected endpoint use separate
keys and a dedicated route with `signature.SignV2` and `signature.NewV2`.
Never fall back to v1 or leave a v1 path to the same protected operation.
Deploy the store and verifier before switching clients. For rollback, stop
admission and preserve nonce rows and receipts while draining the route.

The Gortexa-specific format changes the first line to `gortexa-v2` and adds
`X-Gortexa-Nonce` immediately before the body digest. SignV2 generates 16
random bytes encoded as 32 lowercase hex characters. All other lines and
the Unix seconds timestamp follow the v1 rules above. See
[the byte-level vectors](httpmw/signature/replay_test.go).
Build a fresh request with the original body and business idempotency key
for each permitted retry and sign last. A new nonce permits a new attempt.
Only the receipt and domain transaction protect the business operation.

Use the same policy and atomic `ReplayGuard` across replicas. With
`httpmw/signature/pgreplay.New(pool, pgx.Identifier{"app", "nonces"})`,
apply `Schema()` through your migration and index `expires_at`. Use the
same PostgreSQL writer and dedicated table during rotations. The unique
key covers tenant, operator and nonce. Keep committed claims across
failover or pause admission for the full retention period after any loss.
[Asynchronous replication can lose recent commits](https://www.postgresql.org/docs/18/warm-standby.html#SYNCHRONOUS-REPLICATION).
Purge only where `expires_at <= clock_timestamp()`. Retention is MaxAge +
FutureSkew + one second + RetentionMargin. Bound clock drift and set the
margin accordingly. Drain old windows before widening the policy.

```go
// At startup, with the service's signature.Config and migrated guard.
verify, err := signature.NewV2(cfg, signature.ReplayConfig{
    Guard: guard, Timeout: 250 * time.Millisecond,
    RetentionMargin: 5 * time.Second, // example clock budget
    OnFailure: func(f signature.Failure) { metrics.RecordFailure(f.Reason) },
})
if err != nil {
    return err
}
```

The verifier consumes a nonce only after a valid MAC. Duplicates and invalid
requests return 401, oversized bodies 413 and uncertain store outcomes 503.
`OnFailure` receives only the matched pattern, request ID and a fixed reason.
The pattern can be empty outside the mux. For a separate bounded counter,
pass a `sli.Config` to `sli.NewWithFailureReasons(sliCfg, "invalid", "too_large", "replay", "unavailable")`.
Unknown reasons share `other`.
`signature.FromVerifier` is for a trusted application verifier that already
enforces the entire authentication policy, including replay protection.

At ingress, `httpmw.FreshRequestID` replaces incoming request IDs.
`httpmw.RecoverJSON(log)` emits a safe 500 before commitment and aborts
afterwards. Use `httpmw.ConcurrencyLimit(n)` after authentication to reject
excess work with 503. Limit unverified requests separately and configure
body limits and read timeouts. Cancellation does not free a slot until the
handler exits.

### Readiness and coordination in v0.29.3

Register `health.Workers.Readiness` with the application's health registry.
Register each required or optional loop once and call `Beat` after a
successful poll, including empty polls. Call `Stop` when the loop exits.
A required worker fails readiness until its first success, after its maximum
age, or on stop. Optional workers remain visible in `Snapshot`. Public probe
responses share a one-second cache. Liveness is independent.

For PostgreSQL, register the check from `storage/pghealth.Readiness`. Bound
the whole check with `Timeout`. Set `RequireWriter` to reject recovery and
read-only sessions. At the configured acquired-connection ratio, a successful
probe reports degraded. A failed acquisition or statement reports unhealthy.
The probe cannot predict which server a later transaction will use.

- Use `storage/pglock.RunTx` for database-only work with PgBouncer transaction
  pooling. A busy lock returns `false, nil`. Commit or rollback releases it.
- For work spanning transactions, share one `pglock.SessionGroup` per
  dedicated, session-affine pool. Set `SessionAffinity` only after verifying
  the connection mode. [PgBouncer transaction pooling](https://www.pgbouncer.org/features.html)
  cannot support this mode. Keep the work timeout longer than the check interval.
- `TryRun` shares one result per namespaced key. Caller cancellation stops
  waiting and leaves the shared work running. Honour the callback context.
  A connection failure cancels the callback and an uncertain unlock discards
  the session. Detection is periodic. Fence durable writes and keep external
  effects idempotent even when using advisory locks.

Before rollback, drain workers and confirm all lock-owning sessions have
ended. Keep existing readiness checks until the replacement has been tested.

### Application configuration in v0.29.3

Use [config/envload](config/envload/example_test.go) for application-owned
structs. The existing framework loader is unchanged. Tag scalar fields with
`env`, nest with `__` by default and choose the exact prefix, including its
delimiter, with `WithPrefix`. The default prefix is empty. Configure aliases
with their exact case and fully qualified destination keys.

A canonical key takes precedence over aliases in declaration order, then
the field default. Split aliases are atomic groups. A partial canonical
group or mixed source fails the whole load. Malformed aliases return a
`ParseError` naming the alias. Assign credential fields the type `config.Secret`
and tag them `credential:"true"`. Keep defaults free of credentials.

After all overrides, call `config.FingerprintOf(app, label, report.Overrides())`.
The hash covers effective exported values only. It excludes the label,
source names and credential values. Use `config.ExcludePaths("Server.Addr")`
for instance-specific Go fields. If operators must compare secret rotation,
supply `config.DigestCredentials` with an independent random key of at least
32 bytes held by every compared instance. Keep keys and values out of logs.
Store the previous settings separately for rollback. A fingerprint cannot
restore a configuration or prove an instance is authorised.

### Observability in v0.29.4

Create one `sli.New(sli.Config{Routes: []string{"GET /items/{id}"}})`
per server, check its error and wrap the ServeMux directly with
`registry.Middleware(mux)`. Put middleware that copies requests outside
this wrapper. Mount the registry on a private scrape route. Up to 128
trusted patterns and 128 pre-registered workers are accepted. Other routes
share `unmatched` and unknown methods share `OTHER`. Only observed
combinations of method, pattern and status class produce samples.

Use `pghealth.PoolStats(pool)` for `Pool`, a registered `*health.Workers`
for `Workers` and a concurrent, in-memory snapshot of pending and parked
counts for `Outbox`. Scrapes must never wait on the database. Worker lag is
the time beyond its heartbeat budget. Before the first success, only the
health gauge is available.

Use `audit.Record(ctx, logger, audit.Event{Action: "case.close", TargetID: id,
Outcome: audit.Succeeded})` after authentication. Only denials can be
anonymous. Actor and tenant come from the signature context. Supply a
dedicated info-level logger with no inherited attributes, stable action
names and non-sensitive IDs. Neither request bodies nor headers are inputs.

A nil result from `Record` confirms validation only. To detect sink failures,
call `audit.Write(ctx, dst, event)` with an `io.Writer`. It writes one JSON
line, reports short writes and hides sink error details. Serialise concurrent
writes to the same destination. On failure, some bytes may already have
reached the sink. A successful write does not guarantee durable storage.
If an audit entry must commit with a transaction, store it in that transaction.

Use `cfg.Observ.WithOTLP("https://collector:4317", "", "")` or
`cfg.Observ.WithOTLP("", "collector", "4317")` and assign the returned
settings after checking the error. Both trace and metric endpoints change
together. A path, missing port or conflicting TLS policy fails explicitly.
Use cleartext only for local development with explicit `OTLPInsecure`.
The Collector receives both signals on gRPC port 4317 and sends traces to
Jaeger over OTLP and metrics to its Prometheus exporter. Run
`make test-monitoring` to check a real trace ID and both RPC statuses.

### Transactional outbox and test fixtures in v0.29.5

Create a `storage/outbox` store with a pool, an application-owned table,
positive retry limits, initial and maximum backoff, and a publish timeout
shorter than the claim lease. Review `Schema()` in your migration. Index
pending due times and unfinished rows by ordering key and sequence. Call
`Enqueue(ctx, tx, message)` in the business transaction. Roll it back on
error. Never reuse message IDs. Use non-empty keys for ordered delivery and
acquire multiple keys in a consistent order within each transaction.

Poll `Dispatch` from a worker with a bounded context. Each call handles at
most one message and releases the database connection before publishing.
The publisher must honour cancellation. Allow for database latency when
setting the timeout. Poll other keys after errors, with a delay on idle or
unavailable storage. A crash or lost acknowledgement can repeat delivery.
Deduplicate on the stable ID in the consumer's own transaction. A lease
cannot stop an external call already in progress.

A parked head blocks its key. Inspect `Parked` and call `Redrive` after
the sink recovers. `Prune` only removes delivered messages beyond retention.
Refresh `Counts` in the background for the SLI snapshot. The application
owns access control and audit records for redrive operations.

Use `testutil/commandtest` only with synthetic keys and isolated handlers.
Run a named `Phase` for each load or fault window. Replays follow completed
responses. `Provider` records attempts before injecting a failure, timeout
or lost reply. In `AwaitRecovery`, check the backlog and assert that
uncertain outcomes remain unresolved. Install `testutil/pgtest.Guard`
on the pool configuration before opening any test connection. Use a
dedicated loopback fixture with a narrowly scoped database pattern, role
and major version. Identity checks cannot distinguish two identical local
clusters, so keep production credentials and forwarded ports out of tests.

### Proposed API freeze at v0.29.6

Treat the public root-module Go API, command names, configuration keys,
error envelopes and signed request format as stable from this checkpoint
until 1.0. Keep additions opt-in. A security fix that changes behaviour
needs a migration note, a regression test and a rollback procedure.
Compare exported Go APIs with the preceding version using
`bash .github/scripts/acceptance-api.sh <previous-tag>`. This checks type
compatibility only. Rehearse application upgrades and rollback separately.
The independently tagged `api/` module keeps its own release process.

For a module consumer, save the original module files and binary first.
Run `gortexa upgrade --dry-run --to <published-tag>`, review the diff, then
upgrade in a clean checkout and run the service tests. Restore the previous
module files and binary to roll back. For copied layouts, use a separate
migration output directory. Review any framework forks by hand and keep
the original tree until custom code and generated APIs have passed.
Reverting a binary does not reverse schema changes or external effects.
Keep migrations backward compatible and drain new workers before rollback.

The Redis emulator suite now lives in `internal/resp/redistest`, with a
local replacement pointing to the checkout. The root module has no
replacement. Use `make test` or `gortexa check` to run both suites. A bare
`go test ./...` stops at nested module boundaries. Use `make vuln` for
the pinned scanner, including the test module, API and tool dependencies.

### Release acceptance

Each v0.29.x tag is a separate checkpoint. Keep the previous release available
for rollback. Run the candidate tests first, then verify the exact tag and
recheck the installed module, both documentation languages and the deployed
site. A green branch preview covers the preview only. Record the commit, CI,
code review and security review separately before promoting the release.

The Performance workflow checks both historical scaffold layouts on pull
requests, manual runs and release tags. It compares customised code byte for
byte, rejects an embedded kernel fork and exercises the migrated service
against the preceding release, the candidate and the preceding release again.
The rollback run checks the original module files and the custom business rule.
Use the optional manual target to check the next patch. A missing predecessor
stops the comparison. The workflow never publishes tags.

A separate job builds minimal kernel, observability and HTTP middleware
consumers. It reports module counts, compiled package counts and stripped
binary sizes for both revisions. It fails if miniredis, NATS or the framework
MCP package enters one of these runtime dependency trees. From v0.29.6,
miniredis must also be absent from all three consumer module graphs. These synthetic binaries
keep one exported function reachable and measure dependency cost only.

## Performance

Run `GOMAXPROCS=2 make bench` with the same Go toolchain on both revisions.
The target runs packages one at a time, saves eight samples in `bench.out`
and summarises them with the project's pinned `benchstat`. Manual and tag
runs include the complete suite. Six separate jobs compare HTTP, gRPC,
pagination, rate limiting, cache and MCP against the previous stable patch.
The first v0.29.0 comparison uses v0.28.12.
Each job runs both builds on one runner and requires eight samples per side.
A significant regression over 10% in a tracked metric fails the comparison. Compare on the same host with
identical benchmark files, as runner load and compiler versions affect results.

The following medians compare v0.28.12 with the v0.29.0 working tree on
Go 1.27.5, Linux ARM64 in OrbStack, with two CPUs and 1 GiB of memory.
The test alternated revision order over eight rounds. Each round used
1,500 requests for gRPC, a 250 ms target for in-memory pagination and
a 180 ms target for the other microbenchmarks.

| Workload | v0.28.12 | Working tree |
|---|---:|---:|
| Authenticated gRPC list, requests/s | 537 | 7,067 |
| Same calls, median of round p99s | 15.26 ms | 2.24 ms |
| In-memory list, first 50 of 10,000, allocated per call | 1,799 KiB | 10.83 KiB |
| Rate limiter, native TCP over IPv4 | 189 ns | 112 ns |
| Rate limiter, trusted gateway metadata | 441 ns | 121 ns |
| MCP `tools/list`, HTTP handler | 6.03 µs | 5.37 µs |

`BenchmarkGRPCListPage` uses four callers on a warmed loopback h2c connection
with HS256 verification. The client and server share the CPU budget. The
example service scans an in-memory map and clones only the returned page.
Test your own storage and network before planning capacity. For an isolated
measurement of the interceptor chain, use `ChainUnaryJWT` for authenticated
traffic and `ChainUnaryAuthSkipped` for the health and reflection paths.

`RateLimiterAllow` uses a preformatted IPv4 address. Only that fixture and
its parallel variant reported zero allocations among the limiter cases.
`RateLimiterTransport` measured one allocation per call on native TCP and
the gateway. The 512 KiB padded MCP request in `BridgeHandlePost` showed
no significant change in elapsed time.

## Provenance

Gortexa was built with AI-assisted development and hardened through **five
independent model review rounds** — correctness, concurrency, security, and
protocol conformance — with every actionable finding fixed and verified
(`make build / vet / test -race / lint`):

| Model | Role |
|---|---|
| **Claude Mythos 5.1** | Fifth review: dependency and code security audit for v0.28.5 — 14 P1/P2 hardening fixes (#128–#138), `make vuln` coverage of all three modules, and the bilingual security notes |
| **Claude Fable 5.1** (succeeding Fable 5) | Fourth full-codebase review, hardening fixes and comprehensive test coverage; the v0.28 api-module split review, its release process, and the bilingual docs pipeline |
| **Claude Opus 4.8** | Design, implementation, and consolidation |
| **Gemini 3.1 Pro** (Jules) | Second independent review |
| **Codex 5.5** | Third independent review |

## License

Released under the [MIT License](LICENSE).
