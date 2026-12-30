import { Component, type ErrorInfo, type ReactNode } from 'react'
import { handlePotentialChunkError } from './chunk-recovery'
import { getWebEnv } from './env'

type SentryModule = typeof import('@sentry/react')

let sentryInitialized = false
let sentryModule: SentryModule | null = null
let sentryLoadPromise: Promise<SentryModule | null> | null = null

export interface InitSentryOptions {
  dsn?: string
  environment?: string
  release?: string
}

export function initSentry(options: InitSentryOptions = {}): boolean {
  if (sentryInitialized) return true

  const env = getWebEnv()
  const dsn = (options.dsn ?? env.sentryDsn ?? '').trim()
  if (!dsn) return false

  sentryInitialized = true
  const environment = options.environment ?? env.mode
  const release = options.release ?? env.appVersion

  sentryLoadPromise = import('@sentry/react')
    .then((mod) => {
      mod.init({ dsn, environment, release })
      sentryModule = mod
      return mod
    })
    .catch(() => null)

  return true
}

export function isSentryEnabled(): boolean {
  return sentryInitialized
}

export function captureException(error: unknown, context?: Record<string, unknown>): void {
  if (!sentryInitialized) return
  if (sentryModule) {
    sentryModule.captureException(error, context ? { extra: context } : undefined)
    return
  }
  if (sentryLoadPromise) {
    void sentryLoadPromise.then((mod) => {
      mod?.captureException(error, context ? { extra: context } : undefined)
    })
  }
}

export interface SentryErrorBoundaryProps {
  fallback?: ReactNode | ((errorData: { error: unknown; resetError: () => void }) => ReactNode)
  children?: ReactNode
}

interface SentryErrorBoundaryState {
  hasError: boolean
  error: unknown
}

export class SentryErrorBoundary extends Component<
  SentryErrorBoundaryProps,
  SentryErrorBoundaryState
> {
  override state: SentryErrorBoundaryState = { hasError: false, error: null }

  static getDerivedStateFromError(error: unknown): SentryErrorBoundaryState {
    return { hasError: true, error }
  }

  override componentDidCatch(error: Error, info: ErrorInfo): void {
    if (handlePotentialChunkError(error, { showBootFailureOnRepeat: true })) {
      return
    }
    captureException(error, { componentStack: info.componentStack })
  }

  private resetError = () => {
    this.setState({ hasError: false, error: null })
  }

  override render(): ReactNode {
    if (this.state.hasError) {
      const { fallback } = this.props
      if (typeof fallback === 'function') {
        return fallback({ error: this.state.error, resetError: this.resetError })
      }
      return fallback ?? null
    }
    return this.props.children ?? null
  }
}
