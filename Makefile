GO ?= go
REDIS_TESTS := internal/resp/redistest
GOBIN := $(or $(shell $(GO) env GOBIN),$(firstword $(subst :, ,$(shell $(GO) env GOPATH)))/bin)

# Override the container's broken GOPRIVATE/GOPROXY for every recipe shell
# (Make-exported vars win over inherited OS env). See install.sh in the framework repo for the why.
# CI (CI=true on GitHub Actions) builds -mod=readonly instead: -mod=mod would
# silently complete a go.mod/go.sum the commit left incomplete, and CI must
# fail on exactly what a consumer resolving the tag would fail on.
export GOFLAGS := $(if $(CI),-mod=readonly,-mod=mod)
export GOPROXY := https://proxy.golang.org,direct
export GOSUMDB := sum.golang.org
export GOTOOLCHAIN := auto
export GOPRIVATE :=
export GOINSECURE :=
export PATH := $(GOBIN):$(PATH)

.PHONY: bootstrap gen sqlc build test test-integration cover bench lint vet vuln tidy clean run skills

bootstrap:
	@if [ -f install.sh ]; then \
		bash install.sh; \
	else \
		echo "==> no install.sh (scaffolded project): installing pinned tools from tools/go.mod"; \
		go -C tools install tool; \
	fi

# gen is the contract-first pipeline: lint -> breaking -> generate. It uses the
# committed buf.lock (run `buf dep update` manually to bump proto deps). The
# breaking gate compares against BUF_AGAINST when set (CI sets it to the
# pre-push commit on pushes to main, where origin/main is HEAD itself), else
# prefers origin/main (a local main may hold the very commits under test),
# falls back to a local main, and is skipped only when neither ref exists.
gen:
	buf lint
	@if [ -n "$(BUF_AGAINST)" ]; then \
		buf breaking --against '$(BUF_AGAINST)'; \
	elif git rev-parse --verify --quiet origin/main >/dev/null 2>&1; then \
		buf breaking --against '.git#ref=origin/main'; \
	elif git rev-parse --verify --quiet main >/dev/null 2>&1; then \
		buf breaking --against '.git#branch=main'; \
	else \
		echo "==> skipping buf breaking (no main ref)"; \
	fi
	@if [ -f api/buf.gen.yaml ]; then buf generate --template api/buf.gen.yaml --path proto/gortexa; fi
	buf generate --exclude-path proto/gortexa

sqlc:
	sqlc generate

build:
	$(GO) build ./...

test:
	$(GO) test -race ./...
	@if [ -f $(REDIS_TESTS)/go.mod ]; then $(GO) -C $(REDIS_TESTS) test -race ./...; fi

test-integration:
	$(GO) test -race -tags integration ./...
	@if [ -f $(REDIS_TESTS)/go.mod ]; then $(GO) -C $(REDIS_TESTS) test -race ./...; fi

.PHONY: test-monitoring
test-monitoring:
	bash deploy/test-monitoring.sh

cover:
	$(GO) test -coverprofile=coverage.out -covermode=atomic ./...
	@if [ -f $(REDIS_TESTS)/go.mod ]; then $(GO) -C $(REDIS_TESTS) test -covermode=atomic -coverpkg=../../../cache,../../resp -coverprofile="$(CURDIR)/coverage.redis.out" ./... && sed '1d' coverage.redis.out >> coverage.out; fi
	@grep -vE '/gen/|/cmd/' coverage.out > coverage.filtered.out || true
	$(GO) tool cover -func=coverage.filtered.out | tail -1

# Serialise packages so benchmarks do not compete for CPU across test binaries.
BENCHTIME ?= 1s
BENCH_COUNT ?= 8
bench:
	$(GO) test -p=1 -run='^$$' -bench=. -benchmem -benchtime=$(BENCHTIME) -count=$(BENCH_COUNT) ./... > bench.out || { cat bench.out; exit 1; }
	@cat bench.out
	$(GO) -C tools tool benchstat "$(CURDIR)/bench.out"

lint:
	golangci-lint run ./...
	@if [ -f $(REDIS_TESTS)/go.mod ]; then cd $(REDIS_TESTS) && golangci-lint run ./...; fi

vet:
	$(GO) vet ./...
	@if [ -f $(REDIS_TESTS)/go.mod ]; then $(GO) -C $(REDIS_TESTS) vet ./...; fi

# Build the pinned scanner with the project's Go version, independent of PATH.
VULN := $(GO) -C tools tool govulncheck
vuln:
	$(VULN) -C "$(CURDIR)" ./...
	$(VULN) -C "$(CURDIR)" -tags integration -test ./...
	@if [ -f $(REDIS_TESTS)/go.mod ]; then $(VULN) -C "$(CURDIR)/$(REDIS_TESTS)" -test ./...; fi
	@if [ -d api ]; then $(VULN) -C "$(CURDIR)/api" ./...; fi
	# tools/ has no packages of its own: scan the pinned tool binaries' import graphs.
	$(VULN) tool

tidy:
	$(GO) mod tidy
	@if [ -f $(REDIS_TESTS)/go.mod ]; then $(GO) -C $(REDIS_TESTS) mod tidy; fi

skills:
	bash install-skills.sh

clean:
	rm -rf gen bin coverage*.out

run:
	@# The committed etc/config.yaml jwt_secret is a placeholder the server now
	@# refuses to boot with; inject a local-only dev secret so `make run` works.
	@# NEVER use this value in a deployment — set GORTEXA_AUTH__JWT_SECRET there.
	GORTEXA_AUTH__JWT_SECRET="local-dev-only-secret-not-for-production-0123456789" $(GO) run ./cmd/server

.PHONY: dev dev-down

dev:
	@if [ -n "$${GORTEXA_GRAFANA_ADMIN_PASSWORD:-}" ]; then \
		docker compose -f deploy/docker-compose.yaml --profile grafana up -d && \
		echo "Grafana:     http://localhost:3000 (sign in as admin)"; \
	else \
		docker compose -f deploy/docker-compose.yaml up -d && \
		echo "Grafana:     skipped (set GORTEXA_GRAFANA_ADMIN_PASSWORD to enable)"; \
	fi
	@echo "Jaeger UI:   http://localhost:16686"
	@echo "Prometheus:  http://localhost:9090"

dev-down:
	docker compose -f deploy/docker-compose.yaml --profile grafana down
