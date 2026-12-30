#!/usr/bin/env node
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { pathToFileURL } from "node:url";

import {
  MAIN_PACKAGE,
  NPM_DIR,
  decodeClientRelease,
  loadPlatforms,
  parsePackageVersion,
  sha512Integrity,
} from "./pack.mjs";

const LIFECYCLE_SCRIPTS = [
  "preinstall",
  "install",
  "postinstall",
  "preprepare",
  "prepare",
  "postprepare",
  "prepublish",
  "prepublishOnly",
];

function listTarEntries(tgzPath) {
  const verbose = execFileSync("tar", ["-tzvf", tgzPath], { encoding: "utf8" });
  const lines = verbose.split("\n").filter(Boolean);
  if (lines.length === 0) {
    throw new Error(`Empty tarball: ${tgzPath}`);
  }
  const names = [];
  for (const line of lines) {
    if (line[0] !== "-") {
      throw new Error(`Unsupported tar entry type in ${tgzPath}: ${line}`);
    }
    if (line.includes(" -> ")) {
      throw new Error(`Link entries are forbidden in ${tgzPath}: ${line}`);
    }
    const parts = line.trim().split(/\s+/);
    const name = parts.slice(parts.length - 1)[0];
    if (!name || name.startsWith("/") || name.includes("..") || name.includes("\\")) {
      throw new Error(`Unsafe tar entry name in ${tgzPath}: ${name}`);
    }
    names.push({ mode: line.slice(0, 10), name });
  }
  return names;
}

function assertNoLifecycleScripts(pkg, label) {
  if (!pkg.scripts) {
    return;
  }
  for (const name of LIFECYCLE_SCRIPTS) {
    if (Object.prototype.hasOwnProperty.call(pkg.scripts, name)) {
      throw new Error(`${label} defines forbidden lifecycle script: ${name}`);
    }
  }
}

function extractTar(tgzPath, dstDir) {
  fs.mkdirSync(dstDir, { recursive: true });
  execFileSync("tar", ["-xzf", tgzPath, "-C", dstDir]);
  return path.join(dstDir, "package");
}

function assertExactEntries(entries, expectedSet, label) {
  const seen = new Set();
  for (const item of entries) {
    if (seen.has(item.name)) {
      throw new Error(`Duplicate tar entry in ${label}: ${item.name}`);
    }
    seen.add(item.name);
    if (!expectedSet.has(item.name)) {
      throw new Error(`Unexpected tar entry in ${label}: ${item.name}`);
    }
  }
  for (const required of expectedSet) {
    if (!seen.has(required)) {
      throw new Error(`Missing required tar entry in ${label}: ${required}`);
    }
  }
}

function verifyPackageMeta({ manifest, item, dir, platforms, stage }) {
  const tgzPath = path.join(dir, item.file);
  if (!fs.lstatSync(tgzPath).isFile()) {
    throw new Error(`Artifact must be a regular file: ${item.file}`);
  }
  const actual = sha512Integrity(tgzPath);
  if (
    actual.sha512 !== item.sha512 ||
    actual.integrity !== item.integrity ||
    actual.size !== item.size
  ) {
    throw new Error(`Integrity mismatch for ${item.name} (${item.file})`);
  }

  const entries = listTarEntries(tgzPath);
  const pkgRoot = extractTar(tgzPath, path.join(stage, item.file.replace(/[^a-zA-Z0-9._-]/g, "_")));
  const pkg = JSON.parse(fs.readFileSync(path.join(pkgRoot, "package.json"), "utf8"));
  if (pkg.name !== item.name || pkg.version !== manifest.version) {
    throw new Error(`Package metadata mismatch in ${item.file}`);
  }
  assertNoLifecycleScripts(pkg, item.name);

  if (item.name === MAIN_PACKAGE) {
    assertExactEntries(
      entries,
      new Set(["package/package.json", "package/bin/memoh.cjs", "package/platforms.json"]),
      item.name,
    );
    if (!pkg.bin || pkg.bin.memoh !== "./bin/memoh.cjs") {
      throw new Error("Main package bin.memoh must point to ./bin/memoh.cjs");
    }
    if (!pkg.engines || pkg.engines.node !== ">=22") {
      throw new Error("Main package engines.node must be >=22");
    }
    const deps = pkg.optionalDependencies || {};
    const expectedPlatformNames = Object.values(platforms).map((p) => p.package).sort();
    const actualDepNames = Object.keys(deps).sort();
    if (
      expectedPlatformNames.length !== actualDepNames.length ||
      expectedPlatformNames.some((n, idx) => n !== actualDepNames[idx] || deps[n] !== manifest.version)
    ) {
      throw new Error("Main package optionalDependencies must pin all 6 platform packages to the exact version");
    }
    return { pkgRoot, pkg };
  }

  const entry = platforms[item.platform];
  if (!entry || entry.package !== item.name) {
    throw new Error(`Unknown platform package entry: ${item.name}`);
  }
  assertExactEntries(
    entries,
    new Set(["package/package.json", `package/bin/${entry.bin}`]),
    item.name,
  );
  if (
    !Array.isArray(pkg.os) ||
    pkg.os.length !== 1 ||
    pkg.os[0] !== entry.os ||
    !Array.isArray(pkg.cpu) ||
    pkg.cpu.length !== 1 ||
    pkg.cpu[0] !== entry.cpu
  ) {
    throw new Error(`Invalid os/cpu declaration in ${item.name}`);
  }
  if (entry.os !== "win32") {
    const binEntry = entries.find((e) => e.name === `package/bin/${entry.bin}`);
    if (!binEntry || binEntry.mode[3] !== "x") {
      throw new Error(`Binary in ${item.name} must be executable`);
    }
  }
  return { pkgRoot, pkg };
}

