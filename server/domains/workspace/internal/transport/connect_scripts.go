package transport

import "fmt"

const unixConnectScriptTemplate = `#!/bin/sh
set -eu

DEFAULT_SERVER=%s
SERVER="$DEFAULT_SERVER"
TOKEN=""
NAME=""
WORKDIR=""
SCOPE=user
NO_FILES=0

while [ "$#" -gt 0 ]; do
  case "$1" in
    --server)
      [ "$#" -ge 2 ] || { echo "Missing value for --server" >&2; exit 2; }
      SERVER="$2"
      shift 2
      ;;
    --server=*)
      SERVER="${1#--server=}"
      shift
      ;;
    --token)
      [ "$#" -ge 2 ] || { echo "Missing value for --token" >&2; exit 2; }
      TOKEN="$2"
      shift 2
      ;;
    --token=*)
      TOKEN="${1#--token=}"
      shift
      ;;
    --name)
      [ "$#" -ge 2 ] || { echo "Missing value for --name" >&2; exit 2; }
      NAME="$2"
      shift 2
      ;;
    --name=*)
      NAME="${1#--name=}"
      shift
      ;;
    --workdir)
      [ "$#" -ge 2 ] || { echo "Missing value for --workdir" >&2; exit 2; }
      WORKDIR="$2"
      shift 2
      ;;
    --workdir=*)
      WORKDIR="${1#--workdir=}"
      shift
      ;;
    --scope) SCOPE="${2:?Missing scope}"; shift 2 ;;
    --scope=*) SCOPE="${1#--scope=}"; shift ;;
    --no-files)
      NO_FILES=1
      shift
      ;;
    -h|--help)
      echo "Usage: curl -fsSL ${SERVER}/connect.sh | sh -s -- --token <TOKEN> [--server <URL>] [--name <NAME>] [--workdir <DIR>] [--scope user|tenant] [--no-files]"
      exit 0
      ;;
    *)
      echo "Unknown option: $1" >&2
      exit 2
      ;;
  esac
done

case "$SCOPE" in user|tenant) ;; *) echo "Invalid scope" >&2; exit 2 ;; esac
if [ -z "$TOKEN" ]; then
  echo "Missing required --token <enrollment-token>." >&2
  exit 2
fi

SERVER="${SERVER%%/}"
case "$SERVER" in
  http://*|https://*) ;;
  *)
    echo "Invalid --server origin: expected http:// or https://" >&2
    exit 2
    ;;
esac

OS=$(uname -s)
ARCH=$(uname -m)
case "${OS}/${ARCH}" in
  Darwin/arm64|Darwin/aarch64) TARGET="darwin-arm64" ;;
  Darwin/x86_64|Darwin/amd64) TARGET="darwin-amd64" ;;
  Linux/x86_64|Linux/amd64) TARGET="linux-amd64" ;;
  Linux/aarch64|Linux/arm64) TARGET="linux-arm64" ;;
  *)
    echo "Unsupported platform: ${OS}/${ARCH}" >&2
    exit 1
    ;;
esac

TMP_DIR=$(mktemp -d)
BIN_TMP=""
cleanup() {
  rm -rf "$TMP_DIR"
  if [ -n "$BIN_TMP" ]; then rm -f "$BIN_TMP"; fi
}
trap cleanup EXIT INT TERM

download() {
  status=$(curl -fsSL --globoff --max-time "$3" -w '%%{http_code}' -o "$2" -- "$1") || return 1
  [ "$status" = "200" ]
}

verify_sha256() {
  file="$1"
  expected="$2"
  if command -v sha256sum >/dev/null 2>&1; then
    actual=$(sha256sum < "$file") || return 1
  elif command -v shasum >/dev/null 2>&1; then
    actual=$(shasum -a 256 < "$file") || return 1
  elif command -v openssl >/dev/null 2>&1; then
    actual=$(openssl dgst -sha256 < "$file") || return 1
    actual="${actual##* }"
  else
    echo "Cannot verify SHA-256 checksum: missing sha256sum/shasum/openssl." >&2
    exit 1
  fi
  actual_norm=$(printf '%%s' "${actual%%%% *}" | tr 'A-F' 'a-f')
  [ "$expected" = "$actual_norm" ]
}

echo "Downloading Memoh CLI (${TARGET}) from ${SERVER}..."
download "${SERVER}/downloads/SHA256SUMS.txt" "${TMP_DIR}/SHA256SUMS.txt" 60 || {
  echo "Failed to download ${SERVER}/downloads/SHA256SUMS.txt" >&2
  exit 1
}

MATCH=$(awk -v target="$TARGET" '
  { sub(/\r$/, ""); sub(/^\*/, "", $2) }
  NF == 2 && length($1) == 64 && $1 ~ /^[0-9a-fA-F]+$/ {
    if ($2 == "memoh-" target ".tar.gz") { p1 = tolower($1) " " $2 }
    else if ($2 ~ "^memoh-[0-9]+-" target "\\.tar\\.gz$") { p2 = tolower($1) " " $2 }
    else if ($2 == "memoh-" target) { p3 = tolower($1) " " $2 }
  }
  END {
    if (p1 != "") print p1;
    else if (p2 != "") print p2;
    else if (p3 != "") print p3;
  }
' "${TMP_DIR}/SHA256SUMS.txt")

if [ -z "$MATCH" ]; then
  echo "No release asset for ${TARGET} found in SHA256SUMS.txt" >&2
  exit 1
fi

EXPECTED_HASH="${MATCH%%%% *}"
ASSET="${MATCH#* }"
ASSET_PATH="${TMP_DIR}/${ASSET}"

download "${SERVER}/downloads/${ASSET}" "$ASSET_PATH" 180 || {
  echo "Failed to download ${SERVER}/downloads/${ASSET}" >&2
  exit 1
}
verify_sha256 "$ASSET_PATH" "$EXPECTED_HASH" || {
  echo "SHA-256 verification failed for ${ASSET}" >&2
  exit 1
}

mkdir -p "${HOME}/.local/bin"
MEMOH_BIN="${HOME}/.local/bin/memoh"

case "$ASSET" in
  *.tar.gz)
    mkdir -p "${TMP_DIR}/extract"
    tar -xzf "$ASSET_PATH" -C "${TMP_DIR}/extract"
    if [ -d "${TMP_DIR}/extract/versions" ] && [ -f "${TMP_DIR}/extract/bin/memoh" ]; then
      INSTALL_ROOT="${HOME}/.local/share/memoh"
      mkdir -p "$INSTALL_ROOT"
      chmod 0700 "$INSTALL_ROOT"
      cp -R "${TMP_DIR}/extract/bin" "${TMP_DIR}/extract/versions" "$INSTALL_ROOT/"
      chmod 0700 "${INSTALL_ROOT}/bin" "${INSTALL_ROOT}/bin/memoh"
      ln -sf "${INSTALL_ROOT}/bin/memoh" "$MEMOH_BIN"
      MEMOH_BIN="${INSTALL_ROOT}/bin/memoh"
    else
      BIN_SRC=""
      if [ -f "${TMP_DIR}/extract/memoh" ]; then
        BIN_SRC="${TMP_DIR}/extract/memoh"
      else
        BIN_SRC=$(find "${TMP_DIR}/extract" -type f -name memoh | head -n 1 || true)
      fi
      if [ -z "$BIN_SRC" ] || [ ! -f "$BIN_SRC" ]; then
        echo "Archive ${ASSET} did not contain memoh executable." >&2
        exit 1
      fi
      BIN_TMP=$(mktemp "${HOME}/.local/bin/.memoh.XXXXXXXX")
      cp "$BIN_SRC" "$BIN_TMP"
      chmod 0755 "$BIN_TMP"
      mv "$BIN_TMP" "$MEMOH_BIN"
      BIN_TMP=""
    fi
    ;;
  *)
    BIN_TMP=$(mktemp "${HOME}/.local/bin/.memoh.XXXXXXXX")
    cp "$ASSET_PATH" "$BIN_TMP"
    chmod 0755 "$BIN_TMP"
    mv "$BIN_TMP" "$MEMOH_BIN"
    BIN_TMP=""
    ;;
esac

set -- "$MEMOH_BIN" daemon connect --server "$SERVER" --token "$TOKEN"
if [ "$SCOPE" = tenant ]; then set -- "$@" --scope tenant; fi
if [ -n "$NAME" ]; then
  set -- "$@" --name "$NAME"
fi
if [ -n "$WORKDIR" ]; then
  set -- "$@" --workdir "$WORKDIR"
fi
if [ "$NO_FILES" -eq 1 ]; then
  set -- "$@" --no-files
fi

exec "$@" </dev/null
`

