import { describe, expect, it } from 'vitest'
import { WorkspacePairingService, scrubErrorEvent } from '@memoh/api-sdk'
import { isNonReplayableProcedure } from '../v2'
import { WEB_PATH_REDACTORS, containsWorkspaceSecretMarker } from '@/infra/sentry'
import {
  buildPrivateSetupCommand,
  isEnrollmentCode,
  verifyInstallCommand,
} from './connectCommand'

const VALID_SHA = '0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef'
const VALID_TOKEN = 'mc_penr_dev_0123456789ABCDEFGHIJKL'

function quotePosix(value: string): string {
  return `'${value.replaceAll('\'', '\'\\\'\'')}'`
}

function encodeUtf8Base64(value: string): string {
  return Buffer.from(value, 'utf8').toString('base64')
}

function makePosixCommand({
  baseUrl = 'https://releases.example.invalid/cli',
  version = '0.0.2-SNAPSHOT.2',
  sha = VALID_SHA,
  origin = 'https://app.example.invalid',
  workdir = '',
  tenantScope = false,
} = {}): string {
  const proto = baseUrl.startsWith('http://') ? '=http' : '=https'
  let cmd = `(set -eu; umask 077; d=$(mktemp -d); trap 'rm -rf "$d"' EXIT; curl -q -fsS --proto '${proto}' --max-redirs 0 '${baseUrl}/install-${version}.sh' -o "$d/install.sh"; got=$( (command -v sha256sum >/dev/null 2>&1 && sha256sum "$d/install.sh" || shasum -a 256 "$d/install.sh") | awk '{print $1}' ); [ "$got" = '${sha}' ] || { echo 'installer verification failed' >&2; exit 1; }; sh "$d/install.sh" --server ${quotePosix(origin)}`
  if (workdir) {
    cmd += ` --workdir ${quotePosix(workdir)}`
  }
  if (tenantScope) {
    cmd += ' --scope tenant'
  }
  return `${cmd})`
}

function makePowerShellCommand({
  baseUrl = 'https://releases.example.invalid/cli',
  version = '0.0.2-SNAPSHOT.2',
  sha = VALID_SHA,
  origin = 'https://app.example.invalid',
  workdir = '',
  tenantScope = false,
} = {}): string {
  let cmd = `& { $ErrorActionPreference = 'Stop'; $d = Join-Path ([IO.Path]::GetTempPath()) ('memoh-' + [Guid]::NewGuid().ToString('N')); New-Item -ItemType Directory -Path $d -Force | Out-Null; try { $s = Join-Path $d 'install.ps1'; Invoke-WebRequest -UseBasicParsing -MaximumRedirection 0 -Uri '${baseUrl}/install-${version}.ps1' -OutFile $s; if ((Get-FileHash -LiteralPath $s -Algorithm SHA256).Hash.ToLowerInvariant() -ne '${sha}') { throw 'Installer verification failed' }; & $s -Server '${origin}'`
  if (workdir) {
    cmd += ` -Workdir ([Text.Encoding]::UTF8.GetString([Convert]::FromBase64String('${encodeUtf8Base64(workdir)}')))`
  }
  if (tenantScope) {
    cmd += ' -Scope \'tenant\''
  }
  return `${cmd} } finally { Remove-Item -LiteralPath $d -Recurse -Force -ErrorAction SilentlyContinue } }`
}

