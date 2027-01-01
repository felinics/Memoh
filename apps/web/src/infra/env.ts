export interface WebEnv {
  readonly mode: string
  readonly appVersion?: string
  readonly sentryDsn?: string
  readonly publicOrigin?: string
}

function readOptionalEnv(raw: unknown): string | undefined {
  if (typeof raw !== 'string') return undefined
  const trimmed = raw.trim()
  return trimmed.length > 0 ? trimmed : undefined
}

export function getWebEnv(source: Record<string, unknown> = import.meta.env): WebEnv {
  return {
    mode: readOptionalEnv(source.MODE) ?? 'development',
    appVersion: readOptionalEnv(source.VITE_APP_VERSION),
    sentryDsn: readOptionalEnv(source.VITE_SENTRY_DSN),
    publicOrigin: readOptionalEnv(source.VITE_PUBLIC_ORIGIN),
  }
}
