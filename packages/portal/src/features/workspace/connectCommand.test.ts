import { describe, expect, it } from 'vitest';
import { buildPrivateSetupCommand, isEnrollmentCode, verifyInstallCommand } from './connectCommand';

const VALID_SHA = 'a'.repeat(64);
const VALID_TOKEN = 'mc_enr_live_ABCDEFGHIJKLMNOPQRSTUVWXYZ234567AbCdEf';

function makePosixCommand({
  baseUrl = 'https://releases.example.test/cli',
  version = '0.0.2-SNAPSHOT.2',
  sha = VALID_SHA,
  origin = 'https://memoh.example.com',
  workdirQuoted = '',
  tenantScope = false,
} = {}): string {
  const proto = baseUrl.startsWith('http://') ? '=http' : '=https';
  let cmd = `(set -eu; umask 077; d=$(mktemp -d); trap 'rm -rf "$d"' EXIT; curl -q -fsS --proto '${proto}' --max-redirs 0 '${baseUrl}/install-${version}.sh' -o "$d/install.sh"; got=$( (command -v sha256sum >/dev/null 2>&1 && sha256sum "$d/install.sh" || shasum -a 256 "$d/install.sh") | awk '{print $1}' ); [ "$got" = '${sha}' ] || { echo 'installer verification failed' >&2; exit 1; }; sh "$d/install.sh" --server '${origin}'`;
  if (workdirQuoted) cmd += ` --workdir ${workdirQuoted}`;
  if (tenantScope) cmd += ' --scope tenant';
  return `${cmd})`;
}

function makePowerShellCommand({
  baseUrl = 'https://releases.example.test/cli',
  version = '0.0.2-SNAPSHOT.2',
  sha = VALID_SHA,
  origin = 'https://memoh.example.com',
  workdirBase64 = '',
  tenantScope = false,
} = {}): string {
  let cmd = `& { $ErrorActionPreference = 'Stop'; $d = Join-Path ([IO.Path]::GetTempPath()) ('memoh-' + [Guid]::NewGuid().ToString('N')); New-Item -ItemType Directory -Path $d -Force | Out-Null; try { $s = Join-Path $d 'install.ps1'; Invoke-WebRequest -UseBasicParsing -MaximumRedirection 0 -Uri '${baseUrl}/install-${version}.ps1' -OutFile $s; if ((Get-FileHash -LiteralPath $s -Algorithm SHA256).Hash.ToLowerInvariant() -ne '${sha}') { throw 'Installer verification failed' }; & $s -Server '${origin}'`;
  if (workdirBase64) {
    cmd += ` -Workdir ([Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('${workdirBase64}')))`;
  }
  if (tenantScope) cmd += " -Scope 'tenant'";
  return `${cmd} } finally { Remove-Item -LiteralPath $d -Recurse -Force -ErrorAction SilentlyContinue } }`;
}

