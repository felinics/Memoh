import assert from "node:assert/strict";
import { execFileSync, spawnSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";

import {
  MAIN_PACKAGE,
  NPM_DIR,
  decodeClientRelease,
  encodeClientRelease,
  loadPlatforms,
  packPackages,
  parsePackageVersion,
  sha512Integrity,
} from "../../cli/npm/scripts/pack.mjs";
import { verifyPackages } from "../../cli/npm/scripts/verify.mjs";

function makeTempDir(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "memoh-npm-test-"));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  return dir;
}

function makeStubPrebuiltMap(t, platforms, version) {
  const dir = makeTempDir(t);
  const clientRelease = parsePackageVersion(version).release.toString();
  const map = {};
  for (const [target, entry] of Object.entries(platforms)) {
    const file = path.join(dir, `${target}-${entry.bin}`);
    if (entry.os === "win32") {
      fs.writeFileSync(file, `MZ-stub-${target}\n`);
    } else {
      const script = `#!/bin/sh
set -eu
if [ "\${1:-}" = "--version" ]; then
  printf 'memoh %s\\n' '${version}'
  exit 0
fi
if [ "\${1:-}" = "version" ] && [ "\${2:-}" = "--json" ]; then
  printf '{"name":"memoh","version":"%s","client_release":"%s"}\\n' '${version}' '${clientRelease}'
  exit 0
fi
if [ "\${1:-}" = "dump-env" ]; then
  printf 'NODE=%s\\nPKG=%s\\nPLAT=%s\\nCWD=%s\\n' "\${MEMOH_NPM_NODE:-}" "\${MEMOH_NPM_PACKAGE_ROOT:-}" "\${MEMOH_NPM_PLATFORM_ROOT:-}" "$PWD"
  exit 0
fi
if [ "\${1:-}" = "setup" ] || { [ "\${1:-}" = "daemon" ] && [ "\${2:-}" = "register" ]; }; then
  printf 'NODE=%s\\nPKG=%s\\nPLAT=%s\\n' "\${MEMOH_NPM_NODE:-}" "\${MEMOH_NPM_PACKAGE_ROOT:-}" "\${MEMOH_NPM_PLATFORM_ROOT:-}"
  exit 0
fi
if [ "\${1:-}" = "exit" ]; then
  exit "\${2:-1}"
fi
printf 'args:%s\\n' "$*"
`;
      fs.writeFileSync(file, script, { mode: 0o755 });
    }
    map[target] = file;
  }
  return map;
}

test("BigInt SemVer and client_release encoding round-trip without precision loss", () => {
  const cases = [
    ["0.0.1", "1"],
    ["0.1.0", "1000000"],
    ["1.0.0", "1000000000000"],
    ["2.0.0", "2000000000000"],
    ["2.3.4", "2000003000004"],
    ["2.10.0", "2000010000000"],
    ["999999.999999.999999", "999999999999999999"],
  ];
  for (const [semver, decimal] of cases) {
    assert.equal(encodeClientRelease(semver).toString(), decimal);
    assert.equal(decodeClientRelease(decimal), semver);
    assert.equal(decodeClientRelease(BigInt(decimal)), semver);
  }
  for (const bad of [
    "0.0.0",
    "01.0.0",
    "1.02.0",
    "1.0.03",
    "-1.0.0",
    "+1.0.0",
    " 1.0.0",
    "1.0.0 ",
    "1.0.0-alpha.1",
    "1.0.0+build.1",
    "1000000.0.0",
    "1.0",
    "",
  ]) {
    assert.throws(() => encodeClientRelease(bad), `expected reject for ${JSON.stringify(bad)}`);
  }
  for (const bad of ["0", "01", "1000000000000000000", "-1", "1.0", 42]) {
    assert.throws(() => decodeClientRelease(bad), `expected reject for ${JSON.stringify(bad)}`);
  }
});

