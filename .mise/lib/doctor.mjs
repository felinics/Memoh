// Read-only checks of the toolchain, Docker, port settings, and local ports.
import { spawnSync } from "node:child_process";
import { existsSync } from "node:fs";

import { isListening } from "./net.mjs";
import { fail, hasCommand } from "./run.mjs";
import { ports } from "./stack.mjs";

const { env } = process;

/** Returns a command's combined output, or undefined if it is missing or fails. */
export function probe(command, args) {
  const { status, stdout, stderr } = spawnSync(command, args, { encoding: "utf8", stdio: ["ignore", "pipe", "pipe"] });
  return status === 0 ? `${stdout}${stderr}`.trim() : undefined;
}

export function report(status, label, text) {
  console.log(`  ${`[${status}]`.padEnd(6)} ${label.padEnd(15)} ${text}`);
}

export const firstLine = (output) => output.split("\n")[0];

/** Version arguments and the text to show, for tools that differ from `--version` and its first line. */
const versions = {
  go: [["version"]],
  pnpm: [["--version"], (out) => `pnpm ${out}`],
  buf: [["--version"], (out) => `buf ${out}`],
  sqlc: [["version"], (out) => `sqlc ${out}`],
  air: [["-v"], (out) => `air ${/v\d+\.\d+\.\d+/.exec(out)?.[0] ?? "installed"}`],
  govulncheck: [["-version"], (out) => out.replace(/\s+/g, " ")],
};

/** Prints the version of each tool and returns whether all of them work. */
export function checkTools(tools, overrides = {}) {
  let ok = true;
  for (const tool of tools) {
    const [args, format = firstLine] = overrides[tool] ?? versions[tool] ?? [["--version"]];
    const output = probe(tool, args);
    if (output !== undefined) {
      report("ok", tool, format(output));
    } else {
      report("miss", tool, hasCommand(tool) ? `'${tool} ${args.join(" ")}' failed` : "not found in PATH");
      ok = false;
    }
  }
  return ok;
}

export function checkDocker() {
  if (!hasCommand("docker")) return;
  const compose = probe("docker", ["compose", "version", "--short"]);
  if (compose !== undefined) report("ok", "docker-compose", compose);
  else report("warn", "docker-compose", "docker compose plugin not available");
  if (probe("docker", ["info"]) !== undefined) report("ok", "docker-daemon", "daemon reachable");
  else report("warn", "docker-daemon", "daemon not running (required for dev stack and integration tests)");
}

export function checkWorktreeEnv() {
  if (existsSync(".worktree.env")) {
    report("info", ".worktree.env", `loaded (${env.COMPOSE_PROJECT_NAME || "memoh-dev"})`);
  } else {
    report("info", "ports", "default ports (run 'mise run worktree:env' for parallel worktrees)");
  }
}

/** Describes the process that listens on a port, as far as the platform's tools can tell. */
async function portHolder(port) {
  if (hasCommand("lsof")) {
    const output = probe("lsof", ["-nP", `-iTCP:${port}`, "-sTCP:LISTEN", "-F", "pc"]) ?? "";
    const [, pid, command] = /^p(\d+)\n(?:.*\n)*?c(.+)$/m.exec(output) ?? [];
    return pid && `${command} (pid ${pid})`;
  }
  if (hasCommand("ss")) return probe("ss", ["-ltnp", `sport = :${port}`])?.split("\n")[1]?.trim().split(/\s+/).at(-1);
  return (await isListening(port)) ? "another process" : undefined;
}

export const portChecks = {
  "port-public": ports.public,
  "port-web": ports.web,
  "port-postgres": ports.postgres,
  "port-events-pg": env.DEV_EVENTS_PG_PORT || "15433",
  "port-mailpit": ports.mailpitHttp,
  "port-oidc": ports.mockOidc,
};

export async function checkPorts(checks) {
  for (const [label, port] of Object.entries(checks)) {
    const holder = await portHolder(port);
    if (holder) report("info", label, `:${port} in use by ${holder}`);
    else report("ok", label, `:${port} available`);
  }
}

export function checkTestInfra() {
  const keys = {
    PG: "MEMOH_TEST_POSTGRES_DSN",
    EventsPG: "MEMOH_TEST_AGENT_EVENTS_POSTGRES_DSN",
    PgBouncer: "MEMOH_TEST_PGBOUNCER_ADDR",
    Redis: "MEMOH_TEST_REDIS_ADDR",
    RedisCluster: "MEMOH_TEST_REDIS_CLUSTER_ADDRS",
  };
  const states = Object.entries(keys).map(([label, key]) => `${label}=${env[key] ? "set" : ""}`);
  if (Object.values(keys).some((key) => env[key])) {
    report("info", "test-infra", `MEMOH_TEST_* configured (${states.join(", ")})`);
  } else {
    report("info", "test-infra", "MEMOH_TEST_* unset (run 'mise run test:infra:up' or let 'mise run test' start an ephemeral stack)");
  }
}

export function finish(ok) {
  if (!ok) fail("doctor: one or more required tools are missing; run 'mise install'");
}
