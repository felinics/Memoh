#!/usr/bin/env node
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { pathToFileURL } from "node:url";

import {
  PRODUCT_NAME,
  RELEASE_DIR,
  SCHEMA_VERSION,
  decodeClientRelease,
  loadPlatforms,
  parsePackageVersion,
  releaseBinaryFile,
  releaseInstallerFile,
  sha256File,
  validateCommitSha,
  validateSha256Hex,
} from "./pack.mjs";

const MANIFEST_KEYS = [
  "schema",
  "product",
  "channel",
  "version",
  "client_release",
  "commit",
  "artifacts",
  "installers",
];
const ARTIFACT_KEYS = ["file", "size", "sha256"];
const INSTALLER_KEYS = ["posix", "powershell"];
const POSIX_FLAT_DOWNLOAD_LINE = 'DL_URL="${BASE_URL}/memoh-${VERSION}-${PLATFORM}"';
const PS_FLAT_DOWNLOAD_LINE = '$DownloadUrl = "$BaseUrl/memoh-$Version-$Platform.exe"';

function assertExactKeys(obj, expectedKeys, label) {
  if (!obj || typeof obj !== "object" || Array.isArray(obj)) {
    throw new Error(`${label} must be a JSON object`);
  }
  const actual = Object.keys(obj).sort();
  const expected = [...expectedKeys].sort();
  if (actual.length !== expected.length || actual.some((k, idx) => k !== expected[idx])) {
    throw new Error(`${label} has unexpected keys: got [${actual.join(", ")}], expected [${expected.join(", ")}]`);
  }
}

function assertRegularFile(filePath, label) {
  const info = fs.lstatSync(filePath);
  if (!info.isFile()) {
    throw new Error(`${label} must be a regular file (symlinks and directories are forbidden)`);
  }
  return info;
}

function assertDirectoryNoSymlink(dirPath, label) {
  const info = fs.lstatSync(dirPath);
  if (!info.isDirectory()) {
    throw new Error(`${label} must be a regular directory (symlinks are forbidden)`);
  }
  return info;
}

function assertFlatFilename(fileName, expected, label) {
  if (
    typeof fileName !== "string" ||
    fileName !== expected ||
    fileName.includes("/") ||
    fileName.includes("\\") ||
    path.basename(fileName) !== fileName
  ) {
    throw new Error(`Unexpected ${label} filename: ${String(fileName)} (expected ${expected})`);
  }
}

