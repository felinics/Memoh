#!/usr/bin/env bash
#MISE description="Start persistent local test PG18 (tmpfs), PgBouncer, and Redis 8 stack"
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../../../lib/test-infra.sh
source "${script_dir}/../../../lib/test-infra.sh"

compose_file="$(test_infra_compose_file)"
project="${MEMOH_TEST_COMPOSE_PROJECT:-memoh-test}"

docker compose -p "${project}" -f "${compose_file}" up -d --wait

pg_port="$(test_infra_port "${project}" "${compose_file}" postgres-test 5432)"
pgbouncer_port="$(test_infra_port "${project}" "${compose_file}" pgbouncer-test 5432)"
redis_port="$(test_infra_port "${project}" "${compose_file}" redis-test 6379)"

echo "Test infrastructure ready (project=${project}):"
echo "  postgres-test:  127.0.0.1:${pg_port}"
echo "  pgbouncer-test: 127.0.0.1:${pgbouncer_port}"
echo "  redis-test:     127.0.0.1:${redis_port}"
echo "Export endpoints into your shell with:"
echo "  eval \"\$(mise run test:infra:env)\""
