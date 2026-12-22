#!/usr/bin/env bash
# Resolve a candidate from reachable releases without creating any Git refs.
set -euo pipefail

target=${1:-}
if [[ ${GITHUB_REF_TYPE:-} == tag ]]; then
  target=$GITHUB_REF_NAME
  [[ $target =~ ^v0\.29\.(0|[1-9][0-9]*)$ ]] || exit 1
  [[ $(git rev-parse "refs/tags/$target^{commit}") == "$(git rev-parse HEAD)" ]] || exit 1
  awk -v v="[${target#v}]" '$1 == "##" && $2 == v { found=1 } END { exit !found }' CHANGELOG.md || {
    echo "Missing changelog entry for $target" >&2
    exit 1
  }
fi

base=v0.28.12
[[ $(git rev-parse "refs/tags/$base^{commit}") == e687ee737cff08dc0b491c8ee2ec828c0b609820 ]] || exit 1
tags=$(git tag --merged HEAD --list 'v0.29.*' --sort=version:refname)
next=0
while read -r tag; do
  [[ $tag =~ ^v0\.29\.(0|[1-9][0-9]*)$ ]] || continue
  [[ ${GITHUB_REF_TYPE:-} == tag && $tag == "$target" ]] && break
  if [[ $tag != "v0.29.$next" ]]; then
    echo "Missing release v0.29.$next before $tag" >&2
    exit 1
  fi
  git merge-base --is-ancestor "refs/tags/$base" "refs/tags/$tag"
  base=$tag
  next=$((next + 1))
done <<< "$tags"
target=${target:-v0.29.$next}
if [[ $target != "v0.29.$next" ]]; then
  echo "Expected v0.29.$next after $base, got $target" >&2
  exit 1
fi
git merge-base --is-ancestor "refs/tags/$base" HEAD
printf 'target=%s\nbaseline=%s\n' "$target" "$base"
