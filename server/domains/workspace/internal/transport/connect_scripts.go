package transport

import "fmt"

const unixConnectPrelude = `#!/bin/sh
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
`

const unixConnectInstallClient = `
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

select_bundle() {
  LC_ALL=C awk -v target="$1" '
    BEGIN {
      max_u64 = "18446744073709551615"
      pat = "^memoh-[1-9][0-9]*-" target "\\.tar\\.gz$"
      conflict = 0
      latest = ""
      latest_file = ""
      latest_digest = ""
    }
    {
      sub(/\r$/, "")
      if ($0 ~ /^[ \t]*$/) next
      if (NF != 2) { conflict = 1; exit 1 }
      digest = tolower($1)
      name = $2
      sub(/^\*/, "", name)
      if (name !~ pat) next
      if (length(digest) != 64 || digest !~ /^[0-9a-f]+$/) { conflict = 1; exit 1 }
      if (name in seen) {
        if (seen[name] != digest) { conflict = 1; exit 1 }
        next
      }
      seen[name] = digest
      rel = name
      sub(/^memoh-/, "", rel)
      sub("-" target "\\.tar\\.gz$", "", rel)
      if (length(rel) > 20) next
      if (length(rel) == 20 && ("v" rel) > ("v" max_u64)) next
      if (latest == "" || length(rel) > length(latest) || (length(rel) == length(latest) && ("v" rel) > ("v" latest))) {
        latest = rel
        latest_file = name
        latest_digest = digest
      }
    }
    END {
      if (conflict) exit 1
      if (latest != "") print latest_digest " " latest_file " " latest
    }
  ' "$2"
}

verify_tar_entries() {
  LC_ALL=C awk -v rel="$2" '
    BEGIN {
      d1 = "bin"
      d2 = "versions"
      d3 = "versions/" rel
      f1 = "bin/memoh"
      f2 = "versions/" rel "/memoh-core"
      f3 = "versions/" rel "/manifest.json"
      bad = 0
    }
    {
      entry = $0
      if (entry == "" || index(entry, "\\") > 0 || substr(entry, 1, 1) == "/") { bad = 1; exit 1 }
      if (entry == d1 || entry == d1 "/" || entry == d2 || entry == d2 "/" || entry == d3 || entry == d3 "/") {
        norm = entry
        sub(/\/$/, "", norm)
        if (norm in seen) { bad = 1; exit 1 }
        seen[norm] = 1
        next
      }
      if (entry == f1 || entry == f2 || entry == f3) {
        if (entry in seen) { bad = 1; exit 1 }
        seen[entry] = 1
        found[entry] = 1
        next
      }
      bad = 1
      exit 1
    }
    END {
      if (bad || !(f1 in found) || !(f2 in found) || !(f3 in found)) exit 1
    }
  ' "$1"
}

verify_launcher_status() {
  printf '%%s\n' "$1" | LC_ALL=C awk -v rel="$2" '
    {
      sub(/\r$/, "")
      if ($0 == "launcher: " rel) ok_launcher = 1
      if ($0 == "key configured: true") ok_key = 1
      if ($0 == "memoh-core: " rel) ok_core = 1
      if ($0 ~ /^source: (https:\/\/[^ \t?#\/\\]+(\/[^ \t?#\\]*)?|http:\/\/(localhost|127\.0\.0\.1|\[::1\])(:[0-9]+)?(\/[^ \t?#\\]*)?)$/) ok_source = 1
    }
    END {
      if (!ok_launcher || !ok_key || !ok_core || !ok_source) exit 1
    }
  '
}

PARENT="${HOME:?}/.local/share"
mkdir -p "$PARENT"
PARENT=$(cd "$PARENT" && pwd -P)
ROOT="$PARENT/memoh"
BIN="$ROOT/bin/memoh"
if [ ! -e "$ROOT" ] && [ ! -L "$ROOT" ]; then
  echo 'Installing Memoh...'
  tmp=$(mktemp -d "$PARENT/.memoh-install.XXXXXXXX")
  trap 'rm -rf "$tmp"' EXIT
  download "$SERVER/downloads/SHA256SUMS.txt" "$tmp/sums"
  match=$(select_bundle "$TARGET" "$tmp/sums") || { echo 'Invalid checksums manifest.' >&2; exit 1; }
  [ -n "$match" ] || { echo 'No client bundle for this platform.' >&2; exit 1; }
  bundle_digest="${match%%%% *}"
  bundle_rest="${match#* }"
  bundle_file="${bundle_rest%%%% *}"
  bundle_release="${bundle_rest#* }"
  download "$SERVER/downloads/$bundle_file" "$tmp/bundle"
  verify_sha256 "$tmp/bundle" "$bundle_digest" || { echo 'Bundle verification failed.' >&2; exit 1; }
  tar -tzf "$tmp/bundle" > "$tmp/entries" || { echo 'Invalid signed client layout.' >&2; exit 1; }
  verify_tar_entries "$tmp/entries" "$bundle_release" || { echo 'Invalid signed client layout.' >&2; exit 1; }
  mkdir -m 700 "$tmp/client"
  tar -xzf "$tmp/bundle" -C "$tmp/client" || { echo 'Invalid signed client layout.' >&2; exit 1; }
  links=$(find "$tmp/client" -type l -print) || { echo 'Invalid signed client layout.' >&2; exit 1; }
  [ -z "$links" ] || { echo 'Invalid signed client layout.' >&2; exit 1; }
  for req_dir in "$tmp/client/bin" "$tmp/client/versions" "$tmp/client/versions/$bundle_release"; do
    [ -d "$req_dir" ] && [ ! -L "$req_dir" ] || { echo 'Invalid signed client layout.' >&2; exit 1; }
  done
  for req_file in "$tmp/client/bin/memoh" "$tmp/client/versions/$bundle_release/memoh-core" "$tmp/client/versions/$bundle_release/manifest.json"; do
    [ -f "$req_file" ] && [ -s "$req_file" ] && [ ! -L "$req_file" ] || { echo 'Invalid signed client layout.' >&2; exit 1; }
  done
  chmod 700 "$tmp/client" "$tmp/client/bin" "$tmp/client/bin/memoh" "$tmp/client/versions" "$tmp/client/versions/$bundle_release" "$tmp/client/versions/$bundle_release/memoh-core"
  chmod 600 "$tmp/client/versions/$bundle_release/manifest.json"
  status_out=$("$tmp/client/bin/memoh" launcher status </dev/null) || { echo 'Invalid signed client layout.' >&2; exit 1; }
  verify_launcher_status "$status_out" "$bundle_release" || { echo 'Invalid signed client layout.' >&2; exit 1; }
  mkdir -m 700 "$ROOT" || exit 1
  mv "$tmp/client/versions" "$ROOT/versions"
  mv "$tmp/client/bin" "$ROOT/bin"
fi
`

