#!/usr/bin/env bash
#MISE description="Run migrations, load parameterized idempotent dev fixtures, and sync Mock OIDC (PROFILE=minimal|rich|scale, SPEC=, SEED=, AT=, SCALE=, JSON=1)"
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../lib/common.sh
source "${SCRIPT_DIR}/../lib/common.sh"

cfg="$(resolve_oss_config)"
oidc_out="deploy/dev/mock-oidc/config.local.yaml"

file_sha256() {
  if [ -f "$1" ]; then
    if command -v shasum >/dev/null 2>&1; then
      shasum -a 256 "$1" | awk '{print $1}'
    else
      sha256sum "$1" | awk '{print $1}'
    fi
  fi
}

before_hash="$(file_sha256 "${oidc_out}")"

args=(-config "${cfg}" -profile="${PROFILE:-rich}" -oidc-out="${oidc_out}")
[ -n "${SPEC:-}" ] && args+=(-spec="${SPEC}")
[ -n "${SEED:-}" ] && args+=(-seed="${SEED}")
[ -n "${AT:-}" ] && args+=(-at="${AT}")
[ -n "${SCALE:-}" ] && args+=(-scale="${SCALE}")
[ -n "${OWNERS:-}" ] && args+=(-owners="${OWNERS}")
[ -n "${ADMINS:-}" ] && args+=(-admins="${ADMINS}")
[ -n "${MEMBERS:-}" ] && args+=(-members="${MEMBERS}")
[ -n "${EXTRA_USERS:-}" ] && args+=(-extra-users="${EXTRA_USERS}")
[ -n "${EXTRA_TENANTS:-}" ] && args+=(-extra-tenants="${EXTRA_TENANTS}")
[ -n "${SECURITY_EVENTS:-}" ] && args+=(-security-events="${SECURITY_EVENTS}")
[ -n "${INBOX_ITEMS:-}" ] && args+=(-inbox-items="${INBOX_ITEMS}")
if [ "${JSON:-0}" = "1" ]; then
  args+=(-json)
fi
if [ "$#" -gt 0 ]; then
  args+=("$@")
fi

go run ./server/cmd/seed "${args[@]}"

after_hash="$(file_sha256 "${oidc_out}")"
if [ "${before_hash}" != "${after_hash}" ] && command -v docker >/dev/null 2>&1; then
  if [ -n "$(docker compose -f deploy/dev/compose.yaml ps -q --status running mock-oidc 2>/dev/null || true)" ]; then
    docker compose -f deploy/dev/compose.yaml restart mock-oidc >/dev/null
  fi
fi