export function verifyManifestSchema({ rawManifest, expectedVersion, platforms, requireAll }) {
  let manifest;
  try {
    manifest = JSON.parse(rawManifest.toString("utf8"));
  } catch (err) {
    throw new Error(`Invalid manifest JSON: ${err.message}`);
  }
  assertExactKeys(manifest, MANIFEST_KEYS, "manifest");
  if (manifest.schema !== SCHEMA_VERSION) {
    throw new Error(`Unsupported manifest schema: ${String(manifest.schema)}`);
  }
  if (manifest.product !== PRODUCT_NAME) {
    throw new Error(`Unexpected manifest product: ${String(manifest.product)}`);
  }
  const parsed = parsePackageVersion(manifest.version);
  if (expectedVersion && manifest.version !== expectedVersion) {
    throw new Error(`Manifest version ${manifest.version} does not match expected ${expectedVersion}`);
  }
  if (manifest.channel !== parsed.channel) {
    throw new Error(`Manifest channel ${manifest.channel} does not match version ${manifest.version} (expected ${parsed.channel})`);
  }
  if (parsed.prerelease) {
    if (manifest.client_release !== "0") {
      throw new Error("Manifest client_release must be 0 for prerelease versions");
    }
  } else if (
    manifest.client_release !== parsed.release.toString() ||
    decodeClientRelease(manifest.client_release) !== manifest.version
  ) {
    throw new Error("Manifest version and client_release do not round-trip");
  }
  validateCommitSha(manifest.commit);

  if (!manifest.artifacts || typeof manifest.artifacts !== "object" || Array.isArray(manifest.artifacts)) {
    throw new Error("manifest.artifacts must be an object");
  }
  const artifactTargets = Object.keys(manifest.artifacts).sort();
  if (artifactTargets.length === 0) {
    throw new Error("manifest.artifacts must not be empty");
  }
  const knownTargets = Object.keys(platforms).sort();
  for (const target of artifactTargets) {
    if (!Object.prototype.hasOwnProperty.call(platforms, target)) {
      throw new Error(`Unknown platform in manifest.artifacts: ${target}`);
    }
    const art = manifest.artifacts[target];
    assertExactKeys(art, ARTIFACT_KEYS, `manifest.artifacts.${target}`);
    assertFlatFilename(
      art.file,
      releaseBinaryFile(manifest.version, target, platforms[target]),
      `binary for ${target}`,
    );
    if (!Number.isSafeInteger(art.size) || art.size <= 0) {
      throw new Error(`Invalid binary size for ${target}: ${String(art.size)}`);
    }
    if (!validateSha256Hex(art.sha256)) {
      throw new Error(`Invalid SHA-256 hex for ${target}: ${String(art.sha256)}`);
    }
  }
  if (requireAll) {
    if (
      artifactTargets.length !== knownTargets.length ||
      artifactTargets.some((t, idx) => t !== knownTargets[idx])
    ) {
      throw new Error(`Manifest must contain all ${knownTargets.length} canonical platforms`);
    }
  }

  assertExactKeys(manifest.installers, INSTALLER_KEYS, "manifest.installers");
  for (const kind of INSTALLER_KEYS) {
    const inst = manifest.installers[kind];
    assertExactKeys(inst, ARTIFACT_KEYS, `manifest.installers.${kind}`);
    assertFlatFilename(inst.file, releaseInstallerFile(kind, manifest.version), `installer for ${kind}`);
    if (!Number.isSafeInteger(inst.size) || inst.size <= 0) {
      throw new Error(`Invalid installer size for ${kind}: ${String(inst.size)}`);
    }
    if (!validateSha256Hex(inst.sha256)) {
      throw new Error(`Invalid installer SHA-256 hex for ${kind}: ${String(inst.sha256)}`);
    }
  }
  return manifest;
}

function hostPlatformId() {
  const goos = process.platform === "win32" ? "windows" : process.platform;
  const goarch = process.arch === "x64" ? "amd64" : process.arch;
  return `${goos}-${goarch}`;
}

function verifyHostBinarySmoke(binPath, manifest) {
  const tempHome = fs.mkdtempSync(path.join(os.tmpdir(), "memoh-rel-smoke-"));
  try {
    const env = {
      ...process.env,
      HOME: tempHome,
      XDG_CONFIG_HOME: tempHome,
      XDG_STATE_HOME: tempHome,
      USERPROFILE: tempHome,
      APPDATA: tempHome,
      LOCALAPPDATA: tempHome,
      MEMOH_NO_PROFILE: "1",
    };
    const versionOut = execFileSync(binPath, ["--version"], {
      encoding: "utf8",
      env,
    }).trim();
    if (versionOut !== `memoh ${manifest.version}`) {
      throw new Error(`Unexpected binary --version output: ${versionOut}`);
    }
    const jsonOut = execFileSync(binPath, ["version", "--json"], {
      encoding: "utf8",
      env,
    });
    const parsed = JSON.parse(jsonOut);
    if (
      parsed.name !== PRODUCT_NAME ||
      parsed.version !== manifest.version ||
      parsed.client_release !== manifest.client_release
    ) {
      throw new Error(`Unexpected binary version --json output: ${jsonOut}`);
    }
  } finally {
    fs.rmSync(tempHome, { recursive: true, force: true });
  }
}