const unixConnectRunSetup = `for item in "$ROOT" "$ROOT/bin" "$BIN"; do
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

const unixConnectScriptTemplate = unixConnectPrelude + unixConnectInstallClient + unixConnectRunSetup

const windowsConnectPrelude = `param(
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
`

const windowsConnectInstallClient = `
function Select-MemohBundle {
    param([string]$Path, [string]$Target)
    $pattern = '^memoh-([1-9][0-9]{0,19})-' + [regex]::Escape($Target) + '\.tar\.gz$'
    $seen = [Collections.Generic.Dictionary[string,string]]::new([StringComparer]::Ordinal)
    $chosen = $null
    foreach ($line in @(Get-Content -LiteralPath $Path)) {
        if ([string]::IsNullOrWhiteSpace($line)) { continue }
        $parts = $line.Trim() -split '\s+'
        if ($parts.Count -ne 2) { throw 'Invalid checksums manifest.' }
        $digest = $parts[0].ToLowerInvariant()
        $name = $parts[1]
        if ($name.StartsWith('*')) { $name = $name.Substring(1) }
        if ($name -cmatch $pattern) {
            $relText = $Matches[1]
            if ($digest -cnotmatch '^[0-9a-f]{64}$') { throw 'Invalid checksums manifest.' }
            if ($seen.ContainsKey($name)) {
                if ($seen[$name] -cne $digest) { throw 'Conflicting checksums manifest.' }
                continue
            }
            $seen[$name] = $digest
            [uint64]$rel = 0
            if (![uint64]::TryParse($relText, [Globalization.NumberStyles]::None, [Globalization.CultureInfo]::InvariantCulture, [ref]$rel) -or $rel -eq 0 -or $rel.ToString([Globalization.CultureInfo]::InvariantCulture) -ne $relText) {
                continue
            }
            if (!$chosen -or $rel -gt $chosen.Version) {
                $chosen = @{ Hash = $digest; File = $name; Version = $rel; ReleaseText = $relText }
            }
        }
    }
    return $chosen
}

function Test-MemohArchiveLayout {
    param([string]$ArchivePath, [string]$ReleaseText)
    $entries = @(& "$env:SystemRoot\System32\tar.exe" -tzf $ArchivePath)
    if ($LASTEXITCODE -ne 0) { throw 'Invalid signed client layout.' }
    $allowedDirs = @('bin', 'versions', "versions/$ReleaseText")
    $requiredFiles = @('bin/memoh.exe', "versions/$ReleaseText/memoh-core.exe", "versions/$ReleaseText/manifest.json")
    $seen = [Collections.Generic.HashSet[string]]::new([StringComparer]::Ordinal)
    $foundFiles = [Collections.Generic.HashSet[string]]::new([StringComparer]::Ordinal)
    foreach ($entry in $entries) {
        $text = [string]$entry
        if ([string]::IsNullOrEmpty($text) -or $text.Contains('\') -or $text.StartsWith('/')) { throw 'Invalid signed client layout.' }
        $dirEntry = if ($text.EndsWith('/')) { $text.Substring(0, $text.Length - 1) } else { $text }
        if ($allowedDirs -ccontains $dirEntry) {
            if (!$seen.Add($dirEntry)) { throw 'Invalid signed client layout.' }
            continue
        }
        if ($requiredFiles -ccontains $text) {
            if (!$seen.Add($text)) { throw 'Invalid signed client layout.' }
            [void]$foundFiles.Add($text)
            continue
        }
        throw 'Invalid signed client layout.'
    }
    if ($foundFiles.Count -ne $requiredFiles.Count) { throw 'Invalid signed client layout.' }
}

function Test-MemohLauncherStatus {
    param([string]$LauncherPath, [string]$ReleaseText)
    $statusLines = @($null | & $LauncherPath launcher status)
    if ($LASTEXITCODE -ne 0) { throw 'Invalid signed client layout.' }
    $okLauncher = $false
    $okKey = $false
    $okCore = $false
    $okSource = $false
    foreach ($line in $statusLines) {
        $text = [string]$line
        if ($text -ceq "launcher: $ReleaseText") { $okLauncher = $true }
        if ($text -ceq 'key configured: true') { $okKey = $true }
        if ($text -ceq "memoh-core: $ReleaseText") { $okCore = $true }
        if ($text -cmatch '^source: (\S+)$') {
            $rawSource = $Matches[1]
            if (!$rawSource.Contains('?') -and !$rawSource.Contains('#') -and !$rawSource.Contains('\')) {
                try {
                    $srcUri = [uri]$rawSource
                    if ($srcUri.IsAbsoluteUri -and $srcUri.UserInfo -eq '' -and $srcUri.Query -eq '' -and $srcUri.Fragment -eq '' -and ($srcUri.Scheme -eq 'https' -or ($srcUri.Scheme -eq 'http' -and $srcUri.IsLoopback))) {
                        $okSource = $true
                    }
                } catch {
                    $okSource = $false
                }
            }
        }
    }
    if (!$okLauncher -or !$okKey -or !$okCore -or !$okSource) { throw 'Invalid signed client layout.' }
}

if (!(Test-Path -LiteralPath $installRoot)) {
    $tmpDir = Join-Path (Split-Path -Parent $installRoot) ('.memoh-install-' + [guid]::NewGuid().ToString('N'))
    New-Item -ItemType Directory -Path $tmpDir | Out-Null
    try {
        $sumsPath = Join-Path $tmpDir 'sums.txt'
        Invoke-WebRequest -UseBasicParsing -MaximumRedirection 0 -Uri "$Server/downloads/SHA256SUMS.txt" -OutFile $sumsPath
        $chosen = Select-MemohBundle -Path $sumsPath -Target $target
        if (!$chosen) { throw 'No signed client bundle for this platform.' }
        $asset = Join-Path $tmpDir 'bundle.tar.gz'
        Invoke-WebRequest -UseBasicParsing -MaximumRedirection 0 -Uri "$Server/downloads/$($chosen.File)" -OutFile $asset
        if ((Get-FileHash -LiteralPath $asset -Algorithm SHA256).Hash.ToLowerInvariant() -cne $chosen.Hash) { throw 'Bundle verification failed.' }
        Test-MemohArchiveLayout -ArchivePath $asset -ReleaseText $chosen.ReleaseText
        $stage = Join-Path $tmpDir 'client'
        New-Item -ItemType Directory -Path $stage | Out-Null
        & "$env:SystemRoot\System32\tar.exe" -xzf $asset -C $stage
        if ($LASTEXITCODE -ne 0) { throw 'Invalid signed client layout.' }
        foreach ($reqDir in @("$stage\bin", "$stage\versions", "$stage\versions\$($chosen.ReleaseText)")) {
            if (!(Test-Path -LiteralPath $reqDir -PathType Container)) { throw 'Invalid signed client layout.' }
        }
        foreach ($reqFile in @("$stage\bin\memoh.exe", "$stage\versions\$($chosen.ReleaseText)\memoh-core.exe", "$stage\versions\$($chosen.ReleaseText)\manifest.json")) {
            if (!(Test-Path -LiteralPath $reqFile -PathType Leaf)) { throw 'Invalid signed client layout.' }
            if ((Get-Item -LiteralPath $reqFile -Force).Length -le 0) { throw 'Invalid signed client layout.' }
        }
        $stageItem = Get-Item -LiteralPath $stage -Force
        if ($stageItem.Attributes -band [IO.FileAttributes]::ReparsePoint) { throw 'Invalid signed client layout.' }
        foreach ($item in @(Get-ChildItem -LiteralPath $stage -Recurse -Force)) {
            if ($item.Attributes -band [IO.FileAttributes]::ReparsePoint) { throw 'Invalid signed client layout.' }
        }
        Test-MemohLauncherStatus -LauncherPath "$stage\bin\memoh.exe" -ReleaseText $chosen.ReleaseText
        [IO.Directory]::Move($stage, $installRoot)
    } finally {
        Remove-Item -LiteralPath $tmpDir -Recurse -Force -ErrorAction SilentlyContinue
    }
}
`

const windowsConnectRunSetup = `foreach ($path in @($installRoot, "$installRoot\bin", $memohBin)) {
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

const windowsConnectScriptTemplate = windowsConnectPrelude + windowsConnectInstallClient + windowsConnectRunSetup

func renderUnixConnectScript(defaultServer string) string {
	return fmt.Sprintf(unixConnectScriptTemplate, shellSingleQuote(defaultServer))
}

func renderWindowsConnectScript(defaultServer string) string {
	return fmt.Sprintf(windowsConnectScriptTemplate, psSingleQuote(defaultServer))
}
