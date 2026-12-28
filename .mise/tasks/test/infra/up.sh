#!/usr/bin/env bash
#MISE description="Start persistent local test PG18 (primary + events tmpfs), PgBouncer, Redis 8, and Redis 8 Cluster stack"
set -euo pipefail

script_dir="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck source=../../../lib/test-infra.sh
source "${script_dir}/../../../lib/test-infra.sh"

compose_file="$(test_infra_compose_file)"
project="${MEMOH_TEST_COMPOSE_PROJECT:-memoh-test}"
test_infra_configure_cluster_ports

docker compose -p "${project}" -f "${compose_file}" up -d --wait

pg_port="$(test_infra_port "${project}" "${compose_file}" postgres-test 5432)"
events_pg_port="$(test_infra_port "${project}" "${compose_file}" postgres-events-test 5432)"
pgbouncer_port="$(test_infra_port "${project}" "${compose_file}" pgbouncer-test 5432)"
redis_port="$(test_infra_port "${project}" "${compose_file}" redis-test 6379)"
rc_port_1="$(test_infra_port "${project}" "${compose_file}" redis-cluster-test "${MEMOH_TEST_REDIS_CLUSTER_PORT_1}")"
rc_port_2="$(test_infra_port "${project}" "${compose_file}" redis-cluster-test "${MEMOH_TEST_REDIS_CLUSTER_PORT_2}")"
rc_port_3="$(test_infra_port "${project}" "${compose_file}" redis-cluster-test "${MEMOH_TEST_REDIS_CLUSTER_PORT_3}")"

echo "Test infrastructure ready (project=${project}):"
echo "  postgres-test:        127.0.0.1:${pg_port}"
echo "  postgres-events-test: 127.0.0.1:${events_pg_port}"
echo "  pgbouncer-test:       127.0.0.1:${pgbouncer_port}"
echo "  redis-test:           127.0.0.1:${redis_port}"
echo "  redis-cluster-test:   127.0.0.1:${rc_port_1},127.0.0.1:${rc_port_2},127.0.0.1:${rc_port_3}"
echo "Export endpoints into your shell with:"
echo "  eval \"\$(mise run test:infra:env)\""