describe('connectCommand invariants', () => {
  it('accepts only valid structured single-use enrollment tokens and rejects other secret kinds or shell metacharacters', () => {
    expect(isEnrollmentCode(VALID_TOKEN)).toBe(true);
    expect(isEnrollmentCode('mc_enr_dev_local_234567ABCDEFGHIJKLMNOPQRSTUVWXYZ012345')).toBe(true);

    const rejected = [
      '',
      'mc_pat_live_ABCDEFGHIJKLMNOPQRSTUVWXYZ234567AbCdEf',
      'mc_tk_live_ABCDEFGHIJKLMNOPQRSTUVWXYZ234567AbCdEf',
      'mc_wk_live_ABCDEFGHIJKLMNOPQRSTUVWXYZ234567AbCdEf',
      'mc_enr_live_tooshort',
      'mc_enr__ABCDEFGHIJKLMNOPQRSTUVWXYZ234567AbCdEf',
      'mc_enr_live__ABCDEFGHIJKLMNOPQRSTUVWXYZ234567AbCdEf',
      'mc_enr_live-env_ABCDEFGHIJKLMNOPQRSTUVWXYZ234567AbCdEf',
      ` ${VALID_TOKEN}`,
      `${VALID_TOKEN}\n`,
      `${VALID_TOKEN}';id;'`,
      `mc_enr_live_ABCDEFGHIJKLMNOP$(whoami)234567AbCdEf`,
      `mc_enr_live_ABCDEFGHIJKLMNOP\`id\`QRSTUV234567AbCdEf`,
      `mc_enr_live_${'A'.repeat(250)}`,
    ];
    for (const candidate of rejected) {
      expect(isEnrollmentCode(candidate)).toBe(false);
    }
  });

  it('pipes the one-time token strictly into the verified final POSIX sh execution node after SHA-256 verification', () => {
    const workdir = "/work/bob's café";
    const command = makePosixCommand({
      workdirQuoted: "'/work/bob'\\''s café'",
      tenantScope: true,
    });
    const verified = verifyInstallCommand(command, {
      platform: 'posix',
      serverOrigin: 'https://memoh.example.com',
      ownerScope: 'tenant',
      workdir,
    });
    expect(verified).not.toBeNull();
    expect(verified?.supportsSetupPipe).toBe(true);

    const composed = buildPrivateSetupCommand(verified!, VALID_TOKEN);
    expect(composed).not.toBeNull();
    const verifyIdx = composed!.indexOf(`[ "$got" = '${VALID_SHA}' ]`);
    const guardIdx = composed!.indexOf('LC_ALL=C \\type printf');
    const pipeIdx = composed!.indexOf(
      `\\printf '%s\\n' '${VALID_TOKEN}' | sh "$d/install.sh" --server 'https://memoh.example.com' --workdir '/work/bob'\\''s café' --scope tenant`,
    );
    expect(verifyIdx).toBeGreaterThan(0);
    expect(guardIdx).toBeGreaterThan(verifyIdx);
    expect(pipeIdx).toBeGreaterThan(guardIdx);
    expect(composed!.startsWith('(set -eu; ')).toBe(true);
    expect(composed!.endsWith(')')).toBe(true);
    // Token appears solely as the single-quoted data argument to built-in printf.
    expect(composed!.split(VALID_TOKEN)).toHaveLength(2);
  });

  it('rejects tampered, retired, non-canonical, secret-bearing, or intent-mismatched commands', () => {
    const baseIntent = {
      platform: 'posix' as const,
      serverOrigin: 'https://memoh.example.com',
      ownerScope: 'user' as const,
      workdir: '',
    };
    const validPosix = makePosixCommand();

    expect(verifyInstallCommand(validPosix, { ...baseIntent, ownerScope: 'tenant' })).toBeNull();
    expect(verifyInstallCommand(makePosixCommand({ tenantScope: true }), baseIntent)).toBeNull();
    expect(verifyInstallCommand(validPosix, { ...baseIntent, workdir: '/other' })).toBeNull();
    expect(verifyInstallCommand(validPosix, { ...baseIntent, serverOrigin: 'https://other.example.com' })).toBeNull();
    expect(
      verifyInstallCommand(makePosixCommand({ origin: 'http://192.168.1.20:3000' }), {
        ...baseIntent,
        serverOrigin: 'http://192.168.1.20:3000',
      }),
    ).toBeNull();
    expect(verifyInstallCommand(`${validPosix}; id`, baseIntent)).toBeNull();
    expect(
      verifyInstallCommand(validPosix.replace('sh "$d/install.sh"', 'cat "$d/install.sh" | sh'), baseIntent),
    ).toBeNull();
    expect(
      verifyInstallCommand(makePosixCommand({ baseUrl: 'https://releases.example.test/downloads' }), baseIntent),
    ).toBeNull();
    expect(
      verifyInstallCommand(makePosixCommand({ baseUrl: 'https://releases.example.test/v1/releases' }), baseIntent),
    ).toBeNull();
    expect(
      verifyInstallCommand(makePosixCommand({ workdirQuoted: "'/tmp/mc_pat_live_leak'" }), {
        ...baseIntent,
        workdir: '/tmp/mc_pat_live_leak',
      }),
    ).toBeNull();
    expect(verifyInstallCommand(makePowerShellCommand(), baseIntent)).toBeNull();
  });

  it('keeps Windows PowerShell commands verified for two-step setup while refusing piped one-copy composition', () => {
    const psCmd = makePowerShellCommand({
      workdirBase64: 'L3dvcmsvYXBw',
      tenantScope: false,
    });
    const verified = verifyInstallCommand(psCmd, {
      platform: 'powershell',
      serverOrigin: 'https://memoh.example.com',
      ownerScope: 'user',
      workdir: '/work/app',
    });
    expect(verified).not.toBeNull();
    expect(verified?.platform).toBe('powershell');
    expect(verified?.supportsSetupPipe).toBe(false);
    expect(buildPrivateSetupCommand(verified!, VALID_TOKEN)).toBeNull();
    expect(
      verifyInstallCommand(makePosixCommand(), {
        platform: 'powershell',
        serverOrigin: 'https://memoh.example.com',
        ownerScope: 'user',
        workdir: '',
      }),
    ).toBeNull();
  });
});
