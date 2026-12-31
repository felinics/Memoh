// The local development stack: ports, Compose, PostgreSQL, configuration, devsim, and the web portal.
import { existsSync } from "node:fs";
import { join } from "node:path";

import { run } from "./run.mjs";

const { env } = process;

export const ports = {
  public: env.DEV_PUBLIC_PORT || "18080",
  internal: env.DEV_INTERNAL_PORT || "19090",
  pprof: env.DEV_PPROF_PORT || "6060",
  web: env.DEV_WEB_PORT || "3000",
  postgres: env.DEV_PG_PORT || "15432",
  redis: env.DEV_REDIS_PORT || "16379",
  mailpitHttp: env.DEV_MAILPIT_HTTP_PORT || "18025",
  mailpitSmtp: env.DEV_MAILPIT_SMTP_PORT || "11025",
  s3: env.DEV_S3_PORT || "19000",
  s3Console: env.DEV_S3_CONSOLE_PORT || "19001",
  mockOidc: env.DEV_MOCK_OIDC_PORT || "18095",
  grafana: env.DEV_GRAFANA_PORT || "13000",
  otlpGrpc: env.DEV_OTLP_GRPC_PORT || "14317",
  otlpHttp: env.DEV_OTLP_HTTP_PORT || "14318",
};

export const composeFiles = ["deploy/dev/compose.yaml"];

const rolePasswords = {
  postgres: "postgres_dev",
  role_migrator: "migrator_dev",
  role_app_tenant: "app_tenant_dev",
  role_admin_ro: "admin_ro_dev",
  role_admin_rw: "admin_rw_dev",
  role_worker: "worker_dev",
};

export const composeArgs = (files, args) => ["compose", ...files.flatMap((file) => ["-f", file]), ...args];

export function compose(files, args) {
  return run("docker", composeArgs(files, args));
}

export function composeLogs(files) {
  const service = env.SERVICE ? [env.SERVICE] : [];
  return compose(files, ["--profile", "obs", "--profile", "app", "logs", "-f", "--tail=100", ...service]);
}

function psql(files, role, execArgs, psqlArgs, caller) {
  if (!Object.hasOwn(rolePasswords, role)) {
    console.error(
      `${caller}: unsupported ROLE '${role}' (expected postgres, role_migrator, role_app_tenant, role_admin_ro, role_admin_rw, or role_worker)`,
    );
    process.exit(1);
  }
  return compose(files, [
    ...["exec", ...execArgs, "-e", "PAGER=cat", "-e", `PGPASSWORD=${rolePasswords[role]}`, "postgres"],
    ...["psql", "-X", ...psqlArgs, "-U", role, "-d", "memoh"],
  ]);
}

export function openPsql(files) {
  return psql(files, env.ROLE || "postgres", [], [], "psql");
}

export function runSql(files, role, sql, caller) {
  return psql(files, role, ["-T"], ["-v", "ON_ERROR_STOP=1", "-c", sql], caller);
}

export function queryFromEnv(files) {
  const { SQL: sql, TENANT_ID: tenant } = env;
  if (!sql) {
    console.error(
      "Usage: SQL='SELECT count(*) FROM public.iam_users;' [ROLE=role_admin_ro] [TENANT_ID=<uuid>] mise run db:query",
    );
    process.exit(1);
  }
  const scoped = tenant ? `BEGIN; SELECT set_config('app.tenant_id', '${tenant}', true); ${sql}; COMMIT;` : sql;
  return runSql(files, env.ROLE || "role_admin_ro", scoped, "db:query");
}

export function jobsStatus(files) {
  const sql =
    "SELECT queue, state, count(*) AS jobs, min(scheduled_at) AS oldest_scheduled_at, max(attempted_at) AS latest_attempt_at FROM public.river_job GROUP BY queue, state ORDER BY queue, state;";
  return runSql(files, "postgres", sql, "jobs:status");
}

/** CONFIG wins, then the untracked local file, then the default. */
export function resolveConfig(local, fallback) {
  return env.CONFIG || (existsSync(local) ? local : fallback);
}

export const ossConfig = () => resolveConfig("deploy/configs/oss.local.yaml", "deploy/configs/oss.yaml");

export function runDevsim(config, args) {
  return run("go", [
    ...["run", "./server/tools/devsim", `-config=${config}`],
    `-base-url=http://127.0.0.1:${ports.public}`,
    `-internal-url=http://127.0.0.1:${ports.internal}`,
    `-mailpit-url=http://127.0.0.1:${ports.mailpitHttp}`,
    `-smtp-addr=127.0.0.1:${ports.mailpitSmtp}`,
    ...args,
    ...(env.JSON === "1" ? ["-json"] : []),
  ]);
}

export const scenarioArgs = () => [`-scenario=${env.SCENARIO || "all"}`];
export const loadArgs = () => ["-continuous", `-rps=${env.RPS || "2"}`, `-duration=${env.DURATION || "5m"}`];

/** Installs frontend dependencies in each workspace that has none. */
export async function installWebDeps(workspaces = ["."]) {
  for (const dir of workspaces) {
    const initUI = join(dir, ".mise/lib/init-ui.sh");
    if (existsSync(initUI)) await run("bash", [initUI]);
    if (!existsSync(join(dir, "node_modules"))) await run("pnpm", ["--dir", dir, "install", "--frozen-lockfile"]);
  }
}

export async function startWeb(workspaces, app = "apps/web") {
  await installWebDeps(workspaces);
  await run("pnpm", ["--dir", app, "run", "dev"]);
}
