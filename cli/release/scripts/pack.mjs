#!/usr/bin/env node
import { execFileSync } from "node:child_process";
import { createHash } from "node:crypto";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";

export const PRODUCT_NAME = "memoh";
export const SCHEMA_VERSION = 1;
export const CHANNEL_STABLE = "stable";
export const CHANNEL_SNAPSHOT = "snapshot";
export const RELEASE_BASE = 1_000_000n;
export const MAX_COMPONENT = 999_999n;
export const MAX_RELEASE = 999_999_999_999_999_999n;
export const ZERO_COMMIT_SHA = "0".repeat(40);

const CANONICAL_SEMVER_RE = /^(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})$/;
const CANONICAL_UINT_RE = /^[1-9][0-9]{0,17}$/;
const PRERELEASE_ID_RE = /^[0-9A-Za-z-]+$/;
const DIGITS_ONLY_RE = /^[0-9]+$/;
const HEX_COMMIT_RE = /^[0-9a-f]{40}$/;
const HEX_SHA256_RE = /^[0-9a-f]{64}$/;

const VERSION_LDFLAGS_VAR =
  "github.com/felinics/memoh/v2/daemon/internal/clientversion.Build";
const BASE_URL_LDFLAGS_VAR =
  "github.com/felinics/memoh/v2/cli/clientdist.DefaultPublicBaseURL";

const SCRIPT_DIR = path.dirname(fileURLToPath(import.meta.url));
export const RELEASE_DIR = path.resolve(SCRIPT_DIR, "..");
export const OSS_DIR = path.resolve(RELEASE_DIR, "../..");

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
      channel: CHANNEL_STABLE,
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
    channel: CHANNEL_SNAPSHOT,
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

export function isLoopbackHostname(hostname) {
  const lower = hostname.toLowerCase();
  return lower === "localhost" || lower === "127.0.0.1" || lower === "::1" || lower === "[::1]";
}

export function normalizeBaseURL(raw) {
  if (typeof raw !== "string" || raw.length === 0 || raw !== raw.trim()) {
    throw new Error("Base URL must be a non-empty trimmed URL");
  }
  if (/[\x00-\x1f\x7f\s]/.test(raw)) {
    throw new Error("Base URL must not contain whitespace or control characters");
  }
  let parsed;
  try {
    parsed = new URL(raw);
  } catch {
    throw new Error(`Invalid base URL: ${raw}`);
  }
  if (parsed.username || parsed.password) {
    throw new Error("Base URL must not contain credentials");
  }
  if (parsed.search || parsed.hash) {
    throw new Error("Base URL must not contain query parameters or fragments");
  }
  if (!parsed.hostname) {
    throw new Error(`Base URL is missing a hostname: ${raw}`);
  }
  if (parsed.protocol === "http:") {
    if (!isLoopbackHostname(parsed.hostname)) {
      throw new Error(`Non-HTTPS base URL is allowed only for loopback development: ${raw}`);
    }
  } else if (parsed.protocol !== "https:") {
    throw new Error(`Unsupported base URL protocol: ${parsed.protocol}`);
  }
  const pathname = parsed.pathname.replace(/\/+$/, "");
  return `${parsed.origin}${pathname}`;
}

export function validateCommitSha(commit) {
  if (typeof commit !== "string" || !HEX_COMMIT_RE.test(commit)) {
    throw new Error(`Commit must be a 40-character lowercase hex SHA, got: ${String(commit)}`);
  }
  return commit;
}

export function validateSha256Hex(raw) {
  return typeof raw === "string" && HEX_SHA256_RE.test(raw);
}

export function loadPlatforms(releaseDir = RELEASE_DIR) {
  return JSON.parse(fs.readFileSync(path.join(releaseDir, "platforms.json"), "utf8"));
}

export function releaseBinaryFile(version, target, entry) {
  parsePackageVersion(version);
  const ext = entry.os === "windows" ? ".exe" : "";
  return `${PRODUCT_NAME}-${version}-${target}${ext}`;
}

