package transport

import "fmt"

const unixConnectScriptTemplate = `#!/bin/sh
set -eu

umask 077
SERVER=%s
CONNECTOR=""
NAME=""
WORKDIR=$(pwd -P)
SCOPE=user
NO_FILES=0
while [ "$#" -gt 0 ]; do
  case "$1" in
    --server) SERVER="$2"; shift 2 ;;
    --connector) CONNECTOR="$2"; shift 2 ;;
    --name) NAME="$2"; shift 2 ;;
    --workdir) WORKDIR="$2"; shift 2 ;;
    --scope) SCOPE="$2"; shift 2 ;;
    --no-files) NO_FILES=1; shift ;;
    *) echo 'Invalid setup option.' >&2; exit 2 ;;
  esac
done
if [ "$(id -u)" = 0 ] || [ "${MEMOHD_EXECUTION_ID+x}${MEMOHD_TOOL_SOCKET+x}${MEMOHD_TOKEN+x}${MEMOH_SETUP_TOKEN+x}${MEMOHD_SETUP_TOKEN+x}" ] || [ "${MEMOH_NO_PROFILE:-}" = 1 ]; then
  echo 'Run setup outside managed sessions as an ordinary user.' >&2; exit 1
fi
case "$SCOPE" in user|tenant) ;; *) echo "Invalid scope" >&2; exit 2 ;; esac
unset MEMOH_INSTALL_CODE
IFS= read -r MEMOH_INSTALL_CODE || { echo 'Expected an enrollment token on stdin.' >&2; exit 2; }
case "$MEMOH_INSTALL_CODE" in mc_enr_*) ;; *) echo 'Invalid enrollment token.' >&2; exit 2 ;; esac
case "$SERVER" in https://*|http://localhost|http://localhost:*|http://127.0.0.1|http://127.0.0.1:*|http://\[::1\]|http://\[::1\]:*) ;; *) echo 'Use HTTPS outside local development.' >&2; exit 2 ;; esac
case "$(uname -s)/$(uname -m)" in
  Darwin/arm64|Darwin/aarch64) TARGET=darwin-arm64 ;;
  Darwin/x86_64|Darwin/amd64) TARGET=darwin-amd64 ;;
  Linux/x86_64|Linux/amd64) TARGET=linux-amd64 ;;
  Linux/aarch64|Linux/arm64) TARGET=linux-arm64 ;;
  *) echo 'Unsupported operating system or architecture.' >&2; exit 1 ;;
esac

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

download() {
  curl -q -fsSL --max-redirs 0 --globoff --max-time 180 -o "$2" -- "$1" </dev/null
}

PARENT="${HOME:?}/.local/share"
ROOT="$PARENT/memoh"
BIN="$ROOT/bin/memoh"
mkdir -p "$PARENT"
if [ ! -e "$ROOT" ] && [ ! -L "$ROOT" ]; then
  echo 'Installing Memoh...'
  tmp=$(mktemp -d "$PARENT/.memoh-install.XXXXXXXX")
  trap 'rm -rf "$tmp"' EXIT
  download "$SERVER/downloads/SHA256SUMS.txt" "$tmp/sums"
  match=$(awk -v target="$TARGET" '
    { sub(/\r$/, ""); sub(/^\*/, "", $2) }
    NF == 2 && length($1) == 64 && $1 ~ /^[0-9a-fA-F]+$/ {
      if ($2 == "memoh-" target ".tar.gz") { direct = tolower($1) " " $2 }
      else if ($2 ~ "^memoh-[0-9]+-" target "\\.tar\\.gz$") {
        split($2, fields, "-"); if (fields[2]+0 > latest+0) { latest=fields[2]; versioned=tolower($1) " " $2 }
      }
    }
    END { if (direct != "") print direct; else print versioned }
  ' "$tmp/sums")
  [ -n "$match" ] || { echo 'No client bundle for this platform.' >&2; exit 1; }
  download "$SERVER/downloads/${match#* }" "$tmp/bundle"
  verify_sha256 "$tmp/bundle" "${match%%%% *}" || { echo 'Bundle verification failed.' >&2; exit 1; }
  mkdir "$tmp/client"
  tar -xzf "$tmp/bundle" -C "$tmp/client"
  [ -f "$tmp/client/bin/memoh" ] && [ -d "$tmp/client/versions" ] && [ -z "$(find "$tmp/client" -type l -print)" ] || { echo 'Invalid signed client layout.' >&2; exit 1; }
  chmod 700 "$tmp/client/bin/memoh"
  mkdir "$ROOT" || exit 1
  mv "$tmp/client/versions" "$ROOT/versions"
  mv "$tmp/client/bin" "$ROOT/bin"
fi
for item in "$ROOT" "$ROOT/bin" "$BIN"; do
  [ ! -L "$item" ] && [ -n "$(find "$item" -prune -user "$(id -u)" ! -perm -002 ! -perm -020 -print)" ] || { echo 'Untrusted or incomplete Memoh installation.' >&2; exit 1; }
done
[ -f "$BIN" ] && [ -x "$BIN" ] || { echo 'Missing Memoh launcher.' >&2; exit 1; }
set -- "$BIN" setup --server "$SERVER" --workdir "$WORKDIR"
if [ "$SCOPE" = tenant ]; then set -- "$@" --scope tenant; fi
if [ -n "$NAME" ]; then set -- "$@" --name "$NAME"; fi
if [ -n "$CONNECTOR" ]; then set -- "$@" --connector "$CONNECTOR"; fi
if [ "$NO_FILES" -eq 1 ]; then set -- "$@" --no-files; fi
printf '%%s\n' "$MEMOH_INSTALL_CODE" | "$@"
echo "Memoh launcher: $BIN"
`

