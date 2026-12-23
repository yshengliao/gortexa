#!/usr/bin/env bash
# Resolve the candidate against the complete published release sequence.
set -euo pipefail

target=${1:-}
expect_target() {
  if [[ -n $target && $target != "$1" ]]; then
    echo "Candidate $1 conflicts with target $target" >&2
    exit 1
  fi
  target=$1
}

# A stacked candidate may be checked out detached or under a different name.
planned=$(awk '
  function candidate(version, parts) {
    split(version, parts, /[.]/)
    if (v == "" || parts[2]+0 > minor || (parts[2]+0 == minor && parts[3]+0 > max)) {
      v=version; minor=parts[2]+0; max=parts[3]+0
    }
  }
  /^## \[Unreleased\]/ { pending=1; next }
  /^## / { exit }
  pending && /^The next release targets v0\.(29|30)\.[0-9]+\./ { sub(/\.$/, "", $5); candidate($5) }
  pending && /^### Planned for v0\.(29|30)\.[0-9]+ / { candidate($4) }
  END { print v }
' CHANGELOG.md)
if [[ ${GITHUB_REF_TYPE:-} == tag ]]; then
  expect_target "$GITHUB_REF_NAME"
  [[ $target =~ ^v0\.(29|30)\.(0|[1-9][0-9]*)$ ]] || exit 1
  [[ $(git rev-parse "refs/tags/$target^{commit}") == "$(git rev-parse HEAD)" ]] || exit 1
  if [[ -n $planned ]] || ! awk -v v="[${target#v}]" '
    /^## \[[0-9]/ { found=($2 == v); exit } END { exit !found }
  ' CHANGELOG.md; then
    echo "Finalise the changelog for $target before tagging" >&2
    exit 1
  fi
else
  branch=${GITHUB_HEAD_REF:-${GITHUB_REF_NAME:-$(git branch --show-current)}}
  if [[ $branch =~ ^codex/(v0\.(29|30)\.[0-9]+)(-|$) ]]; then
    expect_target "${BASH_REMATCH[1]}"
  fi
  if [[ -n $planned ]]; then expect_target "$planned"; fi
fi

base=v0.28.12
[[ $(git rev-parse "refs/tags/$base^{commit}") == e687ee737cff08dc0b491c8ee2ec828c0b609820 ]] || exit 1
tags=$(git tag --list 'v0.29.*' 'v0.30.*' --sort=version:refname)
next=v0.29.0
while read -r tag; do
  [[ $tag =~ ^v0\.(29|30)\.(0|[1-9][0-9]*)$ ]] || continue
  [[ ${GITHUB_REF_TYPE:-} == tag && $tag == "$target" ]] && break
  if [[ $tag != "$next" ]]; then
    echo "Missing release $next before $tag" >&2
    exit 1
  fi
  git merge-base --is-ancestor "refs/tags/$base" "refs/tags/$tag"
  base=$tag
  # The minor boundary is explicit. Never infer a jump from a missing tag.
  if [[ $tag == v0.29.10 ]]; then
    [[ $(git rev-parse "refs/tags/$tag^{commit}") == 1b40444fa90334804edc4480ae7caa9dcafd3638 ]] || exit 1
    next=v0.30.0
  else
    next=${tag%.*}.$(( ${tag##*.} + 1 ))
  fi
done <<< "$tags"
target=${target:-$next}
if [[ $target != "$next" ]]; then
  echo "Expected $next after $base, got $target" >&2
  exit 1
fi
git merge-base --is-ancestor "refs/tags/$base" HEAD || {
  echo "Candidate does not include $base" >&2
  exit 1
}
printf 'target=%s\nbaseline=%s\n' "$target" "$base"