export function releaseInstallerFile(kind, version) {
  parsePackageVersion(version);
  if (kind === "posix") {
    return `install-${version}.sh`;
  }
  if (kind === "powershell") {
    return `install-${version}.ps1`;
  }
  throw new Error(`Unsupported installer kind: ${String(kind)}`);
}

export function sha256Bytes(data) {
  return createHash("sha256").update(data).digest("hex");
}

export function sha256File(filePath) {
  const buf = fs.readFileSync(filePath);
  return {
    sha256: sha256Bytes(buf),
    size: buf.length,
  };
}

export function buildDeterministicManifestJSON(manifest) {
  const sortedArtifacts = {};
  for (const platform of Object.keys(manifest.artifacts).sort()) {
    const art = manifest.artifacts[platform];
    sortedArtifacts[platform] = {
      file: art.file,
      size: art.size,
      sha256: art.sha256,
    };
  }
  const ordered = {
    schema: SCHEMA_VERSION,
    product: PRODUCT_NAME,
    channel: manifest.channel,
    version: manifest.version,
    client_release: manifest.client_release,
    commit: manifest.commit,
    artifacts: sortedArtifacts,
    installers: {
      posix: {
        file: manifest.installers.posix.file,
        size: manifest.installers.posix.size,
        sha256: manifest.installers.posix.sha256,
      },
      powershell: {
        file: manifest.installers.powershell.file,
        size: manifest.installers.powershell.size,
        sha256: manifest.installers.powershell.sha256,
      },
    },
  };
  return `${JSON.stringify(ordered, null, 2)}\n`;
}

function shellSingleQuote(value) {
  return `'${String(value).replace(/'/g, "'\\''")}'`;
}

function psSingleQuote(value) {
  return `'${String(value).replace(/'/g, "''")}'`;
}

