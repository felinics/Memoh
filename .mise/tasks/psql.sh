#!/usr/bin/env bash
#MISE description="Open interactive psql shell against local PG18 (ROLE=postgres|role_admin_ro|role_app_tenant|...)"
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../lib/common.sh
source "${SCRIPT_DIR}/../lib/common.sh"

role="${ROLE:-postgres}"
pw="$(pg_role_password "${role}" "psql")"

exec docker compose -f deploy/dev/compose.yaml exec \
  -e PAGER=cat -e PGPASSWORD="${pw}" postgres \
  psql -X -U "${role}" -d memoh
