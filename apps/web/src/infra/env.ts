export interface WebEnv {
  readonly mode: string
  readonly appVersion?: string
  readonly sentryDsn?: string
  readonly runtimeNpxPackage: string
  readonly webhookPublicBaseUrl?: string
  readonly apiPublicUrl?: string
  readonly apiUrl?: string
  readonly platformApiUrl?: string
  readonly publicOrigin?: string
  readonly wsAuthMode?: string
}

function readOptionalEnv(raw: unknown): string | undefined {
  if (typeof raw !== 'string') return undefined
  const trimmed = raw.trim()
  return trimmed.length > 0 ? trimmed : undefined
}

function readEdition(raw: unknown): 'cloud' | 'oss' {
  return readOptionalEnv(raw)?.toLowerCase() === 'oss' ? 'oss' : 'cloud'
}

export function getWebEnv(source: Record<string, unknown> = import.meta.env): WebEnv {
  const edition = readEdition(source.VITE_EDITION)
  const defaultRuntimeNpxPackage = edition === 'oss' ? '@memohai/runtime' : '@memohai/cloud-runtime'
  return {
    mode: readOptionalEnv(source.MODE) ?? 'development',
    appVersion: readOptionalEnv(source.VITE_APP_VERSION),
    sentryDsn: readOptionalEnv(source.VITE_SENTRY_DSN),
    runtimeNpxPackage: readOptionalEnv(source.VITE_RUNTIME_NPX_PACKAGE) ?? defaultRuntimeNpxPackage,
    webhookPublicBaseUrl: readOptionalEnv(source.VITE_WEBHOOK_PUBLIC_BASE_URL),
    apiPublicUrl: readOptionalEnv(source.VITE_API_PUBLIC_URL),
    apiUrl: readOptionalEnv(source.VITE_API_URL),
    platformApiUrl: readOptionalEnv(source.VITE_PLATFORM_API_URL),
    publicOrigin: readOptionalEnv(source.VITE_PUBLIC_ORIGIN),
    wsAuthMode: readOptionalEnv(source.VITE_WS_AUTH_MODE),
  }
}

export const webEnv: WebEnv = getWebEnv()
