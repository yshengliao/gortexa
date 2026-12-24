#!/usr/bin/env bash
# Simulate release history without writing any Git refs.
set -euo pipefail
resolver="$(cd "$(dirname "$0")" && pwd)/acceptance-base.sh"
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
cd "$work"
export GITHUB_REF_TYPE=branch GITHUB_REF_NAME=main GITHUB_HEAD_REF=""
export releases="" divergent="" head=tip

git() {
  case "$1" in
    tag)
      if [[ $* == *--merged* && -n $divergent ]]; then return 0; fi
      printf '%s\n' "$releases" ;;
    rev-parse)
      case "$2" in
        'refs/tags/v0.28.12^{commit}') echo e687ee737cff08dc0b491c8ee2ec828c0b609820 ;;
        'refs/tags/v0.29.10^{commit}') echo "${boundary:-1b40444fa90334804edc4480ae7caa9dcafd3638}" ;;
        HEAD) echo "$head" ;;
        *) echo "${2#refs/tags/}" | cut -d '^' -f1 ;;
      esac ;;
    merge-base) [[ -z $divergent || $3 != "refs/tags/$divergent" ]] ;;
    *) return 1 ;;
  esac
}
export -f git

accept() {
  local actual
  actual=$(bash "$resolver" "${3:-}")
  [[ $actual == "$(printf 'target=%s\nbaseline=%s' "$1" "$2")" ]] || {
    echo "Expected $1 after $2, got $actual" >&2
    exit 1
  }
}
reject() {
  if bash "$resolver" "${1:-}" >out 2>err || [[ -s out ]]; then
    echo "Unexpected acceptance for $GITHUB_REF_NAME $GITHUB_HEAD_REF ${1:-}" >&2
    cat out err >&2
    exit 1
  fi
}

echo '## [Unreleased]' > CHANGELOG.md
accept v0.29.0 v0.28.12
reject v0.29.1
GITHUB_HEAD_REF=codex/v0.29.6-acceptance
reject
reject v0.29.0
GITHUB_HEAD_REF=""
echo '### Planned for v0.29.6 (separate candidate)' >> CHANGELOG.md
reject
echo '## [Unreleased]' > CHANGELOG.md
releases=v0.29.1
reject
releases=v0.29.0
divergent=v0.29.0
reject
divergent=""
GITHUB_REF_NAME=codex/v0.29.1-transactions
accept v0.29.1 v0.29.0
reject v0.29.0

GITHUB_REF_TYPE=tag
GITHUB_REF_NAME=v0.29.1
releases=$'v0.29.0\nv0.29.1\nv0.29.2'
head=v0.29.1
reject
echo '## [0.29.1] - 2026-12-22' >> CHANGELOG.md
accept v0.29.1 v0.29.0
reject v0.29.2
head=v0.29.2
reject

# Walk each milestone, then re-run earlier tags with later releases present.
GITHUB_REF_TYPE=branch
GITHUB_REF_NAME=main
head=tip
releases=""
previous=v0.28.12
echo '## [Unreleased]' > CHANGELOG.md
echo 'The next release targets v0.29.0.' >> CHANGELOG.md
for n in {0..10}; do
  version=v0.29.$n
  if (( n )); then echo "### Planned for $version (separate candidate)" >> CHANGELOG.md; fi
  accept "$version" "$previous"
  GITHUB_HEAD_REF="codex/$version-feature"
  accept "$version" "$previous"
  GITHUB_HEAD_REF=""
  releases="${releases:+$releases$'\n'}$version"
  reject
  previous=$version
done
GITHUB_REF_TYPE=tag
previous=v0.28.12
for n in {0..10}; do
  GITHUB_REF_NAME=v0.29.$n
  head=$GITHUB_REF_NAME
  if [[ $head == v0.29.10 ]]; then head=1b40444fa90334804edc4480ae7caa9dcafd3638; fi
  printf '## [Unreleased]\n## [0.29.%s]\n' "$n" > CHANGELOG.md
  accept "$GITHUB_REF_NAME" "$previous"
  previous=$head
done

GITHUB_REF_TYPE=branch
GITHUB_REF_NAME=main
head=tip
echo '## [Unreleased]' > CHANGELOG.md
accept v0.30.0 v0.29.10
reject v0.29.11
reject v0.30.1
reject v0.31.0
export boundary=wrong
reject
unset boundary
GITHUB_HEAD_REF=codex/v0.30.0-reliability
echo 'The next release targets v0.29.10.' >> CHANGELOG.md
reject
echo '### Planned for v0.30.0 (minor)' >> CHANGELOG.md
accept v0.30.0 v0.29.10
GITHUB_HEAD_REF=""
echo '## [Unreleased]' > CHANGELOG.md
history=$releases
releases=$history$'\nv0.30.1'
reject
releases=$history$'\nv0.30.0'
accept v0.30.1 v0.30.0
reject v0.30.2
divergent=v0.30.0
reject
divergent=""
releases=$releases$'\nv0.30.1'
accept v0.30.2 v0.30.1
reject v0.30.1
reject v0.30.3
GITHUB_HEAD_REF=codex/v0.30.2-acceptance
accept v0.30.2 v0.30.1
GITHUB_HEAD_REF=""
divergent=v0.30.1
reject
divergent=""
releases=$releases$'\nv0.30.2'
GITHUB_REF_TYPE=tag
for version in v0.30.2 v0.30.1 v0.30.0 v0.29.10; do
  GITHUB_REF_NAME=$version
  head=$version
  printf '## [Unreleased]\n## [%s]\n' "${version#v}" > CHANGELOG.md
  case $version in
    v0.30.2) accept "$version" v0.30.1 ;;
    v0.30.1) accept "$version" v0.30.0 ;;
    v0.30.0) accept "$version" v0.29.10 ;;
    v0.29.10) head=1b40444fa90334804edc4480ae7caa9dcafd3638; accept "$version" v0.29.9 ;;
  esac
done
