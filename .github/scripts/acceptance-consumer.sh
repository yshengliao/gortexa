#!/usr/bin/env bash
# Exercise the candidate CLI and framework with an isolated historical service.
set -euo pipefail
ref=${1:?supply a scaffold version}
case "$ref" in
  v0.27.2) commit=52178e44927ca1283309b6afcb1db8ce99b4d2f9 ;;
  v0.28.11) commit=82b205c22d41ab5acefeb8ab61ef0f69bab56bc1 ;;
  *) echo "Unexpected fixture $ref" >&2; exit 1 ;;
esac
root=$(git rev-parse --show-toplevel)
cd "$root"
test "$(git rev-parse "refs/tags/$ref^{commit}")" = "$commit"
work=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/consumer.XXXXXXXX")
work=$(cd "$work" && pwd -P)
trap 'rm -rf -- "$work"' EXIT
export GOWORK=off
go build -o "$work/gortexa" ./cmd/gortexa
git clone --quiet --no-local --depth 1 --branch "$ref" -- "$root" "$work/layout"
go -C "$work/layout" build -mod=readonly -o "$work/old" ./cmd/gortexa
"$work/old" create "$work/shop" --module example.org/shop --ref "$ref" --repo "file://$root"
cd "$work/shop"
git add -A
git -c user.name=Fixture -c user.email=fixture@example.org commit -qm scaffold
baseline=$(git rev-parse HEAD)
printf 'package logic\n\nfunc CustomRule(i int) int { return i * 2 }\n' > internal/logic/custom.go
git add internal/logic/custom.go
git -c user.name=Fixture -c user.email=fixture@example.org commit -qm customisation
"$work/gortexa" migrate --baseline "$baseline" --to v0.28.12 --out "$work/service"
cmp internal/logic/custom.go "$work/service/internal/logic/custom.go"
test -z "$(git status --porcelain)"
cd "$work/service"
"$work/gortexa" gen billing/v1 Invoice
"$work/gortexa" check
# Smoke-test the same application against the unpublished source. No replace
# directive or workspace file is added to either module.
cd "$work"
unset GOWORK
go work init "$root" ./service
cd service
GOWORK="$work/go.work" go test -race -mod=readonly ./...