describe('verifyInstallCommand & buildPrivateSetupCommand', () => {
  it('accepts canonical POSIX commands matching exact intent including quoted workdir and tenant scope', () => {
    const workdir = '/Users/alice/it\'s a project/\u5de5\u4f5c\u533a'
    const command = makePosixCommand({ workdir, tenantScope: true })
    const verified = verifyInstallCommand(command, {
      platform: 'posix',
      serverOrigin: 'https://app.example.invalid',
      ownerScope: 'tenant',
      workdir,
    })
    expect(verified).toEqual({
      platform: 'posix',
      version: '0.0.2-SNAPSHOT.2',
      command,
      supportsSetupPipe: true,
    })

    const piped = buildPrivateSetupCommand(verified!, VALID_TOKEN)
    expect(piped).not.toBeNull()
    expect(piped).toContain('case "$(LC_ALL=C \\type printf 2>/dev/null)" in *builtin*) \\printf \'%s\\n\' \'mc_penr_dev_0123456789ABCDEFGHIJKL\' | sh "$d/install.sh" --server ')
    expect(piped).toContain('--workdir \'/Users/alice/it\'\\\'\'s a project/\u5de5\u4f5c\u533a\' --scope tenant')
    expect(piped?.endsWith('esac)')).toBe(true)
  })

  it('accepts loopback HTTP origins for local development and rejects non-loopback HTTP', () => {
    const localCmd = makePosixCommand({
      baseUrl: 'http://localhost:18080/cli',
      origin: 'http://127.0.0.1:3000',
    })
    expect(
      verifyInstallCommand(localCmd, {
        platform: 'posix',
        serverOrigin: 'http://127.0.0.1:3000',
        ownerScope: 'user',
        workdir: '',
      }),
    ).not.toBeNull()

    const remoteHttpCmd = makePosixCommand({
      baseUrl: 'http://example.invalid/cli',
      origin: 'http://example.invalid',
    })
    expect(
      verifyInstallCommand(remoteHttpCmd, {
        platform: 'posix',
        serverOrigin: 'http://example.invalid',
        ownerScope: 'user',
        workdir: '',
      }),
    ).toBeNull()
  })

  it('rejects tampered POSIX commands, retired paths, secret markers, and intent mismatches', () => {
    const base = makePosixCommand()
    const intent = {
      platform: 'posix' as const,
      serverOrigin: 'https://app.example.invalid',
      ownerScope: 'user' as const,
      workdir: '',
    }

    expect(verifyInstallCommand(`${base.slice(0, -1)}; id)`, intent)).toBeNull()
    expect(verifyInstallCommand(makePosixCommand({ baseUrl: 'https://releases.example.invalid/downloads' }), intent)).toBeNull()
    expect(verifyInstallCommand(makePosixCommand({ baseUrl: 'https://releases.example.invalid/v1/releases' }), intent)).toBeNull()
    expect(verifyInstallCommand(makePosixCommand({ baseUrl: 'https://releases.example.invalid/memoh/cli' }), intent)).toBeNull()
    expect(verifyInstallCommand(makePosixCommand({ sha: VALID_SHA.toUpperCase() }), intent)).toBeNull()
    expect(verifyInstallCommand(makePosixCommand({ tenantScope: true }), intent)).toBeNull()
    expect(verifyInstallCommand(makePosixCommand({ workdir: '/tmp/other' }), intent)).toBeNull()
    expect(verifyInstallCommand(makePosixCommand({ origin: 'https://evil.example.invalid' }), intent)).toBeNull()
    expect(verifyInstallCommand(makePosixCommand({ workdir: `/tmp/${VALID_TOKEN}` }), { ...intent, workdir: `/tmp/${VALID_TOKEN}` })).toBeNull()
  })

  it('verifies canonical Windows PowerShell commands with supportsSetupPipe forced to false', () => {
    const workdir = 'C:\\Users\\Alice\\\u9879\u76ee'
    const psCommand = makePowerShellCommand({ workdir, tenantScope: true })
    const verified = verifyInstallCommand(psCommand, {
      platform: 'powershell',
      serverOrigin: 'https://app.example.invalid',
      ownerScope: 'tenant',
      workdir,
    })
    expect(verified).toEqual({
      platform: 'powershell',
      version: '0.0.2-SNAPSHOT.2',
      command: psCommand,
      supportsSetupPipe: false,
    })
    expect(buildPrivateSetupCommand(verified!, VALID_TOKEN)).toBeNull()
  })

  it('validates strict enrollment token wire shape and rejects non-enrollment tokens or shell metacharacters', () => {
    expect(isEnrollmentCode(VALID_TOKEN)).toBe(true)
    expect(isEnrollmentCode('mc_penr_prod_us_0123456789abcdefghijkl')).toBe(true)
    expect(isEnrollmentCode('mc_enr_prod_us_0123456789abcdefghijkl')).toBe(false)

    expect(isEnrollmentCode('mc_pat_dev_0123456789ABCDEFGHIJKL')).toBe(false)
    expect(isEnrollmentCode('mc_wk_dev_0123456789ABCDEFGHIJKL')).toBe(false)
    expect(isEnrollmentCode('mc_tk_dev_0123456789ABCDEFGHIJKL')).toBe(false)
    expect(isEnrollmentCode('mc_penr_dev_short')).toBe(false)
    expect(isEnrollmentCode(`${VALID_TOKEN}'; id #`)).toBe(false)
    expect(isEnrollmentCode(`${VALID_TOKEN}\n`)).toBe(false)
    expect(isEnrollmentCode('mc_penr_bad__env_0123456789ABCDEFGHIJKL')).toBe(false)
    expect(isEnrollmentCode(`mc_penr_dev_${'A'.repeat(260)}`)).toBe(false)
  })

  it('redacts portal codes and prevents CAPTCHA replay of every browser write', () => {
    expect(containsWorkspaceSecretMarker(VALID_TOKEN)).toBe(true)
    const event = scrubErrorEvent({ message: `token=${VALID_TOKEN}` }, { pathRedactors: WEB_PATH_REDACTORS })
    expect(JSON.stringify(event)).not.toContain(VALID_TOKEN)
    const prefix = `/${WorkspacePairingService.typeName}/`
    for (const method of ['CreatePortalEnrollment', 'DecidePortalEnrollment', 'CancelPortalEnrollment']) {
      expect(isNonReplayableProcedure(prefix + method)).toBe(true)
    }
    expect(isNonReplayableProcedure(prefix + 'GetPortalEnrollment')).toBe(false)
  })
})
