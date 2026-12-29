#!/usr/bin/env bash
#MISE description="Check installed toolchain versions, Docker status, and active local port overrides"
set -euo pipefail

echo "=== Memoh Toolchain Doctor (GOWORK=${GOWORK:-unset}) ==="
missing=0
for tool in go node pnpm buf sqlc squawk golangci-lint air govulncheck git docker; do
  if command -v "${tool}" >/dev/null 2>&1; then
    case "${tool}" in
      go)            ver="$(go version)" ;;
      node)          ver="$(node --version)" ;;
      pnpm)          ver="pnpm $(pnpm --version)" ;;
      buf)           ver="buf $(buf --version)" ;;
      sqlc)          ver="sqlc $(sqlc version)" ;;
      squawk)        ver="$(squawk --version)" ;;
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

check_port() {
  local label="$1"
  local port="$2"
  local holder=""
  if command -v lsof >/dev/null 2>&1; then
    holder="$(lsof -nP -iTCP:"${port}" -sTCP:LISTEN -F pc 2>/dev/null | awk '
      /^p/ { pid = substr($0, 2) }
      /^c/ { cmd = substr($0, 2); if (pid != "") { print cmd " (pid " pid ")"; exit } }
    ' || true)"
  elif command -v ss >/dev/null 2>&1; then
    holder="$(ss -ltnp "sport = :${port}" 2>/dev/null | awk 'NR==2 { print $NF }' || true)"
  else
    return 0
  fi
  if [ -n "${holder}" ]; then
    printf "  [info] %-15s :%s in use by %s\n" "${label}" "${port}" "${holder}"
  else
    printf "  [ok]   %-15s :%s available\n" "${label}" "${port}"
  fi
}

check_port "port-public" "${DEV_PUBLIC_PORT:-18080}"
check_port "port-web" "${DEV_WEB_PORT:-3000}"
check_port "port-postgres" "${DEV_PG_PORT:-15432}"
check_port "port-events-pg" "${DEV_EVENTS_PG_PORT:-15433}"
check_port "port-mailpit" "${DEV_MAILPIT_HTTP_PORT:-18025}"
check_port "port-oidc" "${DEV_MOCK_OIDC_PORT:-18095}"

if [ -n "${MEMOH_TEST_POSTGRES_DSN:-}" ] || \
   [ -n "${MEMOH_TEST_AGENT_EVENTS_POSTGRES_DSN:-}" ] || \
   [ -n "${MEMOH_TEST_PGBOUNCER_ADDR:-}" ] || \
   [ -n "${MEMOH_TEST_REDIS_ADDR:-}" ] || \
   [ -n "${MEMOH_TEST_REDIS_CLUSTER_ADDRS:-}" ]; then
  printf "  [info] %-15s MEMOH_TEST_* configured (PG=%s, EventsPG=%s, PgBouncer=%s, Redis=%s, RedisCluster=%s)\n" \
    "test-infra" \
    "${MEMOH_TEST_POSTGRES_DSN:+set}" \
    "${MEMOH_TEST_AGENT_EVENTS_POSTGRES_DSN:+set}" \
    "${MEMOH_TEST_PGBOUNCER_ADDR:+set}" \
    "${MEMOH_TEST_REDIS_ADDR:+set}" \
    "${MEMOH_TEST_REDIS_CLUSTER_ADDRS:+set}"
else
  printf "  [info] %-15s MEMOH_TEST_* unset (run 'mise run test:infra:up' or let 'mise run test' start an ephemeral stack)\n" "test-infra"
fi

if [ "${missing}" -ne 0 ]; then
  echo "doctor: one or more required tools are missing; run 'mise install'" >&2
  exit 1
fi
