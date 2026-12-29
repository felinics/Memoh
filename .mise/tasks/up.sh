#!/usr/bin/env bash
#MISE description="Start local infra (OBS=1 for Grafana), seed fixtures, and run memoh-oss with Air (WATCH=0 to disable reload, WEB=1 for customer portal)"
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../lib/common.sh
source "${SCRIPT_DIR}/../lib/common.sh"

oidc_out="deploy/dev/mock-oidc/config.local.yaml"
render_args=(-profile="${PROFILE:-rich}" -render-oidc-only -oidc-out="${oidc_out}")
[ -n "${SPEC:-}" ] && render_args+=(-spec="${SPEC}")
[ -n "${SEED:-}" ] && render_args+=(-seed="${SEED}")
[ -n "${SCALE:-}" ] && render_args+=(-scale="${SCALE}")
[ -n "${OWNERS:-}" ] && render_args+=(-owners="${OWNERS}")
[ -n "${ADMINS:-}" ] && render_args+=(-admins="${ADMINS}")
[ -n "${MEMBERS:-}" ] && render_args+=(-members="${MEMBERS}")
if [ "$#" -gt 0 ]; then
  render_args+=("$@")
fi
go run ./server/cmd/seed "${render_args[@]}"

if [ "${OBS:-0}" = "1" ]; then
  docker compose -f deploy/dev/compose.yaml --profile obs up -d --wait
else
  docker compose -f deploy/dev/compose.yaml up -d --wait
fi

cfg="$(resolve_oss_config)"
export DEV_CONFIG="${cfg}"
# Only the standalone server accepts client distribution settings.
env -u MEMOH_WORKSPACE__CLI_ASSETS_DIR -u MEMOH_WORKSPACE__CLI_RELEASE_BASE_URL "${SCRIPT_DIR}/seed.sh" "$@"

if [ -z "${MEMOH_WORKSPACE__CLI_ASSETS_DIR:-}" ] && [ -z "${MEMOH_WORKSPACE__CLI_RELEASE_BASE_URL:-}" ]; then
  mise run workspace:dev
  export MEMOH_WORKSPACE__CLI_ASSETS_DIR="$PWD/tmp/workspace-client"
fi

bg_pids=()
cleanup_bg() {
  local pid
  if [ "${#bg_pids[@]}" -eq 0 ]; then
    return 0
  fi
  for pid in "${bg_pids[@]}"; do
    kill "${pid}" 2>/dev/null || true
  done
  for pid in "${bg_pids[@]}"; do
    wait "${pid}" 2>/dev/null || true
  done
  bg_pids=()
}

if [ "${WEB:-0}" = "1" ]; then
  ensure_oss_web_deps
  trap cleanup_bg EXIT INT TERM
  echo "=== Local Dev URLs (${COMPOSE_PROJECT_NAME:-memoh-dev}) ==="
  echo "  Web Portal : http://localhost:${DEV_WEB_PORT:-3000}"
  echo "  Public API : http://127.0.0.1:${DEV_PUBLIC_PORT:-18080}  |  Mailpit UI : http://127.0.0.1:${DEV_MAILPIT_HTTP_PORT:-18025}"
  echo "  TOTP Helper: mise run dev:totp"
  echo "==============================================="
  pnpm --dir apps/web run dev &
  bg_pids+=("$!")
  if [ "${WATCH:-1}" = "0" ]; then
    go run ./server/cmd/memoh-oss -config "${cfg}"
  else
    air -c server/.air.toml
  fi
  exit $?
fi

if [ "${WATCH:-1}" = "0" ]; then
  exec go run ./server/cmd/memoh-oss -config "${cfg}"
fi
exec air -c server/.air.toml
