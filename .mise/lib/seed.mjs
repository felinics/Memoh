// Development fixtures and the Mock OIDC configuration rendered from them.
import { spawnSync } from "node:child_process";
import { existsSync, readFileSync } from "node:fs";

import { capture, run } from "./run.mjs";
import { composeArgs, composeFiles, ossConfig } from "./stack.mjs";

const { env } = process;

export const oidcFile = "deploy/dev/mock-oidc/config.local.yaml";

/** Turns set environment variables into seed flags: STAFF_PER_ROLE=2 becomes -staff-per-role=2. */
function envFlags(names) {
  return names.filter((name) => env[name]).map((name) => `-${name.toLowerCase().replaceAll("_", "-")}=${env[name]}`);
}

const profileFlags = () => [`-profile=${env.PROFILE || "rich"}`, `-oidc-out=${oidcFile}`];

/** Renders the Mock OIDC configuration without a database, so the container can mount it. */
export function renderOidc(names, args) {
  return run("go", ["run", "./server/cmd/seed", "-render-oidc-only", ...profileFlags(), ...envFlags(names), ...args]);
}

/** Runs `seed` and restarts a running Mock OIDC if its configuration changed. */
export async function syncOidc(files, seed) {
  const read = () => (existsSync(oidcFile) ? readFileSync(oidcFile, "utf8") : "");
  const before = read();
  await seed();
  if (read() === before) return;
  const { stdout } = spawnSync("docker", composeArgs(files, ["ps", "-q", "--status", "running", "mock-oidc"]), {
    encoding: "utf8",
    stdio: ["ignore", "pipe", "ignore"],
  });
  if (stdout?.trim()) await capture("docker", composeArgs(files, ["restart", "mock-oidc"]));
}

/** Loads fixtures. `names` lists the environment variables that become seed flags. */
export function seedFixtures(files, config, names, args) {
  const json = env.JSON === "1" ? ["-json"] : [];
  const flags = ["-config", config, ...profileFlags(), ...envFlags(names), ...json, ...args];
  return syncOidc(files, () => run("go", ["run", "./server/cmd/seed", ...flags]));
}

export function seedOss(args = []) {
  const names = ["SPEC", "SEED", "AT", "SCALE", "OWNERS", "ADMINS", "MEMBERS", "EXTRA_USERS", "EXTRA_TENANTS"];
  return seedFixtures(composeFiles, ossConfig(), [...names, "SECURITY_EVENTS", "INBOX_ITEMS"], args);
}