export function renderPosixInstaller({ version, baseURL, artifacts, allPlatforms }) {
  parsePackageVersion(version);
  const normalizedBase = baseURL ? normalizeBaseURL(baseURL) : "";
  const platforms = Object.keys(allPlatforms).sort();
  const pinnedLines = [];
  for (const platform of platforms) {
    const entry = artifacts[platform];
    const hashValue = entry ? entry.sha256 : "unavailable";
    pinnedLines.push(`  ${platform}) EXPECTED_SHA256=${shellSingleQuote(hashValue)} ;;`);
  }

  return `#!/bin/sh
set -eu
umask 077

VERSION=${shellSingleQuote(version)}
DEFAULT_BASE_URL=${shellSingleQuote(normalizedBase)}
BASE_URL="\${DEFAULT_BASE_URL}"
SERVER=""
WORKDIR=""
SCOPE=""
INSTALL_DIR="\${HOME}/.local/bin"

usage() {
  printf '%s\\n' "Usage: install.sh --server <origin> [--workdir <dir>] [--scope <personal|tenant>] [--base-url <url>] [--install-dir <dir>]" >&2
  exit 64
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --server)
      [ "$#" -ge 2 ] || usage
      SERVER="$2"
      shift 2
      ;;
    --workdir)
      [ "$#" -ge 2 ] || usage
      WORKDIR="$2"
      shift 2
      ;;
    --scope)
      [ "$#" -ge 2 ] || usage
      SCOPE="$2"
      shift 2
      ;;
    --base-url)
      [ "$#" -ge 2 ] || usage
      BASE_URL="$2"
      shift 2
      ;;
    --install-dir)
      [ "$#" -ge 2 ] || usage
      INSTALL_DIR="$2"
      shift 2
      ;;
    -h|--help)
      usage
      ;;
    *)
      printf '%s\\n' "memoh install: unknown argument" >&2
      exit 64
      ;;
  esac
done

[ -n "\${SERVER}" ] || usage
[ -n "\${BASE_URL}" ] || {
  printf '%s\\n' "memoh install: download base URL is not configured" >&2
  exit 1
}
BASE_URL="\${BASE_URL%/}"

case "\${BASE_URL}" in
  https://*)
    CURL_PROTO="=https"
    ;;
  http://127.0.0.1:*|http://127.0.0.1/*|http://127.0.0.1|http://localhost:*|http://localhost/*|http://localhost|http://\\[::1\\]:*|http://\\[::1\\]/*|http://\\[::1\\])
    CURL_PROTO="=http"
    ;;
  *)
    printf '%s\\n' "memoh install: base URL must use HTTPS (or loopback HTTP for local development)" >&2
    exit 1
    ;;
esac

OS_RAW="$(uname -s)"
case "\${OS_RAW}" in
  Darwin) GOOS="darwin" ;;
  Linux) GOOS="linux" ;;
  *)
    printf '%s\\n' "memoh install: unsupported operating system: \${OS_RAW}" >&2
    exit 1
    ;;
esac

ARCH_RAW="$(uname -m)"
case "\${ARCH_RAW}" in
  x86_64|amd64) GOARCH="amd64" ;;
  arm64|aarch64) GOARCH="arm64" ;;
  *)
    printf '%s\\n' "memoh install: unsupported CPU architecture: \${ARCH_RAW}" >&2
    exit 1
    ;;
esac

PLATFORM="\${GOOS}-\${GOARCH}"
case "\${PLATFORM}" in
${pinnedLines.join("\n")}
  *) EXPECTED_SHA256="unavailable" ;;
esac

if [ "\${EXPECTED_SHA256}" = "unavailable" ]; then
  printf '%s\\n' "memoh install: platform \${PLATFORM} is not included in this installer" >&2
  exit 1
fi

TMP_DIR="$(mktemp -d)"
STAGED_BIN=""
cleanup() {
  if [ -n "\${STAGED_BIN}" ] && [ -f "\${STAGED_BIN}" ]; then
    rm -f "\${STAGED_BIN}"
  fi
  rm -rf "\${TMP_DIR}"
}
trap cleanup EXIT HUP INT TERM

DL_URL="\${BASE_URL}/memoh-\${VERSION}-\${PLATFORM}"
DL_PATH="\${TMP_DIR}/memoh"
curl -q -fsS --proto "\${CURL_PROTO}" --max-redirs 0 "\${DL_URL}" -o "\${DL_PATH}"

if command -v sha256sum >/dev/null 2>&1; then
  ACTUAL_SHA256="$(sha256sum "\${DL_PATH}" | awk '{print $1}')"
elif command -v shasum >/dev/null 2>&1; then
  ACTUAL_SHA256="$(shasum -a 256 "\${DL_PATH}" | awk '{print $1}')"
else
  printf '%s\\n' "memoh install: sha256sum or shasum is required" >&2
  exit 1
fi

if [ "\${ACTUAL_SHA256}" != "\${EXPECTED_SHA256}" ]; then
  printf '%s\\n' "memoh install: downloaded binary SHA-256 verification failed" >&2
  exit 1
fi

mkdir -p "\${INSTALL_DIR}"
TARGET_BIN="\${INSTALL_DIR}/memoh"
STAGED_BIN="$(mktemp "\${INSTALL_DIR}/.memoh.XXXXXX")"
cp "\${DL_PATH}" "\${STAGED_BIN}"
chmod 0755 "\${STAGED_BIN}"
mv -f "\${STAGED_BIN}" "\${TARGET_BIN}"
STAGED_BIN=""

if EXISTING_BIN="$(command -v memoh 2>/dev/null || true)"; then
  if [ -n "\${EXISTING_BIN}" ] && [ "\${EXISTING_BIN}" != "\${TARGET_BIN}" ]; then
    printf '%s\\n' "memoh install: notice: another memoh executable appears earlier on PATH (\${EXISTING_BIN}); verify it is removed or superseded after setup" >&2
  fi
fi

case ":\${PATH:-}:" in
  *":\${INSTALL_DIR}:"*) ;;
  *)
    printf '%s\\n' "memoh install: notice: add \${INSTALL_DIR} to your PATH to run memoh by name" >&2
    ;;
esac

set -- setup --server "\${SERVER}"
if [ -n "\${WORKDIR}" ]; then
  set -- "$@" --workdir "\${WORKDIR}"
fi
if [ -n "\${SCOPE}" ]; then
  set -- "$@" --scope "\${SCOPE}"
fi

cleanup
trap - EXIT HUP INT TERM
exec "\${TARGET_BIN}" "$@"
`;
}

