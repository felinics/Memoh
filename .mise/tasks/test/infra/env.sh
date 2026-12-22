#!/usr/bin/env bash
#MISE description="Print shell exports for the running local test PG18, PgBouncer, and Redis 8 stack"
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../../../lib/test-infra.sh
source "${script_dir}/../../../lib/test-infra.sh"

compose_file="$(test_infra_compose_file)"
project="${MEMOH_TEST_COMPOSE_PROJECT:-memoh-test}"
pg_password="${MEMOH_TEST_PG_PASSWORD:-memoh_test_pg}"

if ! pg_port="$(test_infra_port "${project}" "${compose_file}" postgres-test 5432 2>/dev/null)" || \
   ! pgbouncer_port="$(test_infra_port "${project}" "${compose_file}" pgbouncer-test 5432 2>/dev/null)" || \
   ! redis_port="$(test_infra_port "${project}" "${compose_file}" redis-test 6379 2>/dev/null)"; then
  echo "test:infra:env: test stack '${project}' is not running; start it with 'mise run test:infra:up'" >&2
  exit 1
fi

printf "export MEMOH_TEST_POSTGRES_DSN='postgres://postgres:%s@127.0.0.1:%s/postgres?sslmode=disable'\n" "${pg_password}" "${pg_port}"
printf "export MEMOH_TEST_PGBOUNCER_ADDR='127.0.0.1:%s'\n" "${pgbouncer_port}"
printf "export MEMOH_TEST_REDIS_ADDR='127.0.0.1:%s'\n" "${redis_port}"
