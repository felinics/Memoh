// Port slots for `.worktree.env`, so parallel worktrees can each run a full development stack.
import { spawnSync } from "node:child_process";
import { readFileSync, writeFileSync } from "node:fs";
import { basename, join } from "node:path";

import { isListening } from "./net.mjs";
import { fail } from "./run.mjs";

export function slotPorts(slot) {
  const offset = slot * 200;
  return {
    postgres: 15432 + offset,
    eventsPostgres: 15433 + offset,
    redis: 16379 + offset,
    mailpitSmtp: 11025 + offset,
    mailpitHttp: 18025 + offset,
    s3: 19000 + offset,
    s3Console: 19001 + offset,
    mockOidc: 18095 + offset,
    public: 18080 + offset,
    internal: 19090 + offset,
    grafana: 13000 + offset,
    otlpGrpc: 14317 + offset,
    otlpHttp: 14318 + offset,
    pprof: 6060 + offset,
    web: 3000 + slot,
  };
}

export const localOrigins = (port) => `http://localhost:${port},http://127.0.0.1:${port}`;

export const dsn = (role, password, port, database = "memoh") =>
  `postgres://${role}:${password}@127.0.0.1:${port}/${database}?sslmode=disable`;

/** Development ports, and the server settings under `prefix` that point at them. */
export function serverEnv(prefix, ports) {
  const web = `http://localhost:${ports.web}`;
  const settings = {
    PUBLIC_HTTP__ADDR: `:${ports.public}`,
    INTERNAL_RPC__HTTP__ADDR: `:${ports.internal}`,
    DIAGNOSTICS__PPROF_ADDR: `127.0.0.1:${ports.pprof}`,
    EDGE__TRUSTED_ORIGINS: localOrigins(ports.web),
    DB__DSN: dsn("role_app_tenant", "app_tenant_dev", ports.postgres),
    WORKER_DB__DSN: dsn("role_worker", "worker_dev", ports.postgres),
    MIGRATOR__DSN: dsn("role_migrator", "migrator_dev", ports.postgres),
    AGENT_EVENTS__DB__DSN: dsn("role_worker", "worker_dev", ports.eventsPostgres, "memoh_agent_events"),
    AGENT_EVENTS_MIGRATOR__DSN: dsn("role_migrator", "migrator_dev", ports.eventsPostgres, "memoh_agent_events"),
    REDIS__ADDRS: `127.0.0.1:${ports.redis}`,
    IAM__PUBLIC_BASE_URL: `http://localhost:${ports.public}`,
    IAM__FRONTEND_BASE_URL: web,
    IAM__WEBAUTHN__RP_ID: "localhost",
    IAM__WEBAUTHN__RP_DISPLAY_NAME: "Memoh",
    IAM__WEBAUTHN__RP_ORIGINS: web,
    IAM__OAUTH__OIDC__ISSUER_URL: `http://127.0.0.1:${ports.mockOidc}/default`,
  };
  return {
    DEV_PG_PORT: ports.postgres,
    DEV_EVENTS_PG_PORT: ports.eventsPostgres,
    DEV_REDIS_PORT: ports.redis,
    DEV_MAILPIT_SMTP_PORT: ports.mailpitSmtp,
    DEV_MAILPIT_HTTP_PORT: ports.mailpitHttp,
    DEV_S3_PORT: ports.s3,
    DEV_S3_CONSOLE_PORT: ports.s3Console,
    DEV_S3_CORS_ORIGINS: localOrigins(ports.web),
    DEV_MOCK_OIDC_PORT: ports.mockOidc,
    DEV_PUBLIC_PORT: ports.public,
    DEV_WEB_PORT: ports.web,
    DEV_INTERNAL_PORT: ports.internal,
    DEV_GRAFANA_PORT: ports.grafana,
    DEV_OTLP_GRPC_PORT: ports.otlpGrpc,
    DEV_OTLP_HTTP_PORT: ports.otlpHttp,
    DEV_PPROF_PORT: ports.pprof,
    ...Object.fromEntries(Object.entries(settings).map(([key, value]) => [`${prefix}_${key}`, value])),
  };
}

/** The checksum printed by POSIX `cksum`. Project names of existing worktrees contain it. */
export function cksum(text) {
  const bytes = [...Buffer.from(text)];
  for (let length = bytes.length; length > 0; length >>>= 8) bytes.push(length & 0xff);
  let crc = 0;
  for (const byte of bytes) {
    crc ^= byte << 24;
    for (let bit = 0; bit < 8; bit += 1) crc = crc & 0x80000000 ? (crc << 1) ^ 0x04c11db7 : crc << 1;
  }
  return ~crc >>> 0;
}

function readEnvFile(dir) {
  try {
    return readFileSync(join(dir, ".worktree.env"), "utf8");
  } catch {
    return "";
  }
}

function claimedPorts() {
  const { stdout } = spawnSync("git", ["worktree", "list", "--porcelain"], { encoding: "utf8" });
  const worktrees = [...(stdout || "").matchAll(/^worktree (.+)$/gm)].map((match) => match[1]);
  const files = worktrees.flatMap((dir) => [readEnvFile(dir), readEnvFile(join(dir, "oss"))]);
  return new Set(files.flatMap((text) => [...text.matchAll(/^DEV_[A-Z0-9_]+_PORT=(\d+)$/gm)].map((match) => Number(match[1]))));
}

async function findFreeSlot(hash, entries) {
  const claimed = claimedPorts();
  for (let step = 0; step < 29; step += 1) {
    const slot = ((hash + step) % 29) + 1;
    const ports = Object.entries(entries(slot)).filter(([key]) => /^DEV_.+_PORT$/.test(key)).map(([, port]) => port);
    if (ports.some((port) => claimed.has(port))) continue;
    if (!(await Promise.all(ports.map(isListening))).includes(true)) return String(slot);
  }
  return fail("worktree:env: no free slot between 1 and 29");
}

/** Writes `.worktree.env` from `entries(slot)`. A rerun keeps the slot and project; SLOT selects another. */
export async function writeWorktreeEnv(entries) {
  const root = process.cwd();
  const hash = cksum(root);
  const [, oldProject, oldSlot] = /^COMPOSE_PROJECT_NAME=(memoh-wt-.*-s(\d+))$/m.exec(readEnvFile(".")) || [];
  const slot = process.env.SLOT || oldSlot || (await findFreeSlot(hash, entries));
  if (!/^([0-9]|[12][0-9])$/.test(slot)) {
    fail(`worktree:env: SLOT must be an integer between 0 and 29 (got '${slot}')`);
  }

  // The path hash keeps same-named worktrees from sharing Compose data.
  const slug = basename(root).toLowerCase().replace(/[^a-z0-9]+/g, "-").replace(/^-|-$/g, "") || "default";
  const project =
    slot === oldSlot ? oldProject : `memoh-wt-${slug}-${hash.toString(16).padStart(8, "0")}-s${slot}`;
  const values = entries(Number(slot));
  const lines = [
    `# Generated by 'mise run worktree:env' (slot=${slot}, offset=+${slot * 200}).`,
    "# Do not commit this file.",
    `COMPOSE_PROJECT_NAME=${project}`,
    ...Object.entries(values).map(([key, value]) => `${key}=${value}`),
  ];
  writeFileSync(".worktree.env", `${lines.join("\n")}\n`);
  console.log(`Wrote .worktree.env (project=${project}, slot=${slot})`);
  return values;
}
