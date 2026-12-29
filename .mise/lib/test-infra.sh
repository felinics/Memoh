# shellcheck shell=bash
# Shared test-infrastructure lifecycle helpers for external PG18 (primary + agent events), PgBouncer,
# standalone Redis 8, and 3-master Redis 8 Cluster.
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

# Persistent cluster nodes advertise the same ports inside and outside the container.
test_infra_configure_cluster_ports() {
  local first="${MEMOH_TEST_REDIS_CLUSTER_PORT_1-26381}"
  local second="${MEMOH_TEST_REDIS_CLUSTER_PORT_2-26382}"
  local third="${MEMOH_TEST_REDIS_CLUSTER_PORT_3-26383}"
  local port index=0
  for port in "${first}" "${second}" "${third}"; do
    index=$((index + 1))
    if [[ ! "${port}" =~ ^[1-9][0-9]{0,4}$ ]] || (( port > 65535 )); then
      echo "test-infra: MEMOH_TEST_REDIS_CLUSTER_PORT_${index} must be a decimal port from 1 to 65535 without leading zeros" >&2
      return 1
    fi
    if (( port >= 16381 && port <= 16383 )); then
      echo "test-infra: MEMOH_TEST_REDIS_CLUSTER_PORT_${index} conflicts with the Redis Cluster bus (16381-16383)" >&2
      return 1
    fi
  done
  if [[ "${first}" == "${second}" || "${first}" == "${third}" || "${second}" == "${third}" ]]; then
    echo "test-infra: MEMOH_TEST_REDIS_CLUSTER_PORT_1, _2 and _3 must be distinct" >&2
    return 1
  fi
  # Keep Compose interpolation and port lookups on the same validated values.
  export MEMOH_TEST_REDIS_CLUSTER_PORT_1="${first}"
  export MEMOH_TEST_REDIS_CLUSTER_PORT_2="${second}"
  export MEMOH_TEST_REDIS_CLUSTER_PORT_3="${third}"
}

test_infra_alloc_three_ports() {
  node -e '
    const net = require("node:net");
    const listen = () => new Promise((resolve, reject) => {
      const srv = net.createServer();
      srv.unref();
      srv.on("error", reject);
      srv.listen(0, "127.0.0.1", () => resolve(srv));
    });
    (async () => {
      const servers = [await listen(), await listen(), await listen()];
      const ports = servers.map((s) => s.address().port);
      await Promise.all(servers.map((s) => new Promise((resolve) => s.close(resolve))));
      console.log(ports.join(" "));
    })().catch((err) => { console.error(err); process.exit(1); });
  '
}

with_test_infra() {
  # If the caller already supplies any MEMOH_TEST_* endpoint, pass through transparently
  # so external/CI or persistent `mise run test:infra:up` stacks are reused verbatim.
  if [ -n "${MEMOH_TEST_POSTGRES_DSN:-}" ] || \
     [ -n "${MEMOH_TEST_AGENT_EVENTS_POSTGRES_DSN:-}" ] || \
     [ -n "${MEMOH_TEST_REDIS_ADDR:-}" ] || \
     [ -n "${MEMOH_TEST_REDIS_CLUSTER_ADDRS:-}" ] || \
     [ -n "${MEMOH_TEST_PGBOUNCER_ADDR:-}" ]; then
    "$@"
    return $?
  fi

  local compose_file
  compose_file="$(test_infra_compose_file)"
  local pg_password="${MEMOH_TEST_PG_PASSWORD:-memoh_test_pg}"
  local project
  project="memoh-test-$$-$(date +%s)"

  (
    cleanup() {
      docker compose -p "${project}" -f "${compose_file}" down -v --remove-orphans >/dev/null 2>&1 || true
    }
    trap cleanup EXIT
    trap 'cleanup; exit 130' INT
    trap 'cleanup; exit 143' TERM

    local rc_port_1 rc_port_2 rc_port_3
    read -r rc_port_1 rc_port_2 rc_port_3 < <(test_infra_alloc_three_ports)

    MEMOH_TEST_COMPOSE_PROJECT="${project}" \
    MEMOH_TEST_PG_PASSWORD="${pg_password}" \
    MEMOH_TEST_PG_PORT="0" \
    MEMOH_TEST_EVENTS_PG_PORT="0" \
    MEMOH_TEST_PGBOUNCER_PORT="0" \
    MEMOH_TEST_REDIS_PORT="0" \
    MEMOH_TEST_REDIS_CLUSTER_PORT_1="${rc_port_1}" \
    MEMOH_TEST_REDIS_CLUSTER_PORT_2="${rc_port_2}" \
    MEMOH_TEST_REDIS_CLUSTER_PORT_3="${rc_port_3}" \
      docker compose -p "${project}" -f "${compose_file}" up -d --wait >/dev/null

    local pg_port events_pg_port pgbouncer_port redis_port
    pg_port="$(test_infra_port "${project}" "${compose_file}" postgres-test 5432)"
    events_pg_port="$(test_infra_port "${project}" "${compose_file}" postgres-events-test 5432)"
    pgbouncer_port="$(test_infra_port "${project}" "${compose_file}" pgbouncer-test 5432)"
    redis_port="$(test_infra_port "${project}" "${compose_file}" redis-test 6379)"

    export MEMOH_TEST_POSTGRES_DSN="postgres://postgres:${pg_password}@127.0.0.1:${pg_port}/postgres?sslmode=disable"
    export MEMOH_TEST_AGENT_EVENTS_POSTGRES_DSN="postgres://postgres:${pg_password}@127.0.0.1:${events_pg_port}/postgres?sslmode=disable"
    export MEMOH_TEST_PGBOUNCER_ADDR="127.0.0.1:${pgbouncer_port}"
    export MEMOH_TEST_REDIS_ADDR="127.0.0.1:${redis_port}"
    export MEMOH_TEST_REDIS_CLUSTER_ADDRS="127.0.0.1:${rc_port_1},127.0.0.1:${rc_port_2},127.0.0.1:${rc_port_3}"

    local rc=0
    "$@" || rc=$?
    trap - EXIT INT TERM
    cleanup
    exit "${rc}"
  )
}
