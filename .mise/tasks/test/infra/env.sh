#!/usr/bin/env bash
#MISE description="Print shell exports for the running local test PG18 (primary + events), PgBouncer, Redis 8, and Redis 8 Cluster stack"
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../../../lib/test-infra.sh
source "${script_dir}/../../../lib/test-infra.sh"

compose_file="$(test_infra_compose_file)"
project="${MEMOH_TEST_COMPOSE_PROJECT:-memoh-test}"
pg_password="${MEMOH_TEST_PG_PASSWORD:-memoh_test_pg}"
test_infra_configure_cluster_ports

if ! pg_port="$(test_infra_port "${project}" "${compose_file}" postgres-test 5432 2>/dev/null)" || \
   ! events_pg_port="$(test_infra_port "${project}" "${compose_file}" postgres-events-test 5432 2>/dev/null)" || \
   ! pgbouncer_port="$(test_infra_port "${project}" "${compose_file}" pgbouncer-test 5432 2>/dev/null)" || \
   ! redis_port="$(test_infra_port "${project}" "${compose_file}" redis-test 6379 2>/dev/null)" || \
   ! rc_port_1="$(test_infra_port "${project}" "${compose_file}" redis-cluster-test "${MEMOH_TEST_REDIS_CLUSTER_PORT_1}" 2>/dev/null)" || \
   ! rc_port_2="$(test_infra_port "${project}" "${compose_file}" redis-cluster-test "${MEMOH_TEST_REDIS_CLUSTER_PORT_2}" 2>/dev/null)" || \
   ! rc_port_3="$(test_infra_port "${project}" "${compose_file}" redis-cluster-test "${MEMOH_TEST_REDIS_CLUSTER_PORT_3}" 2>/dev/null)"; then
  echo "test:infra:env: test stack '${project}' is not running; start it with 'mise run test:infra:up'" >&2
  exit 1
fi

printf "export MEMOH_TEST_POSTGRES_DSN='postgres://postgres:%s@127.0.0.1:%s/postgres?sslmode=disable'\n" "${pg_password}" "${pg_port}"
printf "export MEMOH_TEST_AGENT_EVENTS_POSTGRES_DSN='postgres://postgres:%s@127.0.0.1:%s/postgres?sslmode=disable'\n" "${pg_password}" "${events_pg_port}"
printf "export MEMOH_TEST_PGBOUNCER_ADDR='127.0.0.1:%s'\n" "${pgbouncer_port}"
printf "export MEMOH_TEST_REDIS_ADDR='127.0.0.1:%s'\n" "${redis_port}"
printf "export MEMOH_TEST_REDIS_CLUSTER_ADDRS='127.0.0.1:%s,127.0.0.1:%s,127.0.0.1:%s'\n" "${rc_port_1}" "${rc_port_2}" "${rc_port_3}"
