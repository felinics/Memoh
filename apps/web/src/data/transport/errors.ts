import { extractApiError } from '@memoh/api-sdk'

export interface ErrorCorrelation {
  requestId?: string
  traceId?: string
}

export class UserFacingError extends Error {
  constructor(message: string, options?: ErrorOptions) {
    super(message, options)
    this.name = 'UserFacingError'
  }
}

export class PlatformApiError extends Error {
  readonly status: number
  readonly reason?: string

  constructor(status: number, message: string, options: { reason?: string } = {}) {
    super(message)
    this.name = 'PlatformApiError'
    this.status = status
    this.reason = options.reason
  }
}

export function isPlatformApiErrorReason(error: unknown, reason: string): boolean {
  return error instanceof PlatformApiError && error.reason === reason
}

export function apiErrorStatus(error: unknown): number | undefined {
  return error instanceof PlatformApiError ? error.status : extractApiError(error)?.status
}

export function apiErrorCorrelation(error: unknown): ErrorCorrelation {
  const api = extractApiError(error)
  return { requestId: api?.requestId ?? undefined, traceId: api?.traceId ?? undefined }
}

export function hasApiErrorCorrelation(error: unknown): boolean {
  const { requestId, traceId } = apiErrorCorrelation(error)
  return Boolean(requestId || traceId)
}