export function renderPowerShellInstaller({ version, baseURL, artifacts, allPlatforms }) {
  parsePackageVersion(version);
  const normalizedBase = baseURL ? normalizeBaseURL(baseURL) : "";
  const platforms = Object.keys(allPlatforms).sort();
  const hashLines = [];
  for (const platform of platforms) {
    const entry = artifacts[platform];
    const hashValue = entry ? entry.sha256 : "unavailable";
    hashLines.push(`  ${psSingleQuote(platform)} = ${psSingleQuote(hashValue)}`);
  }

  return `param(
  [Parameter(Mandatory = $true)][string]$Server,
  [string]$Workdir = '',
  [string]$Scope = '',
  [string]$BaseUrl = ${psSingleQuote(normalizedBase)},
  [string]$InstallDir = (Join-Path $env:LOCALAPPDATA 'Memoh\\bin')
)

Set-StrictMode -Version Latest
$ErrorActionPreference = 'Stop'

$Version = ${psSingleQuote(version)}
if ([string]::IsNullOrWhiteSpace($BaseUrl)) {
  throw 'Download base URL is not configured.'
}
$BaseUrl = $BaseUrl.TrimEnd('/')
$ParsedBase = [Uri]$BaseUrl
$IsLoopbackHttp = $ParsedBase.Scheme -eq 'http' -and ($ParsedBase.Host -eq '127.0.0.1' -or $ParsedBase.Host -eq 'localhost' -or $ParsedBase.Host -eq '::1')
if ($ParsedBase.Scheme -ne 'https' -and -not $IsLoopbackHttp) {
  throw 'Base URL must use HTTPS (or loopback HTTP for local development).'
}

$ArchRaw = ''
try {
  $ArchRaw = [System.Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString().ToLowerInvariant()
} catch {
  $ArchRaw = ''
}
if ([string]::IsNullOrWhiteSpace($ArchRaw)) {
  if ($env:PROCESSOR_ARCHITEW6432) {
    $ArchRaw = $env:PROCESSOR_ARCHITEW6432.ToLowerInvariant()
  } elseif ($env:PROCESSOR_ARCHITECTURE) {
    $ArchRaw = $env:PROCESSOR_ARCHITECTURE.ToLowerInvariant()
  }
}

switch ($ArchRaw) {
  'x64' { $GoArch = 'amd64' }
  'amd64' { $GoArch = 'amd64' }
  'arm64' { $GoArch = 'arm64' }
  default { throw "Unsupported Windows CPU architecture: $ArchRaw" }
}

$Platform = "windows-$GoArch"
$ExpectedHashes = @{
${hashLines.join("\n")}
}
$ExpectedSha256 = $ExpectedHashes[$Platform]
if ([string]::IsNullOrWhiteSpace($ExpectedSha256) -or $ExpectedSha256 -eq 'unavailable') {
  throw "Platform $Platform is not included in this installer."
}

$TempDir = Join-Path ([IO.Path]::GetTempPath()) ('memoh-' + [Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $TempDir -Force | Out-Null
$StagedBin = $null
try {
  $DownloadUrl = "$BaseUrl/memoh-$Version-$Platform.exe"
  $TempBin = Join-Path $TempDir 'memoh.exe'
  Invoke-WebRequest -UseBasicParsing -MaximumRedirection 0 -Uri $DownloadUrl -OutFile $TempBin

  $ActualSha256 = (Get-FileHash -LiteralPath $TempBin -Algorithm SHA256).Hash.ToLowerInvariant()
  if ($ActualSha256 -ne $ExpectedSha256) {
    throw 'Downloaded binary SHA-256 verification failed.'
  }

  New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
  $TargetBin = Join-Path $InstallDir 'memoh.exe'
  $ReuseExisting = $false
  if (Test-Path -LiteralPath $TargetBin -PathType Leaf) {
    try {
      $TargetSha256 = (Get-FileHash -LiteralPath $TargetBin -Algorithm SHA256).Hash.ToLowerInvariant()
      if ($TargetSha256 -eq $ExpectedSha256) {
        $ReuseExisting = $true
      }
    } catch {
      $ReuseExisting = $false
    }
  }
  if (-not $ReuseExisting) {
    $StagedBin = Join-Path $InstallDir ('.memoh.' + [Guid]::NewGuid().ToString('N') + '.new')
    Copy-Item -LiteralPath $TempBin -Destination $StagedBin -Force
    try {
      Move-Item -LiteralPath $StagedBin -Destination $TargetBin -Force
      $StagedBin = $null
    } catch {
      $MoveError = $_.Exception.Message
      if (Test-Path -LiteralPath $TargetBin -PathType Leaf -ErrorAction SilentlyContinue) {
        throw (@(
          "Failed to replace $TargetBin because the file could not be overwritten (it may be in use by a running Memoh background service): $MoveError",
          'The existing installation and configuration were left untouched.',
          "Wait for the running service to update automatically, or run \`"$TargetBin\`" daemon stop (or \`"$TargetBin\`" daemon unregister if you need to re-register), then re-run this install command."
        ) -join [Environment]::NewLine)
      }
      throw
    }
  }

  $Existing = Get-Command memoh -ErrorAction SilentlyContinue | Select-Object -First 1
  if ($null -ne $Existing -and $Existing.Source -and ($Existing.Source -ne $TargetBin)) {
    Write-Warning "Another memoh executable appears earlier on PATH ($($Existing.Source)); verify it is removed or superseded after setup."
  }

  $PathEntries = ($env:PATH -split ';') | ForEach-Object { $_.TrimEnd('\\') }
  if ($PathEntries -notcontains $InstallDir.TrimEnd('\\')) {
    Write-Warning "Add $InstallDir to your PATH to run memoh by name."
  }

  $SetupArgs = @('setup', '--server', $Server)
  if (-not [string]::IsNullOrEmpty($Workdir)) {
    $SetupArgs += @('--workdir', $Workdir)
  }
  if (-not [string]::IsNullOrEmpty($Scope)) {
    $SetupArgs += @('--scope', $Scope)
  }
  & $TargetBin @SetupArgs
  if ($LASTEXITCODE -ne 0) {
    exit $LASTEXITCODE
  }
} finally {
  if ($null -ne $StagedBin -and (Test-Path -LiteralPath $StagedBin)) {
    Remove-Item -LiteralPath $StagedBin -Force -ErrorAction SilentlyContinue
  }
  Remove-Item -LiteralPath $TempDir -Recurse -Force -ErrorAction SilentlyContinue
}
`;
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
  return out.sort();
}

