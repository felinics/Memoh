# shellcheck shell=bash
# Shared test-infrastructure lifecycle helpers for external PG18, PgBouncer, and Redis 8.
# Intentionally non-executable so mise does not register this file as a task.

test_infra_compose_file() {
  local lib_dir
  lib_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
  printf '%s\n' "${lib_dir}/../../deploy/dev/compose.test.yaml"
}

test_infra_port() {
  local project="$1"
  local compose_file="$2"
  local service="$3"
  local container_port="$4"
  local addr
  addr="$(docker compose -p "${project}" -f "${compose_file}" port "${service}" "${container_port}" 2>/dev/null | head -n 1 || true)"
  if [ -z "${addr}" ]; then
    echo "test-infra: failed to resolve host port for ${service}:${container_port} (project=${project})" >&2
    return 1
  fi
  printf '%s\n' "${addr##*:}"
}

with_test_infra() {
  # If the caller already supplies any MEMOH_TEST_* endpoint, pass through transparently
  # so external/CI or persistent `mise run test:infra:up` stacks are reused verbatim.
  if [ -n "${MEMOH_TEST_POSTGRES_DSN:-}" ] || [ -n "${MEMOH_TEST_REDIS_ADDR:-}" ] || [ -n "${MEMOH_TEST_PGBOUNCER_ADDR:-}" ]; then
    "$@"
    return $?
  fi

  local compose_file
  compose_file="$(test_infra_compose_file)"
  local pg_password="${MEMOH_TEST_PG_PASSWORD:-memoh_test_pg}"
  local project
  project="memoh-test-$$-$(date +%s)"

  (
    trap 'docker compose -p "${project}" -f "${compose_file}" down -v --remove-orphans >/dev/null 2>&1 || true' EXIT
    trap 'exit 130' INT
    trap 'exit 143' TERM

    MEMOH_TEST_COMPOSE_PROJECT="${project}" \
    MEMOH_TEST_PG_PASSWORD="${pg_password}" \
    MEMOH_TEST_PG_PORT="0" \
    MEMOH_TEST_PGBOUNCER_PORT="0" \
    MEMOH_TEST_REDIS_PORT="0" \
      docker compose -p "${project}" -f "${compose_file}" up -d --wait >/dev/null

    local pg_port pgbouncer_port redis_port
    pg_port="$(test_infra_port "${project}" "${compose_file}" postgres-test 5432)"
    pgbouncer_port="$(test_infra_port "${project}" "${compose_file}" pgbouncer-test 5432)"
    redis_port="$(test_infra_port "${project}" "${compose_file}" redis-test 6379)"

    export MEMOH_TEST_POSTGRES_DSN="postgres://postgres:${pg_password}@127.0.0.1:${pg_port}/postgres?sslmode=disable"
    export MEMOH_TEST_PGBOUNCER_ADDR="127.0.0.1:${pgbouncer_port}"
    export MEMOH_TEST_REDIS_ADDR="127.0.0.1:${redis_port}"

    "$@"
  )
}
