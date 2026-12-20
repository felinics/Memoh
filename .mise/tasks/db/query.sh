#!/usr/bin/env bash
#MISE description="Run a non-interactive SQL query against local PG18 (SQL='...', ROLE=role_admin_ro, optional TENANT_ID=...)"
set -euo pipefail

SCRIPT_DIR="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../../lib/common.sh
source "${SCRIPT_DIR}/../../lib/common.sh"

if [ -z "${SQL:-}" ]; then
  echo "Usage: SQL='SELECT count(*) FROM public.iam_users;' [ROLE=role_admin_ro] [TENANT_ID=<uuid>] mise run db:query" >&2
  exit 1
fi

role="${ROLE:-role_admin_ro}"
pw="$(pg_role_password "${role}" "db:query")"

if [ -n "${TENANT_ID:-}" ]; then
  exec docker compose -f deploy/dev/compose.yaml exec -T \
    -e PAGER=cat -e PGPASSWORD="${pw}" postgres \
    psql -X -v ON_ERROR_STOP=1 -U "${role}" -d memoh \
    -c "BEGIN; SELECT set_config('app.tenant_id', '${TENANT_ID}', true); ${SQL}; COMMIT;"
fi

exec docker compose -f deploy/dev/compose.yaml exec -T \
  -e PAGER=cat -e PGPASSWORD="${pw}" postgres \
  psql -X -v ON_ERROR_STOP=1 -U "${role}" -d memoh -c "${SQL}"
