#!/usr/bin/env node
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

export const MAIN_PACKAGE = "@felinics/memoh";
export const RELEASE_BASE = 1_000_000n;
export const MAX_COMPONENT = 999_999n;
export const MAX_RELEASE = 999_999_999_999_999_999n;

const CANONICAL_SEMVER_RE = /^(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})$/;
const CANONICAL_UINT_RE = /^[1-9][0-9]{0,17}$/;
const PRERELEASE_ID_RE = /^[0-9A-Za-z-]+$/;
const DIGITS_ONLY_RE = /^[0-9]+$/;
const VERSION_LDFLAGS_VAR =
  "github.com/felinics/memoh/v2/daemon/internal/clientversion.Build";
const SCRIPT_DIR = path.dirname(fileURLToPath(import.meta.url));
export const NPM_DIR = path.resolve(SCRIPT_DIR, "..");
export const OSS_DIR = path.resolve(NPM_DIR, "../..");

export function encodeClientRelease(version) {
  if (typeof version !== "string") {
    throw new Error("Version must be a canonical MAJOR.MINOR.PATCH string");
  }
  const match = CANONICAL_SEMVER_RE.exec(version);
  if (!match) {
    throw new Error(`Invalid SemVer version: ${version}`);
  }
  const major = BigInt(match[1]);
  const minor = BigInt(match[2]);
  const patch = BigInt(match[3]);
  if (major > MAX_COMPONENT || minor > MAX_COMPONENT || patch > MAX_COMPONENT) {
    throw new Error(`Version component out of range [0, 999999]: ${version}`);
  }
  const release = major * RELEASE_BASE * RELEASE_BASE + minor * RELEASE_BASE + patch;
  if (release === 0n) {
    throw new Error("Version 0.0.0 is reserved and cannot be published");
  }
  return release;
}

export function parsePackageVersion(version) {
  if (typeof version !== "string") {
    throw new Error("Version must be a canonical SemVer string");
  }
  const dashIdx = version.indexOf("-");
  if (dashIdx === -1) {
    return {
      version,
      core: version,
      prerelease: false,
      prereleaseTag: "",
      release: encodeClientRelease(version),
    };
  }
  const core = version.slice(0, dashIdx);
  const prereleaseTag = version.slice(dashIdx + 1);
  encodeClientRelease(core);
  if (!prereleaseTag) {
    throw new Error(`Invalid prerelease version: ${version}`);
  }
  for (const id of prereleaseTag.split(".")) {
    if (!PRERELEASE_ID_RE.test(id)) {
      throw new Error(`Invalid prerelease identifier in version: ${version}`);
    }
    if (DIGITS_ONLY_RE.test(id) && id.length > 1 && id.startsWith("0")) {
      throw new Error(`Numeric prerelease identifier must not have leading zeros: ${version}`);
    }
  }
  return {
    version,
    core,
    prerelease: true,
    prereleaseTag,
    release: 0n,
  };
}

export function decodeClientRelease(raw) {
  let value;
  if (typeof raw === "bigint") {
    value = raw;
  } else if (typeof raw === "string" && CANONICAL_UINT_RE.test(raw)) {
    value = BigInt(raw);
  } else {
    throw new Error("Release must be a canonical positive decimal string or BigInt");
  }
  if (value <= 0n || value > MAX_RELEASE) {
    throw new Error(`Release out of range [1, ${MAX_RELEASE}]: ${value}`);
  }
  const major = value / (RELEASE_BASE * RELEASE_BASE);
  const minor = (value / RELEASE_BASE) % RELEASE_BASE;
  const patch = value % RELEASE_BASE;
  return `${major}.${minor}.${patch}`;
}

export function loadPlatforms(npmDir = NPM_DIR) {
  return JSON.parse(fs.readFileSync(path.join(npmDir, "platforms.json"), "utf8"));
}

export function sha512Integrity(filePath) {
  const hash = createHash("sha512").update(fs.readFileSync(filePath)).digest();
  return {
    sha512: hash.toString("hex"),
    integrity: `sha512-${hash.toString("base64")}`,
    size: fs.statSync(filePath).size,
  };
}

function resolveTargets(platforms, requestedTargets) {
  const allTargets = Object.keys(platforms).sort();
  if (!requestedTargets || requestedTargets.length === 0) {
    return allTargets;
  }
  const seen = new Set();
  const out = [];
  for (const target of requestedTargets) {
    if (!Object.prototype.hasOwnProperty.call(platforms, target)) {
      throw new Error(`Unsupported target platform: ${target}`);
    }
    if (!seen.has(target)) {
      seen.add(target);
      out.push(target);
    }
  }
  return out;
}

function buildGoBinary({ ossDir, entry, version, outPath }) {
  const env = {
    ...process.env,
    GOWORK: "off",
    GOENV: "off",
    GOFLAGS: "",
    GOTOOLCHAIN: "local",
    CGO_ENABLED: "0",
    GOOS: entry.goos,
    GOARCH: entry.goarch,
  };
  for (const key of ["GOAMD64", "GOARM64", "GOEXPERIMENT"]) {
    delete env[key];
  }
  const ldflags = `-s -w -X ${VERSION_LDFLAGS_VAR}=${version}`;
  execFileSync(
    "go",
    ["build", "-mod=readonly", "-trimpath", "-buildvcs=false", "-ldflags", ldflags, "-o", outPath, "./cli/memoh"],
    { cwd: ossDir, env, stdio: "inherit" },
  );
}