test("pack and verify produce all 7 packages with exact pins and zero lifecycle scripts", (t) => {
  const platforms = loadPlatforms();
  const version = "2.3.4";
  const outDir = makeTempDir(t);
  const prebuiltMap = makeStubPrebuiltMap(t, platforms, version);

  const manifest = packPackages({ version, outDir, prebuiltMap });
  assert.equal(manifest.package, MAIN_PACKAGE);
  assert.equal(manifest.version, version);
  assert.equal(manifest.client_release, "2000003000004");
  assert.equal(manifest.packages.length, 7);
  assert.equal(manifest.packages.at(-1).name, MAIN_PACKAGE);

  const hostTarget = `${process.platform}-${process.arch}`;
  const runHostSmoke = process.platform !== "win32" && Object.hasOwn(platforms, hostTarget);
  const verified = verifyPackages({ dir: outDir, requireAll: true, runHostSmoke });
  assert.equal(verified.version, version);
});

test("prerelease SNAPSHOT versions pack and verify with client_release 0", (t) => {
  const platforms = loadPlatforms();
  const version = "0.0.1-SNAPSHOT";
  const parsed = parsePackageVersion(version);
  assert.deepEqual(parsed, {
    version,
    core: "0.0.1",
    prerelease: true,
    prereleaseTag: "SNAPSHOT",
    release: 0n,
  });
  for (const bad of ["0.0.0-SNAPSHOT", "1.0.0-01", "1.0.0-SNAPSHOT+meta", "1.0.0-", "1.0.0-a..b"]) {
    assert.throws(() => parsePackageVersion(bad), `expected reject for ${JSON.stringify(bad)}`);
  }

  const outDir = makeTempDir(t);
  const manifest = packPackages({
    version,
    outDir,
    prebuiltMap: makeStubPrebuiltMap(t, platforms, version),
  });
  assert.equal(manifest.version, version);
  assert.equal(manifest.client_release, "0");

  const hostTarget = `${process.platform}-${process.arch}`;
  const runHostSmoke = process.platform !== "win32" && Object.hasOwn(platforms, hostTarget);
  const verified = verifyPackages({ dir: outDir, requireAll: true, runHostSmoke });
  assert.equal(verified.client_release, "0");

  manifest.client_release = "1";
  fs.writeFileSync(path.join(outDir, "manifest.json"), JSON.stringify(manifest));
  assert.throws(() => verifyPackages({ dir: outDir, requireAll: true }), /client_release must be 0/);
});

test("verify rejects tampered tarballs, lifecycle scripts, and version skew", (t) => {
  const platforms = loadPlatforms();
  const version = "2.3.4";
  const outDir = makeTempDir(t);
  packPackages({ version, outDir, prebuiltMap: makeStubPrebuiltMap(t, platforms, version) });

  // 1. Tampered byte fails SHA-512 integrity check.
  const mainTgz = path.join(outDir, JSON.parse(fs.readFileSync(path.join(outDir, "manifest.json"), "utf8")).packages.at(-1).file);
  const origBytes = fs.readFileSync(mainTgz);
  const corrupted = Buffer.from(origBytes);
  corrupted[corrupted.length - 1] ^= 0xff;
  fs.writeFileSync(mainTgz, corrupted);
  assert.throws(() => verifyPackages({ dir: outDir, requireAll: true }), /Integrity mismatch/);
  fs.writeFileSync(mainTgz, origBytes);

  // 2. Lifecycle script injection fails verification.
  const stage = makeTempDir(t);
  execFileSync("tar", ["-xzf", mainTgz, "-C", stage]);
  const pkgPath = path.join(stage, "package", "package.json");
  const pkg = JSON.parse(fs.readFileSync(pkgPath, "utf8"));
  pkg.scripts = { postinstall: "echo pwned" };
  fs.writeFileSync(pkgPath, JSON.stringify(pkg));
  const mainFiles = ["package/package.json", "package/bin/memoh.cjs", "package/platforms.json"];
  execFileSync("tar", ["-czf", mainTgz, "-C", stage, ...mainFiles]);
  const manifest = JSON.parse(fs.readFileSync(path.join(outDir, "manifest.json"), "utf8"));
  Object.assign(manifest.packages.at(-1), sha512Integrity(mainTgz));
  fs.writeFileSync(path.join(outDir, "manifest.json"), JSON.stringify(manifest));
  assert.throws(() => verifyPackages({ dir: outDir, requireAll: true }), /lifecycle script/);

  // 3. optionalDependencies version skew fails verification.
  delete pkg.scripts;
  pkg.optionalDependencies["@felinics/memoh-linux-x64"] = "2.3.3";
  fs.writeFileSync(pkgPath, JSON.stringify(pkg));
  execFileSync("tar", ["-czf", mainTgz, "-C", stage, ...mainFiles]);
  Object.assign(manifest.packages.at(-1), sha512Integrity(mainTgz));
  fs.writeFileSync(path.join(outDir, "manifest.json"), JSON.stringify(manifest));
  assert.throws(() => verifyPackages({ dir: outDir, requireAll: true }), /optionalDependencies/);
});

