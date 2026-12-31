import assert from "node:assert/strict";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import test from "node:test";

import {
  loadPlatforms,
  packRelease,
  renderPosixInstaller,
  renderPowerShellInstaller,
} from "./pack.mjs";
import { verifyRelease } from "./verify.mjs";

const TEST_BASE_URL = "https://downloads.example.invalid/cli";
const TEST_VERSION = "1.2.3";
const TEST_COMMIT = "c".repeat(40);
const WIN_AMD64_SHA = "a".repeat(64);
const WIN_ARM64_SHA = "b".repeat(64);

function renderSamplePowerShellInstaller(overrides = {}) {
  const allPlatforms = loadPlatforms();
  const artifacts = {
    "windows-amd64": { sha256: WIN_AMD64_SHA },
    "windows-arm64": { sha256: WIN_ARM64_SHA },
  };
  return renderPowerShellInstaller({
    version: TEST_VERSION,
    baseURL: TEST_BASE_URL,
    artifacts,
    allPlatforms,
    ...overrides,
  });
}

test("renderPowerShellInstaller preserves transport, verification, and invocation invariants", () => {
  const script = renderSamplePowerShellInstaller({
    artifacts: {
      "windows-amd64": { sha256: WIN_AMD64_SHA },
    },
  });

  assert.ok(script.includes(`[string]$BaseUrl = '${TEST_BASE_URL}'`));
  assert.ok(script.includes("[string]$InstallDir = (Join-Path $env:LOCALAPPDATA 'Memoh\\bin')"));
  assert.ok(script.includes(`$Version = '${TEST_VERSION}'`));
  assert.ok(script.includes("$ParsedBase.Scheme -ne 'https' -and -not $IsLoopbackHttp"));
  assert.ok(script.includes("Invoke-WebRequest -UseBasicParsing -MaximumRedirection 0 -Uri $DownloadUrl -OutFile $TempBin"));
  assert.ok(script.includes('$DownloadUrl = "$BaseUrl/memoh-$Version-$Platform.exe"'));
  assert.ok(script.includes("$ActualSha256 = (Get-FileHash -LiteralPath $TempBin -Algorithm SHA256).Hash.ToLowerInvariant()"));
  assert.ok(script.includes("if ($ActualSha256 -ne $ExpectedSha256)"));
  assert.ok(script.includes(`  'windows-amd64' = '${WIN_AMD64_SHA}'`));
  assert.ok(script.includes("  'windows-arm64' = 'unavailable'"));
  assert.ok(script.includes("$SetupArgs += @('--workdir', $Workdir)"));
  assert.ok(script.includes("$SetupArgs += @('--scope', $Scope)"));
  assert.ok(script.includes("& $TargetBin @SetupArgs"));
  assert.ok(script.includes("if ($LASTEXITCODE -ne 0) {\n    exit $LASTEXITCODE\n  }"));
  assert.doesNotMatch(script, /\/v1\/releases\//);
});

test("renderPowerShellInstaller reuses an identical verified binary before replacing it", () => {
  const script = renderSamplePowerShellInstaller();

  const actualVerifyIdx = script.indexOf("if ($ActualSha256 -ne $ExpectedSha256)");
  const reuseInitIdx = script.indexOf("$ReuseExisting = $false");
  const targetCheckIdx = script.indexOf("if (Test-Path -LiteralPath $TargetBin -PathType Leaf)");
  const targetHashIdx = script.indexOf(
    "$TargetSha256 = (Get-FileHash -LiteralPath $TargetBin -Algorithm SHA256).Hash.ToLowerInvariant()",
  );
  const targetEqIdx = script.indexOf("if ($TargetSha256 -eq $ExpectedSha256)");
  const reuseTrueIdx = script.indexOf("$ReuseExisting = $true");
  const copyGuardIdx = script.indexOf("if (-not $ReuseExisting)");
  const copyIdx = script.indexOf("Copy-Item -LiteralPath $TempBin -Destination $StagedBin -Force");
  const moveIdx = script.indexOf("Move-Item -LiteralPath $StagedBin -Destination $TargetBin -Force");
  const invokeIdx = script.indexOf("& $TargetBin @SetupArgs");

  assert.ok(actualVerifyIdx >= 0);
  assert.ok(reuseInitIdx > actualVerifyIdx);
  assert.ok(targetCheckIdx > reuseInitIdx);
  assert.ok(targetHashIdx > targetCheckIdx);
  assert.ok(targetEqIdx > targetHashIdx);
  assert.ok(reuseTrueIdx > targetEqIdx);
  assert.ok(copyGuardIdx > reuseTrueIdx);
  assert.ok(copyIdx > copyGuardIdx);
  assert.ok(moveIdx > copyIdx);
  assert.ok(invokeIdx > moveIdx);
});

test("renderPowerShellInstaller fails non-destructively with recovery guidance when Move-Item fails", () => {
  const script = renderSamplePowerShellInstaller();

  const moveTryMarker = "    try {\n      Move-Item -LiteralPath $StagedBin -Destination $TargetBin -Force";
  const moveTryStart = script.indexOf(moveTryMarker);
  assert.ok(moveTryStart >= 0, "Move-Item must be wrapped in a dedicated try block");
  const catchStart = script.indexOf("\n    } catch {\n", moveTryStart);
  assert.ok(catchStart > moveTryStart, "Move-Item try block must have a catch block");
  const afterReplaceIdx = script.indexOf("\n\n  $Existing = Get-Command memoh", catchStart);
  assert.ok(afterReplaceIdx > catchStart);

  const tryBody = script.slice(moveTryStart, catchStart);
  const catchBody = script.slice(catchStart, afterReplaceIdx);
  assert.ok(tryBody.includes("$StagedBin = $null"));
  assert.equal(catchBody.includes("$StagedBin = $null"), false);
  assert.ok(catchBody.includes("$MoveError = $_.Exception.Message"));
  assert.ok(catchBody.includes("if (Test-Path -LiteralPath $TargetBin -PathType Leaf -ErrorAction SilentlyContinue)"));
  assert.ok(
    catchBody.includes(
      "Failed to replace $TargetBin because the file could not be overwritten (it may be in use by a running Memoh background service): $MoveError",
    ),
  );
  assert.ok(catchBody.includes("The existing installation and configuration were left untouched."));
  assert.ok(catchBody.includes("Wait for the running service to update automatically"));
  assert.ok(catchBody.includes('run `"$TargetBin`" daemon stop'));
  assert.ok(catchBody.includes('(or `"$TargetBin`" daemon unregister if you need to re-register)'));
  assert.ok(catchBody.includes("\n      throw\n"));

  const finallyStart = script.indexOf("\n} finally {\n");
  assert.ok(finallyStart >= 0);
  const finallyBody = script.slice(finallyStart);
  assert.match(finallyBody, /Remove-Item -LiteralPath \$StagedBin -Force -ErrorAction SilentlyContinue/);
  assert.match(finallyBody, /Remove-Item -LiteralPath \$TempDir -Recurse -Force -ErrorAction SilentlyContinue/);
  assert.doesNotMatch(finallyBody, /\$TargetBin/);
});

test("renderPowerShellInstaller never contains destructive process, service, privilege, or target-removal commands", () => {
  const script = renderSamplePowerShellInstaller();

  for (const forbidden of [
    /\bStop-Process\b/i,
    /\btaskkill\b/i,
    /\bStop-ScheduledTask\b/i,
    /\bUnregister-ScheduledTask\b/i,
    /\bRemove-Item\b[^\n]*\$TargetBin/i,
    /\bRename-Item\b[^\n]*\$TargetBin/i,
    /\bicacls\b/i,
    /\btakeown\b/i,
    /\bStart-Process\b[^\n]*-Verb\s+RunAs/i,
    /&\s*\$TargetBin\s+daemon\s+(?:stop|unregister)\b/i,
    /\bmemoh(?:\.exe)?\s+daemon\s+(?:stop|unregister)\b/i,
  ]) {
    assert.doesNotMatch(script, forbidden);
  }

  const invocations = script.match(/&\s*\$TargetBin[^\n]*/g) || [];
  assert.deepEqual(invocations, ["& $TargetBin @SetupArgs"]);
});

test("packRelease emits a PowerShell installer passing verifyRelease with safe repeat-install handling", (t) => {
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "memoh-pack-test-"));
  t.after(() => fs.rmSync(tmp, { recursive: true, force: true }));
  const binDir = path.join(tmp, "bins");
  const outDir = path.join(tmp, "release");
  fs.mkdirSync(binDir, { recursive: true });

  const platforms = loadPlatforms();
  const prebuiltMap = {};
  for (const [target, entry] of Object.entries(platforms)) {
    const file = path.join(binDir, `${target}-${entry.bin}`);
    fs.writeFileSync(file, `fake-binary-${target}-${TEST_VERSION}\n`, { mode: 0o755 });
    prebuiltMap[target] = file;
  }

  const manifest = packRelease({
    version: TEST_VERSION,
    outDir,
    commit: TEST_COMMIT,
    baseURL: TEST_BASE_URL,
    prebuiltMap,
  });
  const verified = verifyRelease({
    dir: outDir,
    version: TEST_VERSION,
    requireAll: true,
    expectedChannel: "stable",
    runHostSmoke: false,
  });
  assert.equal(verified.version, manifest.version);
  assert.equal(verified.installers.powershell.file, `install-${TEST_VERSION}.ps1`);

  const psScript = fs.readFileSync(path.join(outDir, verified.installers.powershell.file), "utf8");
  assert.match(psScript, /\$ReuseExisting = \$true/);
  assert.match(psScript, /Move-Item -LiteralPath \$StagedBin -Destination \$TargetBin -Force/);
  assert.match(psScript, /The existing installation and configuration were left untouched\./);
  assert.doesNotMatch(psScript, /\b(?:Stop-Process|taskkill|Stop-ScheduledTask|Unregister-ScheduledTask)\b/i);
});

test("renderPosixInstaller cleans up temporary download directory and clears traps before exec", () => {
  const allPlatforms = loadPlatforms();
  const script = renderPosixInstaller({
    version: TEST_VERSION,
    baseURL: TEST_BASE_URL,
    artifacts: {
      "linux-amd64": { sha256: WIN_AMD64_SHA },
      "darwin-arm64": { sha256: WIN_ARM64_SHA },
    },
    allPlatforms,
  });

  const cleanupIdx = script.lastIndexOf("\ncleanup\n");
  const clearTrapIdx = script.lastIndexOf("\ntrap - EXIT HUP INT TERM\n");
  const execIdx = script.lastIndexOf('\nexec "${TARGET_BIN}" "$@"\n');

  assert.ok(cleanupIdx >= 0, "POSIX installer must call cleanup before exec");
  assert.ok(clearTrapIdx > cleanupIdx, "POSIX installer must clear exit/signal traps after cleanup");
  assert.ok(execIdx > clearTrapIdx, "POSIX installer must exec target binary only after cleanup");
});
