#!/usr/bin/env bash
#MISE description="Check installed toolchain versions, Docker status, and active local port overrides"
set -euo pipefail

echo "=== Memoh Toolchain Doctor (GOWORK=${GOWORK:-unset}) ==="
missing=0
for tool in go node pnpm buf sqlc golangci-lint air govulncheck git docker; do
  if command -v "${tool}" >/dev/null 2>&1; then
    case "${tool}" in
      go)            ver="$(go version)" ;;
      node)          ver="$(node --version)" ;;
      pnpm)          ver="pnpm $(pnpm --version)" ;;
      buf)           ver="buf $(buf --version)" ;;
      sqlc)          ver="sqlc $(sqlc version)" ;;
      golangci-lint) ver="$(golangci-lint --version | head -n 1)" ;;
      air)           ver="air $(air -v 2>&1 | grep -Eo 'v[0-9]+\.[0-9]+\.[0-9]+' | head -n 1 || echo installed)" ;;
      govulncheck)   ver="$(govulncheck -version 2>&1 | tr '\n' ' ' | sed -E 's/[[:space:]]+/ /g; s/ $//' || echo installed)" ;;
      git)           ver="$(git --version)" ;;
      docker)        ver="$(docker --version)" ;;
    esac
    printf "  [ok]   %-15s %s\n" "${tool}" "${ver}"
  else
    printf "  [miss] %-15s not found in PATH\n" "${tool}"
    missing=1
  fi
done

if command -v docker >/dev/null 2>&1; then
  if docker compose version >/dev/null 2>&1; then
    printf "  [ok]   %-15s %s\n" "docker-compose" "$(docker compose version --short 2>/dev/null || docker compose version | head -n 1)"
  else
    printf "  [warn] %-15s docker compose plugin not available\n" "docker-compose"
  fi
  if docker info >/dev/null 2>&1; then
    printf "  [ok]   %-15s daemon reachable\n" "docker-daemon"
  else
    printf "  [warn] %-15s daemon not running (required for dev stack and integration tests)\n" "docker-daemon"
  fi
fi

if [ -f .worktree.env ]; then
  printf "  [info] %-15s loaded (%s)\n" ".worktree.env" "${COMPOSE_PROJECT_NAME:-memoh-dev}"
else
  printf "  [info] %-15s default ports (run 'mise run worktree:env' for parallel worktrees)\n" "ports"
fi

if [ "${missing}" -ne 0 ]; then
  echo "doctor: one or more required tools are missing; run 'mise install'" >&2
  exit 1
fi
