import { createLazyErrorTracker } from '@memoh/api-sdk'
import { Component, type ErrorInfo, type ReactNode } from 'react'
import { handlePotentialChunkError } from './chunk-recovery'
import { getWebEnv } from './env'

export const WORKSPACE_SECRET_MARKER_RE = /mc_(?:enr|wk|pat|tk)_/

export const WORKSPACE_SECRET_TOKEN_REDACTOR = /(?<=\bmc_(?:enr|wk|pat|tk)_)[^\s"'<>]+/g

export const WEB_PATH_REDACTORS: readonly RegExp[] = Object.freeze([
  /(?<=\/teams\/invites\/)[^/?#\s"'<>]+/g,
  /(?<=\bmc_(?:ecc|mlk)_)[^\s"'<>]+/g,
  WORKSPACE_SECRET_TOKEN_REDACTOR,
  /(?<=[?&](?:invite_token|token|user_code)=)[^&#\s"'<>]+/gi,
])

export function containsWorkspaceSecretMarker(raw: string): boolean {
  return WORKSPACE_SECRET_MARKER_RE.test(raw)
}

export function redactWorkspaceSecrets(raw: string): string {
  return raw.replace(WORKSPACE_SECRET_TOKEN_REDACTOR, '[REDACTED]')
}

// Use the SDK's consent-neutral, lazy browser tracker. Authentication links can
// reach the browser before the router has had a chance to scrub their credentials.
const tracking = createLazyErrorTracker(() => import('@memoh/api-sdk/error-tracking'), {
  app: 'web',
  pathRedactors: WEB_PATH_REDACTORS,
  loadReplay: () => import('@memoh/api-sdk/error-tracking-replay'),
})
let sentryInitialized = false

export const webErrorTracker = tracking.tracker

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

  void tracking.init({ errorTracking: { dsn, environment, release } }).catch(() => {
    sentryInitialized = false
  })

  return true
}

export function isSentryEnabled(): boolean {
  return sentryInitialized
}

export function captureException(error: unknown, context?: Record<string, unknown>): void {
  if (!sentryInitialized) return
  tracking.tracker.captureException(error, context ? { extra: context } : undefined)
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