function verifyHostShim(mainRoot, hostPkgRoot, platforms, manifest, expectedHostTarget) {
  const entry = platforms[expectedHostTarget];
  const nodeModulesScope = path.join(mainRoot, "node_modules", "@felinics");
  fs.mkdirSync(nodeModulesScope, { recursive: true });
  const linkPath = path.join(nodeModulesScope, path.basename(entry.package));
  fs.cpSync(hostPkgRoot, linkPath, { recursive: true });

  const shim = path.join(mainRoot, "bin", "memoh.cjs");
  const versionOut = execFileSync(process.execPath, [shim, "--version"], {
    encoding: "utf8",
    env: { ...process.env, MEMOH_NO_PROFILE: "" },
  }).trim();
  if (versionOut !== `memoh ${manifest.version}`) {
    throw new Error(`Unexpected shim --version output: ${versionOut}`);
  }
  const jsonOut = execFileSync(process.execPath, [shim, "version", "--json"], {
    encoding: "utf8",
    env: { ...process.env, MEMOH_NO_PROFILE: "" },
  });
  const parsed = JSON.parse(jsonOut);
  if (parsed.version !== manifest.version || parsed.client_release !== manifest.client_release) {
    throw new Error(`Unexpected shim version --json output: ${jsonOut}`);
  }
}

export function verifyPackages({
  dir,
  requireAll = false,
  runHostSmoke = false,
  npmDir = NPM_DIR,
}) {
  const absDir = path.resolve(dir);
  const manifest = JSON.parse(fs.readFileSync(path.join(absDir, "manifest.json"), "utf8"));
  if (manifest.schema !== 1 || manifest.package !== MAIN_PACKAGE) {
    throw new Error("Invalid npm bundle manifest header");
  }
  const parsedVersion = parsePackageVersion(manifest.version);
  if (parsedVersion.prerelease) {
    if (manifest.client_release !== "0") {
      throw new Error("Manifest client_release must be 0 for prerelease versions");
    }
  } else if (
    manifest.client_release !== parsedVersion.release.toString() ||
    decodeClientRelease(manifest.client_release) !== manifest.version
  ) {
    throw new Error("Manifest version and client_release do not round-trip");
  }
  if (!Array.isArray(manifest.packages) || manifest.packages.length < 2) {
    throw new Error("Manifest must contain platform packages and main package");
  }
  if (manifest.packages.at(-1).name !== MAIN_PACKAGE) {
    throw new Error("Main package must be listed last in publish order");
  }

  const platforms = loadPlatforms(npmDir);
  if (requireAll) {
    const platformCount = Object.keys(platforms).length;
    if (manifest.packages.length !== platformCount + 1) {
      throw new Error(`Expected ${platformCount + 1} packages, got ${manifest.packages.length}`);
    }
  }

  const stage = fs.mkdtempSync(path.join(os.tmpdir(), "memoh-npm-verify-"));
  try {
    let mainRoot = null;
    const hostTarget = `${process.platform}-${process.arch}`;
    let hostPkgRoot = null;
    const seenNames = new Set();

    for (const item of manifest.packages) {
      if (seenNames.has(item.name)) {
        throw new Error(`Duplicate package in manifest: ${item.name}`);
      }
      seenNames.add(item.name);
      const { pkgRoot } = verifyPackageMeta({ manifest, item, dir: absDir, platforms, stage });
      if (item.name === MAIN_PACKAGE) {
        mainRoot = pkgRoot;
      } else if (item.platform === hostTarget) {
        hostPkgRoot = pkgRoot;
      }
    }

    if (runHostSmoke && mainRoot && hostPkgRoot) {
      verifyHostShim(mainRoot, hostPkgRoot, platforms, manifest, hostTarget);
    }
    return manifest;
  } finally {
    fs.rmSync(stage, { recursive: true, force: true });
  }
}

function parseCLI(argv) {
  let dir = "";
  let requireAll = false;
  let runHostSmoke = false;
  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    if (arg === "--dir" && i + 1 < argv.length) {
      dir = argv[++i];
    } else if (arg === "--all") {
      requireAll = true;
    } else if (arg === "--smoke") {
      runHostSmoke = true;
    } else {
      throw new Error(`Unknown or incomplete argument: ${arg}`);
    }
  }
  if (!dir) {
    throw new Error("Usage: verify.mjs --dir <packed-dir> [--all] [--smoke]");
  }
  return { dir, requireAll, runHostSmoke };
}

if (import.meta.url === pathToFileURL(process.argv[1] || "").href) {
  const args = parseCLI(process.argv.slice(2));
  verifyPackages(args);
}
