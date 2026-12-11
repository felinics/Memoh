#!/usr/bin/env bash
#MISE description="Configure Git core.hooksPath to .githooks when present"
set -euo pipefail

if ! git rev-parse --is-inside-work-tree >/dev/null 2>&1; then
  echo "hooks:install: not inside a Git worktree; skipping"
  exit 0
fi
top="$(git rev-parse --show-toplevel)"
if [ -d "${top}/.githooks" ]; then
  git config core.hooksPath .githooks
  echo "Configured git core.hooksPath=.githooks"
else
  echo "hooks:install: no .githooks directory found at ${top}; skipping"
fi
