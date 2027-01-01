import { extractApiError, parseApiError, type ApiError } from '@memoh/api-sdk'
import { toast, type ExternalToast } from 'sonner'
import {
  apiErrorCorrelation,
  apiErrorStatus,
  PlatformApiError,
  UserFacingError,
  type ErrorCorrelation,
} from '@/data'
import { getMessages, type Messages } from '@/infra/i18n'
import { containsWorkspaceSecretMarker } from '@/infra/sentry'
import { lookupErrorKindMessage, lookupErrorMessage } from '@/shared/i18n/error-messages'

const COMPACT_ID_MAX_LENGTH = 14
const COMPACT_ID_PREFIX_LENGTH = 13

export interface LocalizedApiError extends ErrorCorrelation {
  message: string
  status?: number
  canceled: boolean
  correlationText?: string
}

export interface FormatLocalizedApiErrorOptions {
  prefixFallback?: boolean
  m?: Messages
}

export function formatErrorCorrelationText(
  correlation: ErrorCorrelation,
  m: Messages = getMessages(),
): string | undefined {
  const parts: string[] = []
  if (correlation.requestId) parts.push(`${m.common_requestId()}: ${correlation.requestId}`)
  if (correlation.traceId) parts.push(`${m.common_traceId()}: ${correlation.traceId}`)
  return parts.length > 0 ? parts.join(', ') : undefined
}

function formatCompactCorrelationDisplay(
  correlation: ErrorCorrelation,
  m: Messages,
): string | undefined {
  const requestId = correlation.requestId?.trim()
  const traceId = correlation.traceId?.trim()
  const id = requestId || traceId
  if (!id) return undefined
  const label = requestId ? m.common_requestId() : m.common_traceId()
  const displayId = id.length > COMPACT_ID_MAX_LENGTH
    ? `${id.slice(0, COMPACT_ID_PREFIX_LENGTH)}…`
    : id
  return `${label}: ${displayId}`
}

// Anything else, such as a local `new Error()`, says nothing about the server.
function requestError(error: unknown): ApiError | null {
  const known = extractApiError(error)
  if (known) return known
  const failedRequest = error instanceof TypeError
    || error instanceof PlatformApiError
    || (error instanceof Error && error.name === 'AbortError')
  return failedRequest ? parseApiError(error) : null
}

export function formatLocalizedApiError(
  error: unknown,
  fallback?: string,
  options: FormatLocalizedApiErrorOptions = {},
): LocalizedApiError {
  const m = options.m ?? getMessages()
  const defaultFallback = fallback ?? m.common_requestFailed()
  const userFacing = error instanceof UserFacingError
  const api = userFacing ? null : requestError(error)
  const status = apiErrorStatus(error)
  if (api?.kind === 'canceled') return { message: '', status, canceled: true }

  const specific = userFacing
    ? error.message.trim()
    : api ? lookupErrorMessage(api.code, m, api) ?? lookupErrorKindMessage(api, m) : undefined
  const message = !specific || specific === defaultFallback || containsWorkspaceSecretMarker(specific)
    ? defaultFallback
    : options.prefixFallback ? `${defaultFallback}: ${specific}` : specific

  const correlation = apiErrorCorrelation(error)
  const correlationText = formatErrorCorrelationText(correlation, m)
  return {
    ...correlation,
    message,
    status,
    canceled: false,
    ...(correlationText ? { correlationText } : {}),
  }
}

function copyTextToClipboard(text: string, m: Messages): void {
  if (typeof navigator !== 'undefined' && navigator.clipboard?.writeText) {
    void navigator.clipboard.writeText(text).then(
      () => {
        toast.success(m.common_copied(), { duration: 2000 })
      },
      () => {
        toast.error(m.common_copyFailed(), { duration: 2000 })
      },
    )
  }
}

export function buildApiErrorToastOptions(
  view: LocalizedApiError,
  m: Messages = getMessages(),
): ExternalToast {
  const text = view.correlationText
  if (!text) return {}
  return {
    description: formatCompactCorrelationDisplay(view, m) ?? text,
    descriptionClassName: 'memoh-toast__correlation',
    action: {
      label: m.common_copy(),
      onClick: () => copyTextToClipboard(text, m),
    },
  }
}

export function toastApiError(
  error: unknown,
  fallback?: string,
  options: FormatLocalizedApiErrorOptions = {},
): LocalizedApiError {
  const view = formatLocalizedApiError(error, fallback, options)
  if (view.canceled || !view.message) {
    return view
  }

  toast.error(view.message, buildApiErrorToastOptions(view, options.m))
  return view
}
