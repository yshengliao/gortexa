#!/usr/bin/env bash
# Run from a reviewed checkout. Outside a checkout this clones into
# GORTEXA_DIR (default ./gortexa). Set GORTEXA_REF to require a local tag
# or branch matching HEAD and unchanged tool manifests. Use a fresh GOBIN
# to keep existing binaries. No changes to persistent Go settings.
set -euo pipefail

export GOWORK=off
# --- Preconditions ----------------------------------------------------------
if ! command -v go >/dev/null 2>&1; then
  echo "ERROR: Go is not installed. Install Go >= 1.27 from https://go.dev/dl/ then re-run." >&2
  exit 1
fi
# GOTOOLCHAIN auto-download (which fetches Go 1.27 for this repo) needs Go >= 1.21;
# older toolchains fail later with unrelated flag-parse errors, so gate here.
GO_VERSION="$(go env GOVERSION 2>/dev/null || true)"
# Versioned development builds include a "devel " prefix. Reject unknown
# formats rather than assuming an unversioned toolchain supports auto-download.
if [[ ! "$GO_VERSION" =~ ^(devel[[:space:]]+)?go([0-9]+)\.([0-9]+) ]] ||
   (( BASH_REMATCH[2] < 1 || (BASH_REMATCH[2] == 1 && BASH_REMATCH[3] < 21) )); then
  echo "ERROR: your Go ($(go version 2>/dev/null || echo unknown)) is too old to auto-download Go 1.27 via GOTOOLCHAIN." >&2
  echo "       Install Go >= 1.21 from https://go.dev/dl/ then re-run." >&2
  exit 1
fi

# --- Corrected Go env (this process only) ------------------------------------
# The dev container ships GOPRIVATE/GOPROXY values that force github.com /
# google.golang.org / go.opentelemetry.io to resolve direct-via-git, which the
# network policy 403s. Export corrected values for this process; modules then
# route through proxy.golang.org + sum.golang.org. GOPROXY/GOSUMDB are set
# unconditionally, as the Makefile does: the inherited container GOPROXY is
# itself one of the broken values.
export GOPRIVATE="" GOINSECURE="" GONOPROXY="none" GONOSUMDB="none"
export GOFLAGS="-mod=readonly"
export GOPROXY="https://proxy.golang.org,direct"
export GOSUMDB="sum.golang.org"
export GOTOOLCHAIN="${GOTOOLCHAIN:-auto}"

REPO_URL="${GORTEXA_REPO:-https://github.com/yshengliao/gortexa}"
REPO_REF="${GORTEXA_REF:-main}"

# --- Locate (or clone) the gortexa module root ------------------------------
# If run inside a checkout, use it; otherwise reuse the ./gortexa (GORTEXA_DIR)
# clone a previous run left behind, or clone.
is_root() {
  [ -f "${1}/go.mod" ] && grep -q -e '^module github.com/yshengliao/gortexa$' -- "${1}/go.mod" 2>/dev/null
}
find_root() {
  local d="${PWD}"
  while [ "${d}" != "/" ]; do
    if is_root "${d}"; then
      printf '%s\n' "${d}"
      return 0
    fi
    d="$(dirname "${d}")"
  done
  return 1
}

DEST="${GORTEXA_DIR:-gortexa}"
if ROOT="$(find_root)"; then
  echo "==> using gortexa checkout at ${ROOT}"
elif is_root "${DEST}"; then
  ROOT="$(cd -- "${DEST}" && pwd)"
  echo "==> using gortexa checkout at ${ROOT} (cloned by a previous run)"
else
  if ! command -v git >/dev/null 2>&1; then
    echo "ERROR: git is required to clone gortexa. Install git or run from a checkout." >&2
    exit 1
  fi
  echo "==> no checkout found; cloning the framework (${REPO_REF}) into ./${DEST}"
  echo "    (used to read the pinned tool versions; set GORTEXA_DIR to change the"
  echo "     location, delete the directory afterwards if you don't want a checkout)"
  # "--" ends option parsing so a REPO_URL/DEST beginning with "-" can't be read
  # as a git flag (argument injection), matching `gortexa create`.
  git clone --depth 1 --branch "${REPO_REF}" -- "${REPO_URL}" "${DEST}"
  ROOT="$(cd -- "${DEST}" && pwd)"
fi
cd "${ROOT}"

# --- Install pinned tools ---------------------------------------------------
if [ -n "${GORTEXA_REF:-}" ]; then
  # Only accept literal tag or branch names, never revision expressions.
  git check-ref-format "refs/tags/$REPO_REF" || exit 1
  ref="refs/tags/$REPO_REF"
  if ! git show-ref --verify --quiet "$ref"; then
    ref="refs/heads/$REPO_REF"
  fi
  expected=$(git rev-parse --verify "$ref^{commit}") || exit 1
  if [ "$(git rev-parse --show-prefix)" != "" ] || [ "$(git rev-parse HEAD)" != "$expected" ]; then
    echo "ERROR: checkout does not match GORTEXA_REF. Use a fresh checkout." >&2
    exit 1
  fi
  for file in tools/go.mod tools/go.sum; do
    if [ -L tools ] || [ -L "$file" ] || [ ! -f "$file" ] ||
       ! git show "$expected:$file" | cmp -s - "$file"; then
      echo "ERROR: tool manifests differ from GORTEXA_REF. Use a fresh checkout." >&2
      exit 1
    fi
  done
fi

GOBIN="$(go env GOBIN)"
if [ -z "$GOBIN" ]; then
  gopath="$(go env GOPATH)"
  GOBIN="${gopath%%:*}/bin"
fi
export GOBIN
echo "==> go: $(go version)"
echo "==> installing pinned dev tools (tools/go.mod directives) into ${GOBIN}"
go -C tools install tool

echo ""
echo "==> done. Installed: buf, protoc-gen-go, protoc-gen-go-grpc,"
echo "    protoc-gen-grpc-gateway, protoc-gen-openapiv2, sqlc, govulncheck, benchstat."
printf '    export PATH=%q:$PATH\n' "$GOBIN"
echo "    See the quickstart to install the matching CLI in a fresh directory."
