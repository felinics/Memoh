#!/usr/bin/env node
//MISE description="Verify timer-only startup, recovery and disable safety on a fresh role-free PostgreSQL 18 cluster"
import { spawn, spawnSync } from "node:child_process";
import { randomBytes } from "node:crypto";
import { once } from "node:events";
import { closeSync, openSync } from "node:fs";
import { constants } from "node:os";
import { join } from "node:path";
import { setTimeout as sleep } from "node:timers/promises";

import { freePorts } from "../../lib/net.mjs";
import { capture, fail, run, tempDir } from "../../lib/run.mjs";
import { publishedPort, testCompose } from "../../lib/test-infra.mjs";

// Never use a caller's test endpoint: this fixture changes table ownership and RLS.
for (const key of Object.keys(process.env)) if (key.startsWith("MEMOH_")) delete process.env[key];

const secret = (bytes) => randomBytes(bytes).toString("hex");
const project = `memoh-owner-${secret(10)}`;
let composeStarted = false;
let server;
let cleanedUp = false;
let activeRuns = 0;
let interruptedSignal;

const signalExitCode = (signal) => 128 + (constants.signals[signal] ?? 1);

function stopServer() {
  if (!server?.pid || server.killed || server.exitCode !== null || server.signalCode !== null) return;
  server.kill();
}

function cleanup() {
  if (cleanedUp) return;
  cleanedUp = true;
  try {
    stopServer();
  } finally {
    if (composeStarted) {
      spawnSync("docker", testCompose(project, ["down", "-v"]), { stdio: "inherit" });
    }
  }
}

function handleSignal(signal) {
  interruptedSignal ??= signal;
  // Let run.mjs forward signals to an active child command before exiting.
  if (activeRuns > 0) return;
  process.exit(signalExitCode(signal));
}

// Register cleanup before tempDir() so the server stops and Compose goes down before work is removed.
process.on("exit", cleanup).on("SIGINT", handleSignal).on("SIGTERM", handleSignal);

const work = tempDir();
const binary = join(work, process.platform === "win32" ? "memoh-oss.exe" : "memoh-oss");

async function runStep(fn, ...args) {
  activeRuns += 1;
  try {
    return await fn(...args);
  } finally {
    activeRuns -= 1;
    if (interruptedSignal && activeRuns === 0) process.exit(signalExitCode(interruptedSignal));
  }
}

const psql = ["psql", "-XAtq", "-v", "ON_ERROR_STOP=1", "-U", "postgres", "-d", "postgres"];
const pg = (sql) =>
  runStep(capture, "docker", testCompose(project, ["exec", "-T", "postgres-test", ...psql]), { input: sql });

async function expectCount(expected, sql) {
  const count = (await pg(sql)).trim();
  if (count !== expected) fail(`test:owner: expected ${expected}, got '${count}' from: ${sql}`);
}

function expectRejection(message) {
  const res = spawnSync(binary, [], { cwd: work, encoding: "utf8", timeout: 20000 });
  if (res.error || !res.status || !(res.stdout + res.stderr).includes(message)) {
    fail(`Expected startup rejection: ${message}`);
  }
}

async function waitUntilReady(url) {
  const deadline = Date.now() + 25000;
  while (Date.now() < deadline) {
    try {
      if ((await fetch(url, { signal: AbortSignal.timeout(3000) })).ok) return;
    } catch {
      // Not listening yet.
    }
    await sleep(250);
  }
  fail(`test:owner: ${url} did not become ready`);
}

await runStep(run, "go", ["build", "-race", "-o", binary, "./server/cmd/memoh-oss"]);
composeStarted = true;
const password = secret(24);
await runStep(run, "docker", testCompose(project, ["up", "-d", "--wait", "postgres-test", "redis-test"]), {
  env: { MEMOH_TEST_PG_PASSWORD: password, MEMOH_TEST_PG_PORT: "0", MEMOH_TEST_REDIS_PORT: "0" },
});
const port = publishedPort(project, "postgres-test", 5432);
const redisPort = publishedPort(project, "redis-test", 6379);
if (!port || !redisPort) fail(`test-infra: failed to resolve the host ports of project ${project}`);
await expectCount("0", "SELECT count(*) FROM pg_roles WHERE rolname LIKE 'role_%'");

const [httpPort] = await freePorts(1);
const dsn = `postgres://postgres:${password}@127.0.0.1:${port}/postgres?sslmode=disable`;
Object.assign(process.env, {
  MEMOH_SECURITY__SECRET_KEY: secret(32),
  MEMOH_PUBLIC_HTTP__ADDR: `127.0.0.1:${httpPort}`,
  MEMOH_ENV: "production",
  MEMOH_SECURITY__TRANSPORT_MODE: "private_network",
  MEMOH_DB__DSN: dsn,
  MEMOH_DB__MAX_CONNS: "42",
  MEMOH_REDIS__ADDRS: `127.0.0.1:${redisPort}`,
  MEMOH_AGENT_WORKER__ENABLED: "true",
  MEMOH_AGENT_EVENTS__ENABLED: "false",
});