export function verifyRelease({
  dir,
  version = "",
  requireAll = false,
  expectedChannel = "",
  runHostSmoke = false,
  releaseDir = RELEASE_DIR,
}) {
  const absDir = path.resolve(dir);
  const platforms = loadPlatforms(releaseDir);
  assertDirectoryNoSymlink(absDir, "release dir");

  const manifestPath = path.join(absDir, "latest.json");
  assertRegularFile(manifestPath, "latest.json");
  const rawManifest = fs.readFileSync(manifestPath);
  const manifest = verifyManifestSchema({
    rawManifest,
    expectedVersion: version,
    platforms,
    requireAll,
  });
  if (expectedChannel && manifest.channel !== expectedChannel) {
    throw new Error(`Manifest channel ${manifest.channel} does not match expected ${expectedChannel}`);
  }

  const allowedFiles = new Set(["latest.json"]);
  for (const kind of INSTALLER_KEYS) {
    allowedFiles.add(manifest.installers[kind].file);
  }
  for (const art of Object.values(manifest.artifacts)) {
    allowedFiles.add(art.file);
  }
  const entries = fs.readdirSync(absDir, { withFileTypes: true });
  for (const entry of entries) {
    if (!entry.isFile()) {
      throw new Error(`Unexpected non-file entry in release directory: ${entry.name}`);
    }
    if (!allowedFiles.has(entry.name)) {
      throw new Error(`Unexpected file in release directory: ${entry.name}`);
    }
  }

  const installerContents = {};
  for (const kind of INSTALLER_KEYS) {
    const inst = manifest.installers[kind];
    const instPath = path.join(absDir, inst.file);
    assertRegularFile(instPath, inst.file);
    const actual = sha256File(instPath);
    if (actual.size !== inst.size || actual.sha256 !== inst.sha256) {
      throw new Error(`SHA-256 mismatch for ${inst.file}`);
    }
    installerContents[kind] = fs.readFileSync(instPath, "utf8");
    if (!installerContents[kind].includes(manifest.version)) {
      throw new Error(`${inst.file} does not pin version ${manifest.version}`);
    }
    const expectedDownloadLine = kind === "posix" ? POSIX_FLAT_DOWNLOAD_LINE : PS_FLAT_DOWNLOAD_LINE;
    if (!installerContents[kind].includes(expectedDownloadLine) || installerContents[kind].includes("/v1/releases/")) {
      throw new Error(`${inst.file} does not use flat release download URL`);
    }
  }

  const hostTarget = hostPlatformId();
  let hostBinPath = "";
  for (const [target, art] of Object.entries(manifest.artifacts)) {
    const binPath = path.join(absDir, art.file);
    const info = assertRegularFile(binPath, art.file);
    const actual = sha256File(binPath);
    if (actual.size !== art.size || actual.sha256 !== art.sha256) {
      throw new Error(`SHA-256 mismatch for ${art.file}`);
    }
    if (platforms[target].os !== "windows" && (info.mode & 0o111) === 0) {
      throw new Error(`Binary ${art.file} must be executable`);
    }
    for (const kind of INSTALLER_KEYS) {
      if (!installerContents[kind].includes(art.sha256)) {
        throw new Error(`${manifest.installers[kind].file} does not pin SHA-256 for ${target}`);
      }
    }
    if (target === hostTarget) {
      hostBinPath = binPath;
    }
  }

  if (runHostSmoke && hostBinPath) {
    verifyHostBinarySmoke(hostBinPath, manifest);
  }

  return manifest;
}

function parseCLI(argv) {
  const opts = {
    dir: "",
    version: "",
    requireAll: false,
    expectedChannel: "",
    runHostSmoke: false,
  };
  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    if (arg === "--dir" && i + 1 < argv.length) {
      opts.dir = argv[++i];
    } else if (arg === "--version" && i + 1 < argv.length) {
      opts.version = argv[++i];
    } else if (arg === "--all") {
      opts.requireAll = true;
    } else if (arg === "--smoke") {
      opts.runHostSmoke = true;
    } else if (arg === "--channel" && i + 1 < argv.length) {
      opts.expectedChannel = argv[++i];
    } else {
      throw new Error(`Unknown or incomplete argument: ${arg}`);
    }
  }
  if (!opts.dir) {
    throw new Error(
      "Usage: verify.mjs --dir <release-dir> [--version <semver>] [--all] [--smoke] [--channel <stable|snapshot>]",
    );
  }
  return opts;
}

if (import.meta.url === pathToFileURL(process.argv[1] || "").href) {
  const args = parseCLI(process.argv.slice(2));
  verifyRelease(args);
}
