import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";

import {
  CHANNEL_SNAPSHOT,
  CHANNEL_STABLE,
  PRODUCT_NAME,
  decodeClientRelease,
  encodeClientRelease,
  loadPlatforms,
  normalizeBaseURL,
  packRelease,
  parsePackageVersion,
  releaseBinaryFile,
  releaseInstallerFile,
  sha256File,
} from "../../cli/release/scripts/pack.mjs";
import { verifyManifestSchema, verifyRelease } from "../../cli/release/scripts/verify.mjs";

const TEST_COMMIT = "1".repeat(40);
const TEST_BASE_URL = "https://downloads.example.invalid/cli";

function makeTempDir(t) {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), "memoh-release-test-"));
  t.after(() => fs.rmSync(dir, { recursive: true, force: true }));
  return dir;
}

function hostPlatformId() {
  const goos = process.platform === "win32" ? "windows" : process.platform;
  const goarch = process.arch === "x64" ? "amd64" : process.arch;
  return `${goos}-${goarch}`;
}

function makeStubPrebuiltMap(t, platforms, version) {
  const dir = makeTempDir(t);
  const clientRelease = parsePackageVersion(version).release.toString();
  const map = {};
  for (const [target, entry] of Object.entries(platforms)) {
    const file = path.join(dir, `${target}-${entry.bin}`);
    if (entry.os === "windows") {
      fs.writeFileSync(file, `MZ-stub-${target}-${version}\n`);
    } else {
      const script = `#!/bin/sh
# stub platform: ${target}
set -eu
if [ "\${1:-}" = "--version" ]; then
  printf 'memoh %s\\n' '${version}'
  exit 0
fi
if [ "\${1:-}" = "version" ] && [ "\${2:-}" = "--json" ]; then
  printf '{"name":"memoh","version":"%s","client_release":"%s"}\\n' '${version}' '${clientRelease}'
  exit 0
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

test("normalizeBaseURL allows HTTPS and loopback HTTP only", () => {
  assert.equal(normalizeBaseURL("https://downloads.example.invalid/cli/"), TEST_BASE_URL);
  assert.equal(normalizeBaseURL("http://127.0.0.1:18080/cli/"), "http://127.0.0.1:18080/cli");
  assert.equal(normalizeBaseURL("http://localhost:8080"), "http://localhost:8080");
  for (const bad of [
    "",
    "http://downloads.example.invalid/cli",
    "ftp://downloads.example.invalid/cli",
    "https://user:pass@downloads.example.invalid/cli",
    "https://downloads.example.invalid/cli?x=1",
    "https://downloads.example.invalid/cli#frag",
  ]) {
    assert.throws(() => normalizeBaseURL(bad), `expected reject for ${JSON.stringify(bad)}`);
  }
});

test("pack and verify produce deterministic flat 6-platform artifacts, installers, and latest.json", (t) => {
  const platforms = loadPlatforms();
  assert.deepEqual(Object.keys(platforms).sort(), [
    "darwin-amd64",
    "darwin-arm64",
    "linux-amd64",
    "linux-arm64",
    "windows-amd64",
    "windows-arm64",
  ]);

  const version = "2.3.4";
  const prebuiltMap = makeStubPrebuiltMap(t, platforms, version);
  const outA = makeTempDir(t);
  const outB = makeTempDir(t);

  const manifestA = packRelease({
    version,
    outDir: outA,
    commit: TEST_COMMIT,
    baseURL: TEST_BASE_URL,
    prebuiltMap,
  });
  packRelease({
    version,
    outDir: outB,
    commit: TEST_COMMIT,
    baseURL: TEST_BASE_URL,
    prebuiltMap,
  });

  assert.equal(manifestA.product, PRODUCT_NAME);
  assert.equal(manifestA.channel, CHANNEL_STABLE);
  assert.equal(manifestA.client_release, "2000003000004");
  assert.equal(Object.hasOwn(manifestA, "key_id"), false);
  assert.deepEqual(Object.keys(manifestA.artifacts), Object.keys(platforms).sort());

  const posixFile = releaseInstallerFile("posix", version);
  const psFile = releaseInstallerFile("powershell", version);
  const expectedFiles = [
    "latest.json",
    posixFile,
    psFile,
    ...Object.entries(platforms).map(([target, entry]) => releaseBinaryFile(version, target, entry)),
  ].sort();
  assert.deepEqual(fs.readdirSync(outA).sort(), expectedFiles);
  assert.deepEqual(fs.readdirSync(outB).sort(), expectedFiles);

  for (const rel of ["latest.json", posixFile, psFile]) {
    assert.deepEqual(
      fs.readFileSync(path.join(outA, rel)),
      fs.readFileSync(path.join(outB, rel)),
      `expected deterministic output for ${rel}`,
    );
  }
  assert.equal(fs.existsSync(path.join(outA, "v1")), false);
  assert.equal(fs.existsSync(path.join(outA, "manifest.json")), false);
  assert.equal(fs.existsSync(path.join(outA, "manifest.sig")), false);

  assert.equal(manifestA.installers.posix.file, posixFile);
  assert.equal(manifestA.installers.powershell.file, psFile);
  for (const [target, entry] of Object.entries(platforms)) {
    assert.equal(manifestA.artifacts[target].file, releaseBinaryFile(version, target, entry));
  }

  const installSh = fs.readFileSync(path.join(outA, posixFile), "utf8");
  const installPs1 = fs.readFileSync(path.join(outA, psFile), "utf8");
  for (const [target, art] of Object.entries(manifestA.artifacts)) {
    assert.ok(installSh.includes(art.sha256), `install.sh missing SHA-256 for ${target}`);
    assert.ok(installPs1.includes(art.sha256), `install.ps1 missing SHA-256 for ${target}`);
  }
  assert.ok(installSh.includes('DL_URL="${BASE_URL}/memoh-${VERSION}-${PLATFORM}"'));
  assert.ok(!installSh.includes("/v1/releases/"));
  assert.ok(installPs1.includes('$DownloadUrl = "$BaseUrl/memoh-$Version-$Platform.exe"'));
  assert.ok(!installPs1.includes("/v1/releases/"));
  assert.match(installSh, /\.local\/bin/);
  assert.match(installSh, /exec "\$\{TARGET_BIN\}" "\$@"/);
  assert.doesNotMatch(installSh, /bashrc|zshrc|profile/i);
  assert.match(installPs1, /Memoh\\bin/);
  assert.match(installPs1, /Get-FileHash/);
  assert.doesNotMatch(installPs1, /ExecutionPolicy\s+Bypass/i);

  const runHostSmoke = process.platform !== "win32" && Object.hasOwn(platforms, hostPlatformId());
  const verified = verifyRelease({
    dir: outA,
    requireAll: true,
    expectedChannel: CHANNEL_STABLE,
    runHostSmoke,
  });
  assert.equal(verified.version, version);
});

test("prerelease versions use snapshot channel with client_release 0 and flat filenames", (t) => {
  const platforms = loadPlatforms();
  const version = "0.0.1-SNAPSHOT.1";
  const parsed = parsePackageVersion(version);
  assert.deepEqual(parsed, {
    version,
    core: "0.0.1",
    prerelease: true,
    prereleaseTag: "SNAPSHOT.1",
    channel: CHANNEL_SNAPSHOT,
    release: 0n,
  });

  const outDir = makeTempDir(t);
  const manifest = packRelease({
    version,
    outDir,
    commit: TEST_COMMIT,
    baseURL: TEST_BASE_URL,
    prebuiltMap: makeStubPrebuiltMap(t, platforms, version),
  });
  assert.equal(manifest.channel, CHANNEL_SNAPSHOT);
  assert.equal(manifest.client_release, "0");
  assert.equal(fs.existsSync(path.join(outDir, "latest.json")), true);
  assert.equal(fs.existsSync(path.join(outDir, `install-${version}.sh`)), true);
  assert.equal(fs.existsSync(path.join(outDir, `install-${version}.ps1`)), true);
  assert.equal(fs.existsSync(path.join(outDir, `memoh-${version}-windows-amd64.exe`)), true);
  assert.equal(fs.existsSync(path.join(outDir, `memoh-${version}-linux-amd64`)), true);
  assert.equal(fs.existsSync(path.join(outDir, "v1")), false);

  const verified = verifyRelease({
    dir: outDir,
    requireAll: true,
    expectedChannel: CHANNEL_SNAPSHOT,
  });
  assert.equal(verified.client_release, "0");
  assert.throws(
    () => verifyRelease({ dir: outDir, requireAll: true, expectedChannel: CHANNEL_STABLE }),
    /does not match expected stable/,
  );
});

test("verify rejects tampered binaries, installers, manifests, nested paths, and stray entries", (t) => {
  const platforms = loadPlatforms();
  const version = "2.3.4";
  const outDir = makeTempDir(t);
  const prebuiltMap = makeStubPrebuiltMap(t, platforms, version);

  packRelease({
    version,
    outDir,
    commit: TEST_COMMIT,
    baseURL: TEST_BASE_URL,
    prebuiltMap,
  });

  const verifyStrict = (overrides = {}) =>
    verifyRelease({
      dir: outDir,
      requireAll: true,
      ...overrides,
    });

  // 1. Tampered binary fails SHA-256 verification.
  const binPath = path.join(outDir, releaseBinaryFile(version, "linux-amd64", platforms["linux-amd64"]));
  const origBin = fs.readFileSync(binPath);
  const badBin = Buffer.from(origBin);
  badBin[badBin.length - 1] ^= 0xff;
  fs.writeFileSync(binPath, badBin);
  assert.throws(() => verifyStrict(), /SHA-256 mismatch/);
  fs.writeFileSync(binPath, origBin);

  // 2. Tampered installer script fails SHA-256 verification.
  const shFile = releaseInstallerFile("posix", version);
  const shPath = path.join(outDir, shFile);
  const origSh = fs.readFileSync(shPath);
  fs.writeFileSync(shPath, `${origSh.toString("utf8")}# tampered\n`);
  assert.throws(() => verifyStrict(), /SHA-256 mismatch/);
  fs.writeFileSync(shPath, origSh);

  // 3. Installer rewritten to legacy nested URL fails even if latest.json hash matches.
  const manifestPath = path.join(outDir, "latest.json");
  const origManifest = fs.readFileSync(manifestPath);
  const legacySh = origSh
    .toString("utf8")
    .replace('DL_URL="${BASE_URL}/memoh-${VERSION}-${PLATFORM}"', 'DL_URL="${BASE_URL}/v1/releases/${VERSION}/${PLATFORM}/memoh"');
  fs.writeFileSync(shPath, legacySh);
  const legacyShMeta = sha256File(shPath);
  const legacyManifest = JSON.parse(origManifest.toString("utf8"));
  legacyManifest.installers.posix.size = legacyShMeta.size;
  legacyManifest.installers.posix.sha256 = legacyShMeta.sha256;
  fs.writeFileSync(manifestPath, JSON.stringify(legacyManifest, null, 2));
  assert.throws(() => verifyStrict(), /flat release download URL/);
  fs.writeFileSync(shPath, origSh);
  fs.writeFileSync(manifestPath, origManifest);

  // 4. Unexpected extra field in manifest fails strict schema validation.
  const extraField = JSON.parse(origManifest.toString("utf8"));
  extraField.key_id = "unexpected";
  fs.writeFileSync(manifestPath, JSON.stringify(extraField, null, 2));
  assert.throws(() => verifyStrict(), /unexpected keys/);
  fs.writeFileSync(manifestPath, origManifest);

  // 5. Channel mismatch in latest.json fails validation.
  const wrongChannel = JSON.parse(origManifest.toString("utf8"));
  wrongChannel.channel = CHANNEL_SNAPSHOT;
  fs.writeFileSync(manifestPath, JSON.stringify(wrongChannel, null, 2));
  assert.throws(() => verifyStrict(), /does not match version/);
  fs.writeFileSync(manifestPath, origManifest);

  // 6. Nested path or arbitrary URL in artifact/installer file fails flat filename validation.
  for (const badFile of ["linux-amd64/memoh", "https://downloads.example.invalid/cli/memoh", "memoh-2.3.4-darwin-arm64"]) {
    const badManifest = JSON.parse(origManifest.toString("utf8"));
    badManifest.artifacts["linux-amd64"].file = badFile;
    assert.throws(
      () =>
        verifyManifestSchema({
          rawManifest: Buffer.from(JSON.stringify(badManifest), "utf8"),
          expectedVersion: version,
          platforms,
          requireAll: true,
        }),
      /Unexpected binary for linux-amd64 filename/,
    );
  }
  const badInstaller = JSON.parse(origManifest.toString("utf8"));
  badInstaller.installers.posix.file = "install.sh";
  assert.throws(
    () =>
      verifyManifestSchema({
        rawManifest: Buffer.from(JSON.stringify(badInstaller), "utf8"),
        expectedVersion: version,
        platforms,
        requireAll: true,
      }),
    /Unexpected installer for posix filename/,
  );

  // 7. Legacy signature envelope fails strict manifest schema validation.
  assert.throws(
    () =>
      verifyManifestSchema({
        rawManifest: Buffer.from(JSON.stringify({ schema: 1, key_id: "k", payload: "e30=", signature: "AAAA" }), "utf8"),
        expectedVersion: version,
        platforms,
        requireAll: true,
      }),
    /unexpected keys/,
  );

  // 8. Unexpected subdirectory or stray file in flat release directory fails.
  const legacyDir = path.join(outDir, "v1");
  fs.mkdirSync(legacyDir);
  assert.throws(() => verifyStrict(), /Unexpected non-file entry/);
  fs.rmSync(legacyDir, { recursive: true, force: true });

  const strayFile = path.join(outDir, "stable.json");
  fs.writeFileSync(strayFile, "{}");
  assert.throws(() => verifyStrict(), /Unexpected file in release directory/);
  fs.rmSync(strayFile);

  // 9. Missing binary SHA-256 pin in installer fails.
  const strippedSh = origSh
    .toString("utf8")
    .replaceAll(JSON.parse(origManifest.toString("utf8")).artifacts["linux-amd64"].sha256, "0".repeat(64));
  fs.writeFileSync(shPath, strippedSh);
  const strippedShMeta = sha256File(shPath);
  const strippedManifest = JSON.parse(origManifest.toString("utf8"));
  strippedManifest.installers.posix.size = strippedShMeta.size;
  strippedManifest.installers.posix.sha256 = strippedShMeta.sha256;
  fs.writeFileSync(manifestPath, JSON.stringify(strippedManifest, null, 2));
  assert.throws(() => verifyStrict(), /does not pin SHA-256 for linux-amd64/);
  fs.writeFileSync(shPath, origSh);
  fs.writeFileSync(manifestPath, origManifest);
});
