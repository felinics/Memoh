// Lifecycle of the external PG18 (primary + agent events), PgBouncer, Redis 8, and Redis 8 Cluster test stack.
import { spawnSync } from "node:child_process";
import { join } from "node:path";

import { freePorts } from "./net.mjs";
import { capture, fail, run } from "./run.mjs";

const { env } = process;

const composeFile = join(import.meta.dirname, "../../deploy/dev/compose.test.yaml");
const endpointKeys = [
  "MEMOH_TEST_POSTGRES_DSN",
  "MEMOH_TEST_AGENT_EVENTS_POSTGRES_DSN",
  "MEMOH_TEST_PGBOUNCER_ADDR",
  "MEMOH_TEST_REDIS_ADDR",
  "MEMOH_TEST_REDIS_CLUSTER_ADDRS",
];

export const testProject = env.MEMOH_TEST_COMPOSE_PROJECT || "memoh-test";
export const testCompose = (project, args) => ["compose", "-p", project, "-f", composeFile, ...args];

/** Returns the published host port, or undefined if the service is not running. */
export function publishedPort(project, service, containerPort) {
  const { stdout } = spawnSync("docker", testCompose(project, ["port", service, String(containerPort)]), {
    encoding: "utf8",
    stdio: ["ignore", "pipe", "ignore"],
  });
  return /:(\d+)\s*$/.exec((stdout || "").split("\n")[0])?.[1];
}

/** Persistent cluster nodes advertise the same ports inside and outside the container. */
export function configureClusterPorts() {
  const ports = [1, 2, 3].map((index) => {
    const name = `MEMOH_TEST_REDIS_CLUSTER_PORT_${index}`;
    const port = env[name] ?? String(26380 + index);
    if (!/^[1-9][0-9]{0,4}$/.test(port) || Number(port) > 65535) {
      fail(`test-infra: ${name} must be a decimal port from 1 to 65535 without leading zeros`);
    }
    if (Number(port) >= 16381 && Number(port) <= 16383) {
      fail(`test-infra: ${name} conflicts with the Redis Cluster bus (16381-16383)`);
    }
    // Keep Compose interpolation and port lookups on the same validated values.
    env[name] = port;
    return port;
  });
  if (new Set(ports).size !== 3) fail("test-infra: MEMOH_TEST_REDIS_CLUSTER_PORT_1, _2 and _3 must be distinct");
  return ports;
}

/** Looks up the host ports of a running stack. A stopped service has an undefined port. */
export function stackPorts(project, clusterPorts) {
  return {
    postgres: publishedPort(project, "postgres-test", 5432),
    events: publishedPort(project, "postgres-events-test", 5432),
    pgbouncer: publishedPort(project, "pgbouncer-test", 5432),
    redis: publishedPort(project, "redis-test", 6379),
    cluster: clusterPorts.map((port) => publishedPort(project, "redis-cluster-test", port)),
  };
}

export const isComplete = (ports) => Object.values(ports).flat().every(Boolean);

export function endpoints(ports) {
  const password = env.MEMOH_TEST_PG_PASSWORD || "memoh_test_pg";
  const dsn = (port) => `postgres://postgres:${password}@127.0.0.1:${port}/postgres?sslmode=disable`;
  const values = [
    dsn(ports.postgres),
    dsn(ports.events),
    `127.0.0.1:${ports.pgbouncer}`,
    `127.0.0.1:${ports.redis}`,
    ports.cluster.map((port) => `127.0.0.1:${port}`).join(","),
  ];
  return Object.fromEntries(endpointKeys.map((key, i) => [key, values[i]]));
}

/**
 * Points MEMOH_TEST_* at a stack that is removed when the task exits.
 * If the caller already supplies any endpoint, that stack is reused as is.
 */
export async function ensureTestInfra() {
  if (endpointKeys.some((key) => env[key])) return;

  const project = `memoh-test-${process.pid}-${Math.floor(Date.now() / 1000)}`;
  process.on("exit", () => {
    spawnSync("docker", testCompose(project, ["down", "-v", "--remove-orphans"]), { stdio: "ignore" });
  });
  const clusterPorts = await freePorts(3);
  await capture("docker", testCompose(project, ["up", "-d", "--wait"]), {
    env: {
      MEMOH_TEST_COMPOSE_PROJECT: project,
      MEMOH_TEST_PG_PASSWORD: env.MEMOH_TEST_PG_PASSWORD || "memoh_test_pg",
      MEMOH_TEST_PG_PORT: "0",
      MEMOH_TEST_EVENTS_PG_PORT: "0",
      MEMOH_TEST_PGBOUNCER_PORT: "0",
      MEMOH_TEST_REDIS_PORT: "0",
      ...Object.fromEntries(clusterPorts.map((port, i) => [`MEMOH_TEST_REDIS_CLUSTER_PORT_${i + 1}`, String(port)])),
    },
  });
  const ports = { ...stackPorts(project, []), cluster: clusterPorts };
  if (!isComplete(ports)) fail(`test-infra: failed to resolve the host ports of project ${project}`);
  Object.assign(env, endpoints(ports));
}

/** Runs `go test -race` against the test stack. MEMOH_REQUIRE_INTEGRATION=1 also rejects skipped tests. */
export async function goTestRace(packages) {
  await ensureTestInfra();
  const args = ["test", "-race", "-count=1", ...packages];
  if (env.MEMOH_REQUIRE_INTEGRATION === "1") {
    await run(process.execPath, [".github/scripts/go-test-zero-skip.mjs", "--", "go", ...args]);
  } else {
    await run("go", args);
  }
}
