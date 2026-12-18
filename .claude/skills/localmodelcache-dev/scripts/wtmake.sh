#!/usr/bin/env bash
# usage: wtmake.sh <worktree folder> <make arguments...>
# Runs make in a git worktree with the tools that the main checkout already built in its bin/, so that
# each worktree does not download and build them again.
set -euo pipefail
dir=$(cd "$1" && pwd)
shift
main=$(cd "$(git -C "$dir" rev-parse --path-format=absolute --git-common-dir)/.." && pwd)
for gnubin in /opt/homebrew/opt/make/libexec/gnubin /opt/homebrew/opt/gnu-sed/libexec/gnubin; do
  if [ -d "$gnubin" ]; then PATH="$gnubin:$PATH"; fi
done
export LOCALBIN="$main/bin"
export PATH="$LOCALBIN:$PATH"
cd "$dir"
# The tools depend on deps.env, which is new in a fresh worktree, so make would build them all again.
# Give it the time of the main checkout's copy. Skip this when the worktree changes deps.env.
if [ "$dir" != "$main" ] && git diff --quiet HEAD -- deps.env && cmp -s deps.env "$main/deps.env"; then
  touch -r "$main/deps.env" deps.env
fi
exec make "$@"
