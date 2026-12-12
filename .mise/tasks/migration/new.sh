#!/usr/bin/env bash
#MISE description="Scaffold a timestamped Goose SQL migration under server/db/migrations (NAME=<slug>)"
set -euo pipefail

if [ -z "${NAME:-}" ]; then
  echo "Usage: NAME=<snake_case_name> mise run migration:new" >&2
  exit 1
fi
if ! [[ "${NAME}" =~ ^[a-z][a-z0-9_]*$ ]]; then
  echo "migration:new: NAME must match ^[a-z][a-z0-9_]*$ (got '${NAME}')" >&2
  exit 1
fi
ts="$(date -u +%Y%m%d%H%M%S)"
file="server/db/migrations/${ts}_${NAME}.sql"
cat > "${file}" <<'EOF'
-- +goose Up
-- +goose StatementBegin
SET lock_timeout = '3s';

-- Add forward DDL statements here.
-- Remember: every tenant-scoped table with team_id must ENABLE and FORCE ROW LEVEL SECURITY.
-- +goose StatementEnd

-- +goose Down
-- +goose StatementBegin
SET lock_timeout = '3s';

-- Add rollback DDL statements here.
-- +goose StatementEnd
EOF
echo "Created ${file}"
