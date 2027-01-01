import { containsWorkspaceSecretMarker, normalizeStrictConnectOrigin, validateOptionalWorkdir } from './helpers'

export type ConnectPlatform = 'posix' | 'powershell'
export type ConnectScope = 'user' | 'tenant'

export interface ConnectIntent {
  readonly platform: ConnectPlatform
  readonly serverOrigin: string
  readonly ownerScope: ConnectScope
  readonly workdir: string
  readonly installTarget?: {
    readonly baseUrl: string
    readonly version: string
    readonly posixScriptSha: string
    readonly windowsScriptSha: string
  }
}

export interface VerifiedInstallCommand {
  readonly platform: ConnectPlatform
  readonly version: string
  readonly command: string
  readonly supportsSetupPipe: boolean
}

const CONTROL_CHAR_RE = /[\p{Cc}\p{Cs}\u2028\u2029]/u
const SHA256_LOWER_HEX_RE = /^[0-9a-f]{64}$/
const SEMVER_RE =
  /^(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})\.(0|[1-9][0-9]{0,5})(?:-([0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*))?$/
const SAFE_URL_FORBIDDEN_RE = /['"`$;|<>\\\s&?#]/
const STRICT_BASE64_RE = /^(?:[A-Za-z0-9+/]{4})*(?:[A-Za-z0-9+/]{2}==|[A-Za-z0-9+/]{3}=)?$/

const MAX_ENROLLMENT_CODE_BYTES = 256
const ENROLLMENT_PREFIX = 'mc_penr_'
const ENROLLMENT_ENV_RE = /^[a-z][a-z0-9_]{1,31}$/
const ENROLLMENT_PAYLOAD_RE = /^[0-9A-Za-z]{22,}$/

const PROTO_HTTPS = '=https'
const PROTO_HTTP = '=http'

const POSIX_HEAD = '(set -eu; umask 077; d=$(mktemp -d); trap \'rm -rf "$d"\' EXIT; curl -q -fsS --proto \''
const POSIX_URL_SEP = '\' --max-redirs 0 \''
const POSIX_HASH_MID =
  '\' -o "$d/install.sh"; got=$( (command -v sha256sum >/dev/null 2>&1 && sha256sum "$d/install.sh" || shasum -a 256 "$d/install.sh") | awk \'{print $1}\' ); [ "$got" = \''
const POSIX_EXEC_MID = '\' ] || { echo \'installer verification failed\' >&2; exit 1; }; sh "$d/install.sh" --server '
const POSIX_EXEC_ANCHOR = '; sh "$d/install.sh" --server '
const POSIX_SCOPE = ' --scope tenant'
const POSIX_SUFFIX = ')'

const PS_HEAD =
  '& { $ErrorActionPreference = \'Stop\'; $d = Join-Path ([IO.Path]::GetTempPath()) (\'memoh-\' + [Guid]::NewGuid().ToString(\'N\')); New-Item -ItemType Directory -Path $d -Force | Out-Null; try { $s = Join-Path $d \'install.ps1\'; Invoke-WebRequest -UseBasicParsing -MaximumRedirection 0 -Uri \''
const PS_HASH_MID = '\' -OutFile $s; if ((Get-FileHash -LiteralPath $s -Algorithm SHA256).Hash.ToLowerInvariant() -ne \''
const PS_EXEC_MID = '\') { throw \'Installer verification failed\' }; & $s -Server '
const PS_WORKDIR_HEAD = ' -Workdir ([Text.Encoding]::UTF8.GetString([Convert]::FromBase64String(\''
const PS_WORKDIR_TAIL = '\')))'
const PS_SCOPE = ' -Scope \'tenant\''
const PS_SUFFIX = ' } finally { Remove-Item -LiteralPath $d -Recurse -Force -ErrorAction SilentlyContinue } }'

const RETIRED_PATH_FRAGMENTS = ['/connect.sh', '/connect.ps1', '/downloads/', '/client-releases/'] as const
const RETIRED_PATH_SEGMENTS = ['/v1/releases', '/v1/channels', '/memoh/cli'] as const

const utf8Encoder = new TextEncoder()
const strictUtf8Decoder = new TextDecoder('utf-8', { fatal: true })

function hasDisallowedControl(raw: string): boolean {
  return CONTROL_CHAR_RE.test(raw)
}

function containsRetiredPath(raw: string): boolean {
  const lower = raw.toLowerCase()
  if (RETIRED_PATH_FRAGMENTS.some((fragment) => lower.includes(fragment))) return true
  return RETIRED_PATH_SEGMENTS.some((segment) => lower.endsWith(segment) || lower.includes(`${segment}/`))
}

function isSafeUrlFragment(raw: string): boolean {
  if (!raw || hasDisallowedControl(raw) || containsWorkspaceSecretMarker(raw)) return false
  return !SAFE_URL_FORBIDDEN_RE.test(raw)
}

function isValidReleaseVersion(version: string): boolean {
  const match = SEMVER_RE.exec(version)
  if (!match) return false
  const major = Number(match[1])
  const minor = Number(match[2])
  const patch = Number(match[3])
  if (major === 0 && minor === 0 && patch === 0) return false
  const pre = match[4]
  if (pre) {
    for (const part of pre.split('.')) {
      if (!part) return false
      if (/^[0-9]+$/.test(part) && part.length > 1 && part.startsWith('0')) return false
    }
  }
  return true
}

function normalizeReleaseBaseUrl(raw: string): string | null {
  if (!raw || raw.endsWith('/') || !isSafeUrlFragment(raw) || containsRetiredPath(raw)) {
    return null
  }
  try {
    const parsed = new URL(raw)
    const scheme = parsed.protocol.slice(0, -1).toLowerCase()
    if (scheme !== 'https' && scheme !== 'http') return null
    if (parsed.username || parsed.password || parsed.search || parsed.hash) return null
    const strictOrigin = normalizeStrictConnectOrigin(`${scheme}://${parsed.host}`)
    if (!strictOrigin) return null
    const cleanPath = parsed.pathname === '/' ? '' : parsed.pathname
    if (
      cleanPath.includes('//')
      || cleanPath.includes('/./')
      || cleanPath.includes('/../')
      || cleanPath.endsWith('/.')
    ) {
      return null
    }
    const normalized = `${strictOrigin}${cleanPath}`
    return normalized === raw ? normalized : null
  } catch {
    return null
  }
}

function splitReleaseScriptUrl(
  scriptUrl: string,
  scriptExt: '.sh' | '.ps1',
): { baseUrl: string; version: string } | null {
  if (!isSafeUrlFragment(scriptUrl) || containsRetiredPath(scriptUrl)) return null
  const slash = scriptUrl.lastIndexOf('/')
  if (slash <= 0) return null
  const rawBase = scriptUrl.slice(0, slash)
  const fileName = scriptUrl.slice(slash + 1)
  if (!fileName.startsWith('install-') || !fileName.endsWith(scriptExt)) return null
  const version = fileName.slice('install-'.length, fileName.length - scriptExt.length)
  if (!version || !isValidReleaseVersion(version)) return null
  const baseUrl = normalizeReleaseBaseUrl(rawBase)
  if (!baseUrl) return null
  if (`${baseUrl}/install-${version}${scriptExt}` !== scriptUrl) return null
  return { baseUrl, version }
}

function posixSingleQuote(value: string): string {
  return `'${value.replaceAll('\'', '\'\\\'\'')}'`
}

function unquotePosixPrefix(raw: string): { value: string; rest: string } | null {
  if (raw.length < 2 || raw[0] !== '\'') return null
  let out = ''
  for (let i = 1; i < raw.length;) {
    if (raw[i] === '\'') {
      if (raw.startsWith('\'\\\'\'', i)) {
        out += '\''
        i += 4
        continue
      }
      return { value: out, rest: raw.slice(i + 1) }
    }
    out += raw[i]
    i += 1
  }
  return null
}

function encodeBase64Utf8(value: string): string {
  const bytes = utf8Encoder.encode(value)
  let binary = ''
  for (const byte of bytes) {
    binary += String.fromCharCode(byte)
  }
  return btoa(binary)
}

function decodeStrictBase64Utf8(encoded: string): string | null {
  if (!encoded || !STRICT_BASE64_RE.test(encoded)) return null
  try {
    const binary = atob(encoded)
    const bytes = new Uint8Array(binary.length)
    for (let i = 0; i < binary.length; i += 1) {
      bytes[i] = binary.charCodeAt(i)
    }
    const decoded = strictUtf8Decoder.decode(bytes)
    return encodeBase64Utf8(decoded) === encoded ? decoded : null
  } catch {
    return null
  }
}

function parseScopeTail(rest: string, scopeToken: string, expectTenant: boolean): boolean {
  if (expectTenant) {
    return rest === scopeToken
  }
  return rest === ''
}

function verifyCanonicalPosix(
  command: string,
  origin: string,
  workdir: string,
  tenantScope: boolean,
  target: ConnectIntent['installTarget'],
): VerifiedInstallCommand | null {
  if (!command.startsWith(POSIX_HEAD) || !command.endsWith(POSIX_SUFFIX)) return null
  const body = command.slice(POSIX_HEAD.length, command.length - POSIX_SUFFIX.length)

  const sepIdx = body.indexOf(POSIX_URL_SEP)
  if (sepIdx < 0) return null
  const proto = body.slice(0, sepIdx)
  if (proto !== PROTO_HTTPS && proto !== PROTO_HTTP) return null
  let rest = body.slice(sepIdx + POSIX_URL_SEP.length)

  const hashMidIdx = rest.indexOf(POSIX_HASH_MID)
  if (hashMidIdx < 0) return null
  const scriptUrl = rest.slice(0, hashMidIdx)
  rest = rest.slice(hashMidIdx + POSIX_HASH_MID.length)

  const parsedUrl = splitReleaseScriptUrl(scriptUrl, '.sh')
  if (!parsedUrl) return null
  if (parsedUrl.baseUrl.startsWith('http://') !== (proto === PROTO_HTTP)) return null

  const execMidIdx = rest.indexOf(POSIX_EXEC_MID)
  if (execMidIdx < 0) return null
  const sha = rest.slice(0, execMidIdx)
  if (!SHA256_LOWER_HEX_RE.test(sha)) return null
  if (target && (target.posixScriptSha !== sha || target.version !== parsedUrl.version || target.baseUrl !== parsedUrl.baseUrl)) return null
  rest = rest.slice(execMidIdx + POSIX_EXEC_MID.length)

  const originParsed = unquotePosixPrefix(rest)
  if (!originParsed || originParsed.value !== origin) return null
  rest = originParsed.rest

  let parsedWorkdir = ''
  if (rest.startsWith(' --workdir ')) {
    const workdirParsed = unquotePosixPrefix(rest.slice(' --workdir '.length))
    if (!workdirParsed || !workdirParsed.value || workdirParsed.value !== workdirParsed.value.trim()) return null
    parsedWorkdir = workdirParsed.value
    rest = workdirParsed.rest
  }
  if (parsedWorkdir !== workdir) return null
  if (!parseScopeTail(rest, POSIX_SCOPE, tenantScope)) return null

  let rebuilt = `${POSIX_HEAD}${proto}${POSIX_URL_SEP}${scriptUrl}${POSIX_HASH_MID}${sha}${POSIX_EXEC_MID}${posixSingleQuote(origin)}`
  if (workdir) {
    rebuilt += ` --workdir ${posixSingleQuote(workdir)}`
  }
  if (tenantScope) {
    rebuilt += POSIX_SCOPE
  }
  rebuilt += POSIX_SUFFIX
  if (rebuilt !== command) return null

  return {
    platform: 'posix',
    version: parsedUrl.version,
    command,
    supportsSetupPipe: true,
  }
}

function verifyCanonicalPowerShell(
  command: string,
  origin: string,
  workdir: string,
  tenantScope: boolean,
  target: ConnectIntent['installTarget'],
): VerifiedInstallCommand | null {
  if (!command.startsWith(PS_HEAD) || !command.endsWith(PS_SUFFIX)) return null
  const body = command.slice(PS_HEAD.length, command.length - PS_SUFFIX.length)

  const hashMidIdx = body.indexOf(PS_HASH_MID)
  if (hashMidIdx < 0) return null
  const scriptUrl = body.slice(0, hashMidIdx)
  let rest = body.slice(hashMidIdx + PS_HASH_MID.length)

  const parsedUrl = splitReleaseScriptUrl(scriptUrl, '.ps1')
  if (!parsedUrl) return null

  const execMidIdx = rest.indexOf(PS_EXEC_MID)
  if (execMidIdx < 0) return null
  const sha = rest.slice(0, execMidIdx)
  if (!SHA256_LOWER_HEX_RE.test(sha)) return null
  if (target && (target.windowsScriptSha !== sha || target.version !== parsedUrl.version || target.baseUrl !== parsedUrl.baseUrl)) return null
  rest = rest.slice(execMidIdx + PS_EXEC_MID.length)

  const quotedOrigin = `'${origin}'`
  if (!rest.startsWith(quotedOrigin)) return null
  rest = rest.slice(quotedOrigin.length)

  let parsedWorkdir = ''
  if (rest.startsWith(PS_WORKDIR_HEAD)) {
    const afterHead = rest.slice(PS_WORKDIR_HEAD.length)
    const tailIdx = afterHead.indexOf(PS_WORKDIR_TAIL)
    if (tailIdx <= 0) return null
    const encoded = afterHead.slice(0, tailIdx)
    const decoded = decodeStrictBase64Utf8(encoded)
    if (!decoded || decoded !== decoded.trim()) return null
    parsedWorkdir = decoded
    rest = afterHead.slice(tailIdx + PS_WORKDIR_TAIL.length)
  }
  if (parsedWorkdir !== workdir) return null
  if (!parseScopeTail(rest, PS_SCOPE, tenantScope)) return null

  let rebuilt = `${PS_HEAD}${scriptUrl}${PS_HASH_MID}${sha}${PS_EXEC_MID}'${origin}'`
  if (workdir) {
    rebuilt += `${PS_WORKDIR_HEAD}${encodeBase64Utf8(workdir)}${PS_WORKDIR_TAIL}`
  }
  if (tenantScope) {
    rebuilt += PS_SCOPE
  }
  rebuilt += PS_SUFFIX
  if (rebuilt !== command) return null

  // Current PowerShell installers do not forward pipeline input to memoh.exe setup;
  // keep Windows on explicit two-step setup until a verified pipeline-forwarding release exists.
  return {
    platform: 'powershell',
    version: parsedUrl.version,
    command,
    supportsSetupPipe: false,
  }
}

/**
 * Verifies that a server-provided secret-free install command matches the canonical native installer
 * format and exact user intent (platform, origin, workdir, and ownership scope).
 */
export function verifyInstallCommand(command: string, intent: ConnectIntent): VerifiedInstallCommand | null {
  if (!command || hasDisallowedControl(command) || containsWorkspaceSecretMarker(command)) {
    return null
  }
  const strictOrigin = normalizeStrictConnectOrigin(intent.serverOrigin)
  if (!strictOrigin || strictOrigin !== intent.serverOrigin) return null

  const workdirCheck = validateOptionalWorkdir(intent.workdir)
  if (workdirCheck.invalid) return null

  const tenantScope = intent.ownerScope === 'tenant'
  if (intent.platform === 'powershell') {
    return verifyCanonicalPowerShell(command, strictOrigin, workdirCheck.value, tenantScope, intent.installTarget)
  }
  return verifyCanonicalPosix(command, strictOrigin, workdirCheck.value, tenantScope, intent.installTarget)
}

/**
 * Verifies the exact wire shape of a portal-only enrollment token (`mc_penr_<env>_<payload>`).
 * Rejects PATs, tenant keys, machine credentials, whitespace, control characters, and shell metacharacters.
 */
export function isEnrollmentCode(value: string): boolean {
  if (!value || utf8Encoder.encode(value).length > MAX_ENROLLMENT_CODE_BYTES) return false
  if (!value.startsWith(ENROLLMENT_PREFIX)) return false
  const lastUnderscore = value.lastIndexOf('_')
  if (lastUnderscore <= ENROLLMENT_PREFIX.length) return false
  const env = value.slice(ENROLLMENT_PREFIX.length, lastUnderscore)
  const payload = value.slice(lastUnderscore + 1)
  if (!ENROLLMENT_ENV_RE.test(env) || env.endsWith('_') || env.includes('__')) return false
  return ENROLLMENT_PAYLOAD_RE.test(payload)
}

/**
 * Composes a single-line POSIX setup command that pipes the single-use enrollment code via shell built-in
 * `printf` into the verified `install-<version>.sh` execution node after SHA-256 verification.
 * Intended strictly for ephemeral in-memory clipboard delivery on explicit user action.
 */
export function buildPrivateSetupCommand(verified: VerifiedInstallCommand, token: string): string | null {
  if (!verified.supportsSetupPipe || verified.platform !== 'posix') return null
  if (!isEnrollmentCode(token)) return null
  if (!verified.command.endsWith(POSIX_SUFFIX)) return null

  const anchorIdx = verified.command.indexOf(POSIX_EXEC_ANCHOR)
  if (anchorIdx < 0 || verified.command.indexOf(POSIX_EXEC_ANCHOR, anchorIdx + 1) !== -1) {
    return null
  }
  const prefix = verified.command.slice(0, anchorIdx)
  const execCommand = verified.command.slice(anchorIdx + 2, verified.command.length - POSIX_SUFFIX.length)
  if (!execCommand.startsWith('sh "$d/install.sh" --server ')) return null

  return `${prefix}; case "$(LC_ALL=C \\type printf 2>/dev/null)" in *builtin*) \\printf '%s\\n' '${token}' | ${execCommand};; *) echo 'built-in printf is required' >&2; exit 1;; esac${POSIX_SUFFIX}`
}