const log = openSync(join(work, "server.log"), "w");
try {
  server = spawn(binary, [], { cwd: work, stdio: ["ignore", log, log] });
} finally {
  closeSync(log);
}
const stopped = once(server, "exit");
await waitUntilReady(`http://127.0.0.1:${httpPort}/readyz`);
// No River job is seeded. Only the primary fallback scan can discover this timer.
await pg(`INSERT INTO agent_sessions(id,tenant_id,turn_clock,next_await_timeout_at)
VALUES (uuidv7(),uuidv7(),1,now()-interval '2 minutes');
INSERT INTO agent_session_commits(id,tenant_id,agent_session_id,commit_index,part_index,commit_type,payload)
SELECT uuidv7(),tenant_id,id,1,0,'Snapshot.PendingTools',jsonb_build_object('type','Snapshot.PendingTools',
  'calls',jsonb_build_array(jsonb_build_object('instance_id','owner_timer','call_id','c','name','await_event',
  'kind','await_event','arguments','{"message":"wait","timeout":60}'::jsonb,'await_meta','{"message":"wait"}'::jsonb,
  'timeout_at',next_await_timeout_at))) FROM agent_sessions;
SELECT 1 WHERE NOT EXISTS (SELECT FROM agent_session_commits WHERE commit_type='Work.CompletedTool')
  OR NOT EXISTS (SELECT FROM agentcore_jobs.river_job WHERE args->>'instance_id'='owner_timer' AND state='completed')
\\watch 2 c=45 m=1
`);
await expectCount(
  "1",
  "SELECT count(*) FROM agentcore_jobs.river_job WHERE args->>'instance_id'='owner_timer' AND state='completed'",
);
await expectCount(
  "1",
  "SELECT count(*) FROM agent_session_commits WHERE commit_type='Work.CompletedTool' AND payload::text LIKE '%timed_out%'",
);
server.kill("SIGTERM");
const [code] = await stopped;
server = undefined;
if (code !== 0) fail(`test:owner: the server exited with ${code} after SIGTERM`);

await pg(`TRUNCATE agent_sessions CASCADE;
INSERT INTO agent_sessions(id,tenant_id,turn_clock,turn_open) VALUES (uuidv7(),uuidv7(),1,true);
INSERT INTO agent_session_commits(id,tenant_id,agent_session_id,commit_index,part_index,commit_type,payload)
SELECT uuidv7(), tenant_id, id, 1, 0, 'Snapshot.PendingTools',
  '{"type":"Snapshot.PendingTools","calls":[{"instance_id":"owner_dynamic","call_id":"c","name":"await_event","kind":"await_event",
    "arguments":{"events":["terminal:owner:exited"],"message":"wait","timeout":60},
    "await_meta":{"event_ids":["terminal:owner:exited"],"message":"wait"},"timeout_at":"2030-01-01T00:00:00Z"}]}'::jsonb FROM agent_sessions;
`);
expectRejection("active dynamic await_event wait owner_dynamic");
await pg("UPDATE agent_sessions SET turn_open=false, next_await_timeout_at=now()");
expectRejection("active dynamic await_event wait owner_dynamic");
await pg(
  "TRUNCATE agent_session_commits; INSERT INTO agent_session_completion_intents(tenant_id,session_id,seq,operation) SELECT tenant_id,id,1,'reset' FROM agent_sessions",
);
expectRejection("unacknowledged completion relay intents");
await pg("TRUNCATE agent_sessions CASCADE; ALTER TABLE agent_sessions NO FORCE ROW LEVEL SECURITY");
expectRejection("role_system_ro");
await pg(
  "ALTER TABLE agent_sessions FORCE ROW LEVEL SECURITY; ALTER TABLE agent_session_commits DISABLE ROW LEVEL SECURITY",
);
expectRejection("role_system_ro");
await pg(`ALTER TABLE agent_session_commits ENABLE ROW LEVEL SECURITY;
CREATE ROLE limited_owner NOLOGIN NOSUPERUSER NOBYPASSRLS;
ALTER TABLE agent_sessions OWNER TO limited_owner;
ALTER TABLE agent_session_commits OWNER TO limited_owner;
ALTER TABLE agent_session_completion_intents OWNER TO limited_owner;
`);
process.env.MEMOH_MIGRATOR__DSN = dsn;
process.env.MEMOH_DB__DSN = `${dsn}&role=limited_owner`;
expectRejection("role_system_ro");
