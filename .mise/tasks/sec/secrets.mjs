#!/usr/bin/env node
//MISE description="Scan repository for leaked secrets via gitleaks (supports GITLEAKS_LOG_OPTS for PR commit ranges)"
import { spawnSync } from "node:child_process";

import { fail, run } from "../../lib/run.mjs";

const succeeds = (command, args) => spawnSync(command, args, { stdio: "ignore" }).status === 0;
const installed = (command) => !spawnSync(command, ["--version"], { stdio: "ignore" }).error;

const inGit = succeeds("git", ["rev-parse", "--is-inside-work-tree"]);
const args = [inGit ? "git" : "dir", "--no-banner", "--redact", "--verbose", "--config", ".gitleaks.toml"];
if (inGit && process.env.GITLEAKS_LOG_OPTS) args.push("--log-opts", process.env.GITLEAKS_LOG_OPTS);
if (!inGit) args.push(".");

if (installed("gitleaks")) {
  await run("gitleaks", args);
} else if (installed("docker")) {
  const mount = `${process.cwd()}:/src:ro`;
  await run("docker", ["run", "--rm", "-v", mount, "-w", "/src", "zricethezav/gitleaks:v8.30.1", ...args]);
} else {
  fail("sec:secrets: neither gitleaks nor docker is available in PATH");
}
