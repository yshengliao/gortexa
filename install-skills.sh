#!/usr/bin/env bash
# Codex, Copilot and Antigravity read .agents/skills directly. Claude Code
# discovers the same skills via individual directory links (or Windows copies).
set -euo pipefail
cd "$(dirname "${BASH_SOURCE[0]}")"

mode=link
case "${1:-}" in
  --copy) mode=copy ;;
  "") ;;
  *) echo "Usage: $0 [--copy]" >&2; exit 2 ;;
esac

fail() { echo "ERROR: $*" >&2; exit 1; }
for dir in .agents .agents/skills .claude .claude/skills; do
  [[ ! -L "$dir" ]] || fail "Refusing symlinked parent $dir"
done
[[ -d .agents/skills ]] || fail "Missing .agents/skills"
mkdir -p .claude/skills

# Check every destination before changing any. Git without symlink support
# materialises a tracked link as a regular file containing its exact target.
pending=()
for src in .agents/skills/*; do
  [[ -d "$src" && ! -L "$src" && -f "$src/SKILL.md" ]] || continue
  target=".claude/skills/${src##*/}"
  rel="../../$src"
  if [[ -L "$target" ]]; then
    [[ "$(readlink "$target")" == "$rel" ]] || fail "Preserving unrelated link $target"
    [[ "$mode" == copy ]] || continue
  elif [[ -f "$target" ]] && printf %s "$rel" | cmp -s - "$target"; then
    : # Git's text representation of this link.
  elif [[ -e "$target" ]]; then
    if [[ -d "$target" ]] && diff -qr "$src" "$target" >/dev/null; then continue; fi
    fail "Preserving existing $target. Move it aside before reinstalling."
  fi
  pending+=("$src")
done
for src in "${pending[@]+"${pending[@]}"}"; do
  target=".claude/skills/${src##*/}"
  if [[ -L "$target" || -f "$target" ]]; then unlink "$target"; fi
  if [[ "$mode" == copy ]]; then
    cp -R "$src" "$target"
  else
    ln -s "../../$src" "$target"
  fi
done
echo "Skills available in .agents/skills and .claude/skills."