function runNpmPack(pkgDir, outDir) {
  const env = {
    ...process.env,
    npm_config_ignore_scripts: "true",
    npm_config_audit: "false",
    npm_config_fund: "false",
    npm_config_update_notifier: "false",
  };
  const stdout = execFileSync(
    process.platform === "win32" ? "npm.cmd" : "npm",
    ["pack", "--ignore-scripts", "--json", "--pack-destination", outDir],
    { cwd: pkgDir, env, encoding: "utf8", stdio: ["ignore", "pipe", "inherit"] },
  );
  const parsed = JSON.parse(stdout);
  if (!Array.isArray(parsed) || parsed.length !== 1 || typeof parsed[0].filename !== "string") {
    throw new Error(`Unexpected npm pack output for ${pkgDir}`);
  }
  return path.join(outDir, parsed[0].filename);
}

function buildPlatformPackageManifest(entry, version) {
  return {
    name: entry.package,
    version,
    description: `Native Memoh CLI binary for ${entry.os}-${entry.cpu}`,
    repository: {
      type: "git",
      url: "https://github.com/felinics/memoh.git",
    },
    os: [entry.os],
    cpu: [entry.cpu],
    files: [`bin/${entry.bin}`],
  };
}

function buildMainPackageManifest(platforms, version, npmDir) {
  const template = JSON.parse(fs.readFileSync(path.join(npmDir, "package.json"), "utf8"));
  const optionalDependencies = {};
  for (const target of Object.keys(platforms).sort()) {
    optionalDependencies[platforms[target].package] = version;
  }
  return {
    name: MAIN_PACKAGE,
    version,
    description: template.description,
    repository: template.repository,
    bin: template.bin,
    files: template.files,
    engines: template.engines,
    optionalDependencies,
  };
}

export function packPackages({
  version,
  outDir,
  targets,
  ossDir = OSS_DIR,
  npmDir = NPM_DIR,
  prebuiltMap = null,
}) {
  const parsed = parsePackageVersion(version);
  const platforms = loadPlatforms(npmDir);
  const selected = resolveTargets(platforms, targets);
  const absOut = path.resolve(outDir);
  fs.mkdirSync(absOut, { recursive: true });

  const stage = fs.mkdtempSync(path.join(os.tmpdir(), "memoh-npm-pack-"));
  try {
    const packages = [];

    for (const target of selected) {
      const entry = platforms[target];
      const pkgDir = path.join(stage, target);
      const binDir = path.join(pkgDir, "bin");
      fs.mkdirSync(binDir, { recursive: true });
      const dstBin = path.join(binDir, entry.bin);

      if (prebuiltMap && Object.prototype.hasOwnProperty.call(prebuiltMap, target)) {
        fs.copyFileSync(prebuiltMap[target], dstBin);
      } else {
        buildGoBinary({ ossDir, entry, version, outPath: dstBin });
      }
      if (entry.os !== "win32") {
        fs.chmodSync(dstBin, 0o755);
      }

      fs.writeFileSync(
        path.join(pkgDir, "package.json"),
        `${JSON.stringify(buildPlatformPackageManifest(entry, version), null, 2)}\n`,
      );
      const tgzPath = runNpmPack(pkgDir, absOut);
      const meta = sha512Integrity(tgzPath);
      packages.push({
        name: entry.package,
        version,
        platform: target,
        file: path.basename(tgzPath),
        ...meta,
      });
    }

    const mainDir = path.join(stage, "main");
    fs.mkdirSync(path.join(mainDir, "bin"), { recursive: true });
    fs.copyFileSync(path.join(npmDir, "bin", "memoh.cjs"), path.join(mainDir, "bin", "memoh.cjs"));
    fs.chmodSync(path.join(mainDir, "bin", "memoh.cjs"), 0o755);
    fs.copyFileSync(path.join(npmDir, "platforms.json"), path.join(mainDir, "platforms.json"));
    fs.writeFileSync(
      path.join(mainDir, "package.json"),
      `${JSON.stringify(buildMainPackageManifest(platforms, version, npmDir), null, 2)}\n`,
    );
    const mainTgz = runNpmPack(mainDir, absOut);
    const mainMeta = sha512Integrity(mainTgz);
    packages.push({
      name: MAIN_PACKAGE,
      version,
      platform: null,
      file: path.basename(mainTgz),
      ...mainMeta,
    });

    const manifest = {
      schema: 1,
      package: MAIN_PACKAGE,
      version,
      client_release: parsed.release.toString(),
      packages,
    };
    const manifestPath = path.join(absOut, "manifest.json");
    fs.writeFileSync(manifestPath, `${JSON.stringify(manifest, null, 2)}\n`);
    return manifest;
  } finally {
    fs.rmSync(stage, { recursive: true, force: true });
  }
}

function parseCLI(argv) {
  let version = "";
  let outDir = "";
  let targets = [];
  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    if (arg === "--version" && i + 1 < argv.length) {
      version = argv[++i];
    } else if (arg === "--out" && i + 1 < argv.length) {
      outDir = argv[++i];
    } else if (arg === "--targets" && i + 1 < argv.length) {
      targets = argv[++i].split(",").map((s) => s.trim()).filter(Boolean);
    } else {
      throw new Error(`Unknown or incomplete argument: ${arg}`);
    }
  }
  if (!version || !outDir) {
    throw new Error("Usage: pack.mjs --version <X.Y.Z> --out <dir> [--targets <t1,t2,...>]");
  }
  return { version, outDir, targets };
}

if (import.meta.url === pathToFileURL(process.argv[1] || "").href) {
  const args = parseCLI(process.argv.slice(2));
  const manifest = packPackages(args);
  process.stdout.write(`${JSON.stringify(manifest, null, 2)}\n`);
}
