import { webEnv } from '@/infra/env'

export interface RuntimeCommandCredential {
  key?: string
  team_id?: string
}

export const defaultRuntimeNpmPackage = '@memohai/runtime'

export function runtimeCliBin(npmPackage: string = defaultRuntimeNpmPackage): string {
  const match = /^@memohai\/(.+)$/.exec(npmPackage.trim())
  return match?.[1] ? `memoh-${match[1]}` : 'memoh-runtime'
}

export type RuntimeConnectMode = 'connect' | 'replace'

export type RuntimeHostPlatform = 'windows' | 'macos' | 'linux'

export function detectRuntimeHostPlatform(userAgent?: string): RuntimeHostPlatform {
  const ua = (
    userAgent
    ?? (typeof navigator !== 'undefined' ? navigator.userAgent : '')
  ).toLowerCase()
  if (ua.includes('win')) return 'windows'
  if (ua.includes('linux') && !ua.includes('android')) return 'linux'
  return 'macos'
}

export function resolveRuntimeNpmPackage(): string {
  return webEnv.runtimeNpxPackage
}

export function buildRuntimeConnectCommand(
  serverUrl: string,
  credential: RuntimeCommandCredential | null | undefined,
  npmPackage: string = defaultRuntimeNpmPackage,
  mode: RuntimeConnectMode = 'connect',
  platform: RuntimeHostPlatform = 'macos',
): string {
  const key = credential?.key?.trim()
  if (!key) return ''

  const bin = runtimeCliBin(npmPackage)
  const enrollArgs = [bin, 'enroll', '--server', serverUrl, '--key', key]
  const teamId = credential?.team_id?.trim()
  if (teamId) {
    enrollArgs.push('--team-id', teamId)
  }
  if (isInsecureLocalhost(serverUrl)) {
    enrollArgs.push('--insecure-localhost')
  }
  if (mode === 'replace') enrollArgs.push('--replace')

  const chain = [
    `npm install -g ${npmPackage}@latest`,
    enrollArgs.join(' '),
    `${bin} service install`,
    `${bin} service start`,
  ].join(' && ')

  return platform === 'windows' ? `cmd /c "${chain}"` : chain
}

function isInsecureLocalhost(serverUrl: string): boolean {
  try {
    const url = new URL(serverUrl)
    const hostname = url.hostname.replace(/^\[|\]$/g, '')
    return url.protocol === 'http:' && ['localhost', '127.0.0.1', '::1'].includes(hostname)
  } catch {
    return false
  }
}
