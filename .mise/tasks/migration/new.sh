#!/usr/bin/env bash
#MISE description="Scaffold a UTC-timestamped Goose SQL migration under server/db/migrations (<slug>)"
set -euo pipefail

usage() {
  echo "Usage: mise run migration:new -- <snake_case_name>" >&2
}

if [ "$#" -ne 1 ]; then
  usage
  exit 1
fi

name="$1"
if ! [[ "${name}" =~ ^[a-z][a-z0-9_]*$ ]]; then
  echo "migration:new: name must match ^[a-z][a-z0-9_]*$ (got '${name}')" >&2
  exit 1
fi

format_utc_ts() {
  local epoch="$1"
  date -u -d "@${epoch}" +%Y%m%d%H%M%S 2>/dev/null || date -u -r "${epoch}" +%Y%m%d%H%M%S
}

version_exists_in_dir() {
  local ts="$1"
  local dir="$2"
  [ -n "${dir}" ] && [ -d "${dir}" ] && compgen -G "${dir}/${ts}_*.sql" >/dev/null
}

migrations_dir="server/db/migrations"
peer_dir="${PEER_MIGRATIONS_DIR:-}"
epoch="$(date -u +%s)"
ts="$(format_utc_ts "${epoch}")"
while version_exists_in_dir "${ts}" "${migrations_dir}" || version_exists_in_dir "${ts}" "${peer_dir}"; do
  epoch=$((epoch + 1))
  ts="$(format_utc_ts "${epoch}")"
done

file="${migrations_dir}/${ts}_${name}.sql"
set -C
cat > "${file}" <<'EOF'
-- +goose Up
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Add forward public.* DDL statements here (explicitly schema-qualify all public.<prefix>_* objects).
-- Remember: every tenant-scoped table with tenant_id must ENABLE and FORCE ROW LEVEL SECURITY.

-- +goose Down
SET lock_timeout = '2s';
SET statement_timeout = '30s';

-- Add rollback public.* DDL statements here.
EOF
echo "Created ${file}"
