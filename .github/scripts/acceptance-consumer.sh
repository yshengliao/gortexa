#!/usr/bin/env bash
# Exercise the candidate CLI and framework with an isolated historical service.
set -euo pipefail
ref=${1:?supply a scaffold version}
previous=${2:?supply the preceding framework version}
[[ $previous == v0.28.12 || $previous =~ ^v0\.(29|30)\.(0|[1-9][0-9]*)$ ]] || exit 1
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
# Exercise an actual library upgrade once per matrix. A failing test build
# must leave the module files untouched, and no tests may run during upgrade.
if [[ $ref == v0.28.11 ]]; then
  (
    mkdir "$work/library"
    cd "$work/library"
    go mod init example.org/library
    go mod edit -require="github.com/yshengliao/gortexa@$ref"
    printf 'package library\nimport _ "github.com/yshengliao/gortexa/apperr"\n' > library.go
    go mod tidy
    cp go.mod "$work/library.mod"
    cp go.sum "$work/library.sum"
    printf 'package library\nvar _ = MissingCustomRule\n' > library_test.go
    if "$work/gortexa" upgrade --to "$previous" > "$work/build.log" 2>&1; then
      echo "Upgrade ignored a broken test" >&2
      exit 1
    fi
    grep -Fq 'MissingCustomRule' "$work/build.log"
    cmp "$work/library.mod" go.mod
    cmp "$work/library.sum" go.sum
    printf 'package library\nfunc init() { panic("upgrade executed tests") }\n' > library_test.go
    "$work/gortexa" upgrade --dry-run --to "$previous"
    cmp "$work/library.mod" go.mod
    cmp "$work/library.sum" go.sum
    "$work/gortexa" upgrade --to "$previous"
    test "$(go list -mod=readonly -m -f '{{.Version}}' github.com/yshengliao/gortexa)" = "$previous"
  )
fi
# The historical CLI clones with --branch. Give it a branch at the pinned
# commit so Git never has to treat an annotated tag as a branch tip.
git init --quiet "$work/layout"
git -C "$work/layout" fetch --quiet --no-tags --depth 1 "file://$root" "refs/tags/$ref"
git -C "$work/layout" checkout --quiet -b fixture "$commit"
test "$(git -C "$work/layout" rev-parse HEAD)" = "$commit"
go -C "$work/layout" build -mod=readonly -o "$work/old" ./cmd/gortexa
"$work/old" create "$work/shop" --module example.org/shop --ref fixture --repo "file://$work/layout"
cd "$work/shop"
# Consumers commit the generated bindings before customising their scaffold.
make gen
if [[ $ref == v0.27.2 ]]; then
  test -f gen/gortexa/ai/v1/annotations.pb.go
fi
git add -A
git -c user.name=Fixture -c user.email=fixture@example.org commit -qm scaffold
baseline=$(git rev-parse HEAD)
printf 'package logic\n\nfunc CustomRule(i int) int { return i * 2 }\n' > internal/logic/custom.go
cat > internal/logic/custom_test.go <<'GO'
package logic

import "testing"

func TestCustomRule(t *testing.T) {
	if got := CustomRule(21); got != 42 {
		t.Fatalf("custom rule returned %d", got)
	}
}
GO
git add internal/logic/custom.go internal/logic/custom_test.go
git -c user.name=Fixture -c user.email=fixture@example.org commit -qm customisation
"$work/gortexa" migrate --baseline "$baseline" --to "$previous" --out "$work/service"
test ! -e "$work/service/gen/gortexa/ai/v1/annotations.pb.go"
cmp internal/logic/custom.go "$work/service/internal/logic/custom.go"
test -z "$(git status --porcelain)"
# A local framework fork must stop migration before any output is written.
printf '\n// Local lifecycle policy.\n' >> kernel/app.go
git -c user.name=Fixture -c user.email=fixture@example.org commit -qm fork -- kernel/app.go
if "$work/gortexa" migrate --baseline "$baseline" --to "$previous" --out "$work/refused" > "$work/refusal.log" 2>&1; then
  echo "Migration accepted a custom kernel" >&2
  exit 1
fi
grep -Fq 'embedded files differ from the baseline' "$work/refusal.log"
test ! -e "$work/refused"
test -z "$(git status --porcelain)"
cd "$work/service"
"$work/gortexa" gen billing/v1 Invoice
module=github.com/yshengliao/gortexa
test "$(go list -mod=readonly -m -f '{{.Version}}' "$module")" = "$previous"
"$work/gortexa" check
cp go.mod "$work/before.mod"
cp go.sum "$work/before.sum"
# Smoke-test the same application against the unpublished source. No replace
# directive or workspace file is added to either module.
cd "$work"
unset GOWORK
go work init "$root" ./service
cd service
test "$(GOWORK="$work/go.work" go list -m -f '{{.Dir}}' "$module")" = "$root"
GOWORK="$work/go.work" go test -count=1 -race -mod=readonly ./...
# Re-run without the candidate workspace to prove the original module still works.
export GOWORK=off
cmp "$work/before.mod" go.mod
cmp "$work/before.sum" go.sum
cmp "$work/shop/internal/logic/custom.go" internal/logic/custom.go
cmp "$work/shop/internal/logic/custom_test.go" internal/logic/custom_test.go
go test -count=1 -race -mod=readonly ./...
printf 'Verified %s against %s, the candidate and %s again\n' "$ref" "$previous" "$previous"