const windowsConnectScriptTemplate = `param(
    [string]$Server = %s,
    [string]$Connector = '',
    [string]$Name = '',
    [string]$Workdir = (Get-Location).ProviderPath,
    [ValidateSet('user','tenant')][string]$Scope = 'user',
    [switch]$NoFiles
)
$ErrorActionPreference = 'Stop'
$principal = [Security.Principal.WindowsPrincipal]::new([Security.Principal.WindowsIdentity]::GetCurrent())
if ($principal.IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator) -or (Test-Path Env:MEMOHD_EXECUTION_ID) -or (Test-Path Env:MEMOHD_TOOL_SOCKET) -or $env:MEMOH_NO_PROFILE -eq '1') { throw 'Use an ordinary user account outside managed sessions.' }
$codes = @($input)
if ($codes.Count -ne 1 -or $codes[0] -notmatch '^mc_enr_[A-Za-z0-9_-]+$') { throw 'Expected one enrollment token on stdin.' }
$uri = [uri]$Server
if ($uri.Scheme -ne 'https' -and !($uri.Scheme -eq 'http' -and $uri.IsLoopback)) { throw 'Use HTTPS outside local development.' }
$arch = switch ([Runtime.InteropServices.RuntimeInformation]::OSArchitecture.ToString()) {
    'Arm64' { 'arm64' }
    'X64' { 'amd64' }
    default { throw 'Unsupported Windows architecture.' }
}
$target = "windows-$arch"
$installRoot = Join-Path $env:LOCALAPPDATA 'memoh'
$memohBin = Join-Path $installRoot 'bin\memoh.exe'
if (!(Test-Path -LiteralPath $installRoot)) {
    $tmpDir = Join-Path $env:LOCALAPPDATA ('.memoh-install-' + [guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Path $tmpDir | Out-Null
    try {
        $sumsPath = Join-Path $tmpDir 'sums.txt'
        Invoke-WebRequest -UseBasicParsing -MaximumRedirection 0 -Uri "$Server/downloads/SHA256SUMS.txt" -OutFile $sumsPath
        $chosen = $null
        foreach ($line in Get-Content -LiteralPath $sumsPath) {
            if ($line -match "^([0-9a-fA-F]{64})\s+\*?(memoh-(?:(\d+)-)?$target\.tar\.gz)$") {
                if (!$Matches[3] -or !$chosen -or [uint64]$Matches[3] -gt $chosen.Version) {
                    $chosen = @{ Hash = $Matches[1]; File = $Matches[2]; Version = [uint64]$Matches[3] }
                }
                if (!$Matches[3]) { break }
            }
        }
        if (!$chosen) { throw 'No signed client bundle for this platform.' }
        $asset = Join-Path $tmpDir 'bundle.tar.gz'
        Invoke-WebRequest -UseBasicParsing -MaximumRedirection 0 -Uri "$Server/downloads/$($chosen.File)" -OutFile $asset
        if ((Get-FileHash -LiteralPath $asset -Algorithm SHA256).Hash -ne $chosen.Hash) { throw 'Bundle verification failed.' }
        $stage = Join-Path $tmpDir 'client'
        New-Item -ItemType Directory -Path $stage | Out-Null
        & "$env:SystemRoot\System32\tar.exe" -xzf $asset -C $stage
        if ($LASTEXITCODE -ne 0 -or !(Test-Path -LiteralPath "$stage\bin\memoh.exe" -PathType Leaf) -or !(Test-Path -LiteralPath "$stage\versions" -PathType Container)) { throw 'Invalid signed client layout.' }
        [IO.Directory]::Move($stage, $installRoot)
    } finally {
        Remove-Item -LiteralPath $tmpDir -Recurse -Force -ErrorAction SilentlyContinue
    }
}
foreach ($path in @($installRoot, "$installRoot\bin", $memohBin)) {
    if ((Get-Item -LiteralPath $path).Attributes -band [IO.FileAttributes]::ReparsePoint) { throw 'Untrusted installation path.' }
}
$argsList = @('setup','--server',$Server,'--workdir',$Workdir)
if ($Scope -eq 'tenant') { $argsList += @('--scope','tenant') }
if ($Name) { $argsList += @('--name',$Name) }
if ($Connector) { $argsList += @('--connector',$Connector) }
if ($NoFiles) { $argsList += '--no-files' }
$codes[0] | & $memohBin @argsList
if ($LASTEXITCODE -ne 0) { throw 'Memoh setup failed. Check the diagnostic above before retrying.' }
Write-Host "Memoh launcher: $memohBin"
`

func renderUnixConnectScript(defaultServer string) string {
	return fmt.Sprintf(unixConnectScriptTemplate, shellSingleQuote(defaultServer))
}

func renderWindowsConnectScript(defaultServer string) string {
	return fmt.Sprintf(windowsConnectScriptTemplate, psSingleQuote(defaultServer))
}
