#!/usr/bin/env bash
set -euo pipefail
root=$(git rev-parse --show-toplevel)
previous=${1:?previous version}
[[ "$previous" == v0.28.12 || "$previous" =~ ^v0\.(29|30)\.(0|[1-9][0-9]*)$ ]] || exit 1
work=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/module-cost.XXXXXXXX")
work=$(cd "$work" && pwd -P)
trap 'rm -rf -- "$work"' EXIT
export GOWORK=off CGO_ENABLED=0
module=github.com/yshengliao/gortexa
printf '| Module | Consumer | Modules | Packages | Bytes | miniredis in graph |\n|---|---|---:|---:|---:|---|\n'
for pair in kernel.New observability.NewLogger httpmw.RequestID; do
  pkg=${pair%.*}
  for version in "$previous" candidate; do
    mkdir "$work/$pkg-$version"
    cd "$work/$pkg-$version"
    go mod init example.org/consumer
    go mod edit -require="$module@$previous"
    if [[ $version == candidate ]]; then
      # Only this temporary consumer uses the candidate checkout.
      go mod edit -replace="$module=$root"
    fi
    cat > main.go <<GO
package main
import (
    "fmt"
    "reflect"
    "$module/$pkg"
)
func main() { fmt.Println(reflect.ValueOf($pair).Pointer()) }
GO
    go mod tidy
    go list -mod=readonly -m all > modules
    go list -mod=readonly -deps . > packages
    go build -mod=readonly -trimpath -buildvcs=false -ldflags='-s -w' -o app .
    go version -m app > linked
    if grep -Eq 'github.com/alicebob/miniredis/|github.com/nats-io/nats.go|github.com/yshengliao/gortexa/mcp($|/)' packages linked; then
      echo "Unexpected runtime dependency in $pkg ($version)" >&2
      exit 1
    fi
    in_graph=no
    if grep -q '^github.com/alicebob/miniredis/' modules; then in_graph=yes; fi
    if [[ $version == candidate && $in_graph == yes ]]; then
      echo "Unexpected miniredis dependency in $pkg" >&2
      exit 1
    fi
    printf '| %s | %s | %d | %d | %d | %s |\n' "$version" "$pkg" "$(wc -l < modules)" "$(wc -l < packages)" "$(wc -c < app)" "$in_graph"
  done
done
