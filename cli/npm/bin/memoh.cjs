#!/usr/bin/env node
"use strict";

const { spawnSync } = require("node:child_process");
const fs = require("node:fs");
const path = require("node:path");

const MIN_NODE_MAJOR = 22;
const MANAGED_ENV_KEYS = ["MEMOHD_TOOL_SOCKET", "MEMOHD_EXECUTION_ID"];
const CANDIDATE_ENV_KEYS = [
  "MEMOH_NPM_NODE",
  "MEMOH_NPM_PACKAGE_ROOT",
  "MEMOH_NPM_PLATFORM_ROOT",
];

function fail(message, code = 1) {
  process.stderr.write(`memoh: ${message}\n`);
  process.exit(code);
}

function checkNodeVersion() {
  const raw = process.versions && process.versions.node ? process.versions.node : "";
  const major = Number.parseInt(raw.split(".")[0], 10);
  if (!Number.isInteger(major) || major < MIN_NODE_MAJOR) {
    fail(`Node.js >= ${MIN_NODE_MAJOR} is required (found ${raw || "unknown"}).`);
  }
}

function readJSON(filePath) {
  return JSON.parse(fs.readFileSync(filePath, "utf8"));
}

function isManagedSession(env) {
  if (env.MEMOH_NO_PROFILE === "1") {
    return true;
  }
  return MANAGED_ENV_KEYS.some((key) => Object.prototype.hasOwnProperty.call(env, key));
}

function wantsCandidateHints(args, env) {
  if (isManagedSession(env) || args.length === 0) {
    return false;
  }
  if (args[0] === "setup") {
    return true;
  }
  return args[0] === "daemon" && args[1] === "register";
}

function resolvePlatformBinary(mainPkgDir) {
  const platforms = readJSON(path.join(mainPkgDir, "platforms.json"));
  const target = `${process.platform}-${process.arch}`;
  if (!Object.prototype.hasOwnProperty.call(platforms, target)) {
    fail(`unsupported platform: ${target}`);
  }
  const entry = platforms[target];
  const mainPkg = readJSON(path.join(mainPkgDir, "package.json"));

  let platformPkgJsonPath;
  try {
    platformPkgJsonPath = require.resolve(`${entry.package}/package.json`, {
      paths: [mainPkgDir],
    });
  } catch {
    fail(
      `missing platform package ${entry.package}; reinstall with: npm install -g --include=optional --ignore-scripts @felinics/memoh@latest`,
    );
  }

  const realPlatformPkgJson = fs.realpathSync(platformPkgJsonPath);
  const platformPkg = readJSON(realPlatformPkgJson);
  if (platformPkg.name !== entry.package || platformPkg.version !== mainPkg.version) {
    fail(
      `platform package version mismatch for ${entry.package} (expected ${mainPkg.version}, got ${platformPkg.version})`,
    );
  }

  const platformPkgDir = path.dirname(realPlatformPkgJson);
  const binaryPath = path.join(platformPkgDir, "bin", entry.bin);
  let info;
  try {
    info = fs.lstatSync(binaryPath);
  } catch {
    fail(`missing native executable in ${entry.package}`);
  }
  if (!info.isFile()) {
    fail(`native executable must be a regular file in ${entry.package}`);
  }
  const realBinary = fs.realpathSync(binaryPath);
  const rel = path.relative(platformPkgDir, realBinary);
  if (rel.startsWith("..") || path.isAbsolute(rel)) {
    fail(`native executable escapes ${entry.package}`);
  }

  return {
    binaryPath: realBinary,
    mainPkgDir: fs.realpathSync(mainPkgDir),
    platformPkgDir,
  };
}

function buildChildEnv(args, info) {
  const env = { ...process.env };
  for (const key of CANDIDATE_ENV_KEYS) {
    delete env[key];
  }
  if (wantsCandidateHints(args, env)) {
    env.MEMOH_NPM_NODE = process.execPath;
    env.MEMOH_NPM_PACKAGE_ROOT = info.mainPkgDir;
    env.MEMOH_NPM_PLATFORM_ROOT = info.platformPkgDir;
  }
  return env;
}

function main() {
  checkNodeVersion();
  const mainPkgDir = path.resolve(__dirname, "..");
  const args = process.argv.slice(2);
  const info = resolvePlatformBinary(mainPkgDir);
  const env = buildChildEnv(args, info);

  const onSigint = () => {};
  const onSigterm = () => {};
  process.on("SIGINT", onSigint);
  process.on("SIGTERM", onSigterm);

  const result = spawnSync(info.binaryPath, args, {
    stdio: "inherit",
    shell: false,
    env,
    cwd: process.cwd(),
  });

  process.off("SIGINT", onSigint);
  process.off("SIGTERM", onSigterm);

  if (result.error) {
    fail(`failed to start native executable: ${result.error.message}`);
  }
  if (result.signal) {
    process.kill(process.pid, result.signal);
    process.exit(1);
  }
  process.exit(typeof result.status === "number" ? result.status : 1);
}

main();