test("shim forwards args, exit codes, and cwd while isolating candidate env hints", (t) => {
  if (process.platform === "win32") {
    return;
  }
  const platforms = loadPlatforms();
  const hostTarget = `${process.platform}-${process.arch}`;
  const entry = platforms[hostTarget];
  if (!entry) {
    return;
  }
  const version = "2.3.4";
  const root = makeTempDir(t);
  const workDir = makeTempDir(t);
  const mainDir = path.join(root, "node_modules", "@felinics", "memoh");
  const platDir = path.join(mainDir, "node_modules", "@felinics", path.basename(entry.package));
  fs.mkdirSync(path.join(mainDir, "bin"), { recursive: true });
  fs.mkdirSync(path.join(platDir, "bin"), { recursive: true });

  fs.copyFileSync(path.join(NPM_DIR, "bin", "memoh.cjs"), path.join(mainDir, "bin", "memoh.cjs"));
  fs.copyFileSync(path.join(NPM_DIR, "platforms.json"), path.join(mainDir, "platforms.json"));
  fs.writeFileSync(
    path.join(mainDir, "package.json"),
    JSON.stringify({ name: MAIN_PACKAGE, version, bin: { memoh: "./bin/memoh.cjs" } }),
  );
  const stubMap = makeStubPrebuiltMap(t, platforms, version);
  fs.copyFileSync(stubMap[hostTarget], path.join(platDir, "bin", entry.bin));
  fs.chmodSync(path.join(platDir, "bin", entry.bin), 0o755);
  fs.writeFileSync(
    path.join(platDir, "package.json"),
    JSON.stringify({ name: entry.package, version, os: [entry.os], cpu: [entry.cpu] }),
  );

  const shim = path.join(mainDir, "bin", "memoh.cjs");
  const runShim = (args, extraEnv = {}) =>
    spawnSync(process.execPath, [shim, ...args], {
      cwd: workDir,
      encoding: "utf8",
      env: { ...process.env, ...extraEnv },
    });

  // Exit code propagation.
  const exitRes = runShim(["exit", "42"]);
  assert.equal(exitRes.status, 42);

  // Regular command gets no candidate env hints and keeps cwd.
  const dumpRes = runShim(["dump-env"], {
    MEMOH_NPM_NODE: "/spoof/node",
    MEMOH_NPM_PACKAGE_ROOT: "/spoof/pkg",
    MEMOH_NPM_PLATFORM_ROOT: "/spoof/plat",
  });
  assert.equal(dumpRes.status, 0);
  assert.equal(dumpRes.stdout, `NODE=\nPKG=\nPLAT=\nCWD=${fs.realpathSync(workDir)}\n`);

  // setup receives verified candidate hints from the shim.
  const setupRes = runShim(["setup", "--server", "https://example.com"]);
  assert.equal(setupRes.status, 0);
  assert.match(setupRes.stdout, new RegExp(`NODE=${process.execPath.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}`));
  assert.match(setupRes.stdout, /PKG=.*@felinics\/memoh/);
  assert.match(setupRes.stdout, /PLAT=.*@felinics\/memoh-/);

  // Managed session never receives candidate hints even for setup.
  const managedRes = runShim(["setup"], { MEMOHD_TOOL_SOCKET: "" });
  assert.equal(managedRes.status, 0);
  assert.equal(managedRes.stdout, "NODE=\nPKG=\nPLAT=\n");

  // Version mismatch fails cleanly without executing the native binary.
  fs.writeFileSync(
    path.join(platDir, "package.json"),
    JSON.stringify({ name: entry.package, version: "9.9.9", os: [entry.os], cpu: [entry.cpu] }),
  );
  const mismatchRes = runShim(["--version"]);
  assert.equal(mismatchRes.status, 1);
  assert.match(mismatchRes.stderr, /version mismatch/);
});