function detectGitCommit(ossDir) {
  try {
    const out = execFileSync("git", ["rev-parse", "HEAD"], {
      cwd: ossDir,
      encoding: "utf8",
      stdio: ["ignore", "pipe", "ignore"],
    }).trim();
    if (HEX_COMMIT_RE.test(out)) {
      return out;
    }
  } catch {
    return ZERO_COMMIT_SHA;
  }
  return ZERO_COMMIT_SHA;
}

function buildGoBinary({ ossDir, entry, version, baseURL, outPath }) {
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
  const ldflags = ["-s", "-w", `-X ${VERSION_LDFLAGS_VAR}=${version}`];
  if (baseURL) {
    ldflags.push(`-X ${BASE_URL_LDFLAGS_VAR}=${baseURL}`);
  }
  execFileSync(
    "go",
    ["build", "-mod=readonly", "-trimpath", "-buildvcs=false", "-ldflags", ldflags.join(" "), "-o", outPath, "./cli/memoh"],
    { cwd: ossDir, env, stdio: "inherit" },
  );
}

export function packRelease({
  version,
  outDir,
  targets,
  commit = "",
  baseURL = "",
  ossDir = OSS_DIR,
  releaseDir = RELEASE_DIR,
  prebuiltMap = null,
}) {
  const parsed = parsePackageVersion(version);
  const resolvedCommit = commit ? validateCommitSha(commit) : detectGitCommit(ossDir);
  const normalizedBase = baseURL ? normalizeBaseURL(baseURL) : "";

  const platforms = loadPlatforms(releaseDir);
  const selected = resolveTargets(platforms, targets);
  const absOut = path.resolve(outDir);
  fs.mkdirSync(absOut, { recursive: true });

  const artifacts = {};
  for (const target of selected) {
    const entry = platforms[target];
    const fileName = releaseBinaryFile(version, target, entry);
    const dstBin = path.join(absOut, fileName);

    if (prebuiltMap && Object.prototype.hasOwnProperty.call(prebuiltMap, target)) {
      fs.copyFileSync(prebuiltMap[target], dstBin);
    } else {
      buildGoBinary({
        ossDir,
        entry,
        version,
        baseURL: normalizedBase,
        outPath: dstBin,
      });
    }
    if (entry.os !== "windows") {
      fs.chmodSync(dstBin, 0o755);
    } else {
      fs.chmodSync(dstBin, 0o644);
    }
    const meta = sha256File(dstBin);
    artifacts[target] = {
      file: fileName,
      size: meta.size,
      sha256: meta.sha256,
    };
  }

  const posixScript = renderPosixInstaller({
    version,
    baseURL: normalizedBase,
    artifacts,
    allPlatforms: platforms,
  });
  const posixFile = releaseInstallerFile("posix", version);
  const posixPath = path.join(absOut, posixFile);
  fs.writeFileSync(posixPath, posixScript, { mode: 0o755 });
  const posixMeta = sha256File(posixPath);

  const psScript = renderPowerShellInstaller({
    version,
    baseURL: normalizedBase,
    artifacts,
    allPlatforms: platforms,
  });
  const psFile = releaseInstallerFile("powershell", version);
  const psPath = path.join(absOut, psFile);
  fs.writeFileSync(psPath, psScript, { mode: 0o644 });
  const psMeta = sha256File(psPath);

  const manifest = {
    schema: SCHEMA_VERSION,
    product: PRODUCT_NAME,
    channel: parsed.channel,
    version,
    client_release: parsed.release.toString(),
    commit: resolvedCommit,
    artifacts,
    installers: {
      posix: {
        file: posixFile,
        size: posixMeta.size,
        sha256: posixMeta.sha256,
      },
      powershell: {
        file: psFile,
        size: psMeta.size,
        sha256: psMeta.sha256,
      },
    },
  };

  const manifestText = buildDeterministicManifestJSON(manifest);
  const manifestPath = path.join(absOut, "latest.json");
  fs.writeFileSync(manifestPath, manifestText, { mode: 0o644 });

  return JSON.parse(manifestText);
}

