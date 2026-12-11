#!/usr/bin/env bash
#MISE description="Scan repository for leaked secrets via gitleaks (supports GITLEAKS_LOG_OPTS for PR commit ranges)"
set -euo pipefail

mode="dir"
if git rev-parse --is-inside-work-tree >/dev/null 2>&1; then
  mode="git"
fi
args=(--no-banner --redact --verbose --config .gitleaks.toml)
if [ "${mode}" = "git" ] && [ -n "${GITLEAKS_LOG_OPTS:-}" ]; then
  args+=(--log-opts "${GITLEAKS_LOG_OPTS}")
fi
if command -v gitleaks >/dev/null 2>&1; then
  if [ "${mode}" = "git" ]; then
    gitleaks git "${args[@]}"
  else
    gitleaks dir "${args[@]}" .
  fi
elif command -v docker >/dev/null 2>&1; then
  if [ "${mode}" = "git" ]; then
    docker run --rm -v "$(pwd):/src:ro" -w /src zricethezav/gitleaks:v8.30.1 git "${args[@]}"
  else
    docker run --rm -v "$(pwd):/src:ro" -w /src zricethezav/gitleaks:v8.30.1 dir "${args[@]}" .
  fi
else
  echo "sec:secrets: neither gitleaks nor docker is available in PATH" >&2
  exit 1
fi
