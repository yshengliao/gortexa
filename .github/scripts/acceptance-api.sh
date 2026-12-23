#!/usr/bin/env bash
# Reject incompatible root package APIs even when a changelog entry exists.
# Accept full local commit IDs for rehearsals without creating release tags.
set -euo pipefail
base=${1:?supply the preceding release or a full local commit ID}
if [[ $base == v0.28.12 || $base =~ ^v0\.(29|30)\.[0-9]+$ ]]; then
  base="refs/tags/$base"
else
  [[ $base =~ ^[0-9a-f]{40}$ ]] || exit 1
fi
git merge-base --is-ancestor "$base" HEAD
work=$(mktemp -d "${RUNNER_TEMP:-${TMPDIR:-/tmp}}/api-check.XXXXXXXX")
work=$(cd "$work" && pwd -P)
trap 'rm -rf -- "$work"' EXIT
export GOWORK=off GOFLAGS=-mod=readonly
mkdir "$work/previous"
git archive "$base" | tar -x -C "$work/previous"
go -C tools build -o "$work/apidiff" golang.org/x/exp/cmd/apidiff
module=github.com/yshengliao/gortexa
(cd "$work/previous" && "$work/apidiff" -m -w "$work/base.api" "$module")
"$work/apidiff" -m -w "$work/next.api" "$module"
"$work/apidiff" -m -incompatible "$work/base.api" "$work/next.api" > "$work/breaks"
if [[ -s "$work/breaks" ]]; then
  cat "$work/breaks" >&2
  exit 1
fi
echo "Public root module API compatible with $base"
