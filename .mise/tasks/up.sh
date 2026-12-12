#!/usr/bin/env bash
#MISE description="Start local infra (OBS=1 for Grafana), seed fixtures, and run memoh-oss with Air (WATCH=0 to disable reload)"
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
"${SCRIPT_DIR}/seed.sh" "$@"

if [ "${WATCH:-1}" = "0" ]; then
  exec go run ./server/cmd/memoh-oss -config "${cfg}"
fi
exec air -c server/.air.toml
