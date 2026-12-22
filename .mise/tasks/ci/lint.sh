#!/usr/bin/env bash
#MISE description="Lint GitHub Actions workflows, Dockerfiles, and shell scripts"
set -euo pipefail

if [ -d .github/workflows ]; then
  actionlint .github/workflows/*.yml
  zizmor --no-progress .github/workflows
fi
if [ -f Dockerfile ]; then
  hadolint Dockerfile
fi
if command -v shellcheck >/dev/null 2>&1; then
  sh_files=()
  for f in .github/scripts/*.sh .githooks/* .mise/lib/*.sh deploy/postgres/*.sh; do
    [ -f "${f}" ] && sh_files+=("${f}")
  done
  if [ -d .mise/tasks ]; then
    while IFS= read -r f; do
      sh_files+=("${f}")
    done < <(find .mise/tasks -type f | sort)
  fi
  if [ "${#sh_files[@]}" -gt 0 ]; then
    shellcheck -x -P SCRIPTDIR "${sh_files[@]}"
  fi
fi