function parseCLI(argv) {
  const opts = {
    version: "",
    outDir: "",
    targets: [],
    commit: "",
    baseURL: "",
  };
  for (let i = 0; i < argv.length; i += 1) {
    const arg = argv[i];
    if (arg === "--version" && i + 1 < argv.length) {
      opts.version = argv[++i];
    } else if (arg === "--out" && i + 1 < argv.length) {
      opts.outDir = argv[++i];
    } else if (arg === "--targets" && i + 1 < argv.length) {
      opts.targets = argv[++i].split(",").map((s) => s.trim()).filter(Boolean);
    } else if (arg === "--commit" && i + 1 < argv.length) {
      opts.commit = argv[++i];
    } else if (arg === "--base-url" && i + 1 < argv.length) {
      opts.baseURL = argv[++i];
    } else {
      throw new Error(`Unknown or incomplete argument: ${arg}`);
    }
  }
  if (!opts.version || !opts.outDir) {
    throw new Error(
      "Usage: pack.mjs --version <semver> --out <dir> [--targets <t1,t2,...>] [--commit <40-hex>] [--base-url <url>]",
    );
  }
  return opts;
}

if (import.meta.url === pathToFileURL(process.argv[1] || "").href) {
  const args = parseCLI(process.argv.slice(2));
  const manifest = packRelease({
    version: args.version,
    outDir: args.outDir,
    targets: args.targets,
    commit: args.commit,
    baseURL: args.baseURL,
  });
  process.stdout.write(`${JSON.stringify(manifest, null, 2)}\n`);
}