const windowsConnectScriptTemplate = `param(
    [Parameter(Mandatory = $true)]
    [string]$Token,
    [string]$Server = %s,
    [string]$Name = '',
    [string]$Workdir = '',
    [ValidateSet('user','tenant')][string]$Scope = 'user',
    [switch]$NoFiles
)

$ErrorActionPreference = 'Stop'
$Server = $Server.TrimEnd('/')
if ($Server -notmatch '^https?://') {
    throw "Invalid -Server origin: expected http:// or https://"
}

$arch = if ($env:PROCESSOR_ARCHITECTURE -match 'ARM64') { 'arm64' } else { 'amd64' }
$target = "windows-$arch"

$tmpDir = Join-Path ([System.IO.Path]::GetTempPath()) ("memoh-connect-" + [System.Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $tmpDir -Force | Out-Null
try {
    Write-Host "Downloading Memoh CLI ($target) from $Server..."
    $sumsPath = Join-Path $tmpDir 'SHA256SUMS.txt'
    Invoke-WebRequest -UseBasicParsing -Uri "$Server/downloads/SHA256SUMS.txt" -OutFile $sumsPath

    $p1 = $null; $p2 = $null; $p3 = $null
    foreach ($line in Get-Content -Path $sumsPath) {
        if ($line -match '^\s*([0-9a-fA-F]{64})\s+\*?(\S+)\s*$') {
            $hash = $Matches[1].ToLowerInvariant()
            $file = $Matches[2]
            if ($file -eq "memoh-$target.tar.gz") { $p1 = @{ Hash = $hash; File = $file } }
            elseif ($file -match "^memoh-[0-9]+-$target\.tar\.gz$") { $p2 = @{ Hash = $hash; File = $file } }
            elseif ($file -eq "memoh-$target.exe") { $p3 = @{ Hash = $hash; File = $file } }
        }
    }
    $chosen = if ($p1) { $p1 } elseif ($p2) { $p2 } else { $p3 }
    if (-not $chosen) {
        throw "No release asset for $target found in SHA256SUMS.txt"
    }

    $assetPath = Join-Path $tmpDir $chosen.File
    Invoke-WebRequest -UseBasicParsing -Uri "$Server/downloads/$($chosen.File)" -OutFile $assetPath
    $actual = (Get-FileHash -Path $assetPath -Algorithm SHA256).Hash.ToLowerInvariant()
    if ($actual -ne $chosen.Hash) {
        throw "SHA-256 verification failed for $($chosen.File)"
    }

    $installRoot = Join-Path $env:LOCALAPPDATA 'memoh'
    $binDir = Join-Path $installRoot 'bin'
    New-Item -ItemType Directory -Path $binDir -Force | Out-Null
    $memohBin = Join-Path $binDir 'memoh.exe'

    if ($chosen.File.EndsWith('.tar.gz')) {
        $extractDir = Join-Path $tmpDir 'extract'
        New-Item -ItemType Directory -Path $extractDir -Force | Out-Null
        & tar -xzf $assetPath -C $extractDir
        if ($LASTEXITCODE -ne 0) { throw "Failed to extract $($chosen.File)" }
        if ((Test-Path (Join-Path $extractDir 'versions')) -and (Test-Path (Join-Path $extractDir 'bin\memoh.exe'))) {
            Copy-Item -Path (Join-Path $extractDir 'bin\*') -Destination $binDir -Recurse -Force
            Copy-Item -Path (Join-Path $extractDir 'versions') -Destination $installRoot -Recurse -Force
        } else {
            $exe = Get-ChildItem -Path $extractDir -Filter 'memoh.exe' -Recurse | Select-Object -First 1
            if (-not $exe) { throw "Archive $($chosen.File) did not contain memoh.exe" }
            Copy-Item -Path $exe.FullName -Destination $memohBin -Force
        }
    } else {
        Copy-Item -Path $assetPath -Destination $memohBin -Force
    }

    $argsList = @('daemon', 'connect', '--server', $Server, '--token', $Token)
    if ($Scope -eq 'tenant') { $argsList += @('--scope', 'tenant') }
    if ($Name) { $argsList += @('--name', $Name) }
    if ($Workdir) { $argsList += @('--workdir', $Workdir) }
    if ($NoFiles) { $argsList += '--no-files' }
    & $memohBin @argsList
    exit $LASTEXITCODE
} finally {
    Remove-Item -Path $tmpDir -Recurse -Force -ErrorAction SilentlyContinue
}
`

func renderUnixConnectScript(defaultServer string) string {
	return fmt.Sprintf(unixConnectScriptTemplate, shellSingleQuote(defaultServer))
}

func renderWindowsConnectScript(defaultServer string) string {
	return fmt.Sprintf(windowsConnectScriptTemplate, psSingleQuote(defaultServer))
}
