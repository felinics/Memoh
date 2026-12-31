import { extractApiError } from '@memoh/api-sdk'
import { containsWorkspaceSecretMarker } from '@/infra/sentry'

/**
 * Unified API error decoder for Memoh 1.5 (Data Plane + Control Plane).
 *
 * Mirrors 1.0 `utils/api-error.ts`:
 * - Decodes Kratos `{ code: <http>, reason, message, metadata }` and RFC 9457
 *   `{ code: UPPER_SNAKE, status, detail, args, fault, request_id, trace_id }`.
 * - Decodes Memoh data-plane lowercase codes (`bot.name_taken`, etc.).
 * - Intercepts gateway HTML error pages (e.g. nginx/Cloudflare 502/503/504) so
 *   raw HTML is never surfaced to users.
 * - Extracts `X-Request-ID` / `X-Trace-ID` into `ErrorCorrelation`.
 */

export interface ResolveApiErrorMessageOptions {
  prefixFallback?: boolean
}

type ErrorRecord = Record<string, unknown>

export type ApiErrorFault = 'client' | 'server' | 'dependency' | 'canceled'

export interface ErrorCorrelation {
  requestId?: string
  traceId?: string
}

export interface MemohError extends ErrorCorrelation {
  code: string
  args: Record<string, unknown>
  message?: string
  status?: number
  fault?: ApiErrorFault
}

export interface PlatformError extends ErrorCorrelation {
  reason: string
  subkey?: string
  args: Record<string, unknown>
  message?: string
  status?: number
  fault?: ApiErrorFault
}

export interface ApiErrorView extends ErrorCorrelation {
  message: string
  code?: string
  reason?: string
  subkey?: string
  args?: Record<string, unknown>
  status?: number
}

export class UserFacingError extends Error {
  constructor(message: string, options?: ErrorOptions) {
    super(message, options)
    this.name = 'UserFacingError'
  }
}

export interface PlatformApiErrorOptions extends ErrorCorrelation {
  reason?: string
  subkey?: string
  args?: Record<string, unknown>
  body?: unknown
}

export class PlatformApiError extends Error implements ErrorCorrelation {
  readonly status: number
  readonly reason?: string
  readonly subkey?: string
  readonly args: Record<string, unknown>
  readonly body?: unknown
  requestId?: string
  traceId?: string

  constructor(status: number, message: string, options: PlatformApiErrorOptions = {}) {
    super(message)
    this.name = 'PlatformApiError'
    this.status = status
    this.reason = options.reason
    this.subkey = options.subkey
    this.args = options.args ?? {}
    this.body = options.body
    this.requestId = options.requestId
    this.traceId = options.traceId
  }
}

export function isPlatformApiErrorReason(error: unknown, reason: string): boolean {
  return error instanceof PlatformApiError && error.reason === reason
}

export const REASON_SUBKEY_ARG: Readonly<Record<string, string>> = {
  PAYMENT_DECLINED: 'decline_reason',
  PAYMENT_PROVIDER_NOT_ALLOWED: 'constraint',
  SUBSCRIPTION_REWARD_WALLET_UNAVAILABLE: 'cause',
  SUBSCRIPTION_INVALID_ARGUMENT: 'reason',
}

const API_ERROR_FAULTS: readonly ApiErrorFault[] = ['client', 'server', 'dependency', 'canceled']
const PLATFORM_ERROR_CODE = /^[A-Z][A-Z0-9_]*$/
const CORRELATION_KEYS = new Set(['fault', 'request_id', 'trace_id'])
const TRANSIENT_IDEMPOTENCY_STATUSES = new Set([408, 429])

const HTML_SIGNATURE = /^\s*(?:<!doctype\s+html\b|<html\b|<head\b|<body\b|<title\b)/i

const DEFAULT_STATUS_MESSAGES: Record<number, string> = {
  400: 'Invalid request',
  401: 'Authentication required',
  403: 'Permission denied',
  404: 'Resource not found',
  405: 'Method not allowed',
  408: 'Request timed out',
  409: 'Request conflict',
  413: 'Payload too large',
  415: 'Unsupported media type',
  422: 'Validation failed',
  426: 'Upgrade required',
  429: 'Too many requests, please retry later',
  502: 'Service temporarily unavailable (502 Bad Gateway)',
  503: 'Service temporarily unavailable (503)',
  504: 'Gateway timeout (504)',
}

function asRecord(value: unknown): ErrorRecord | null {
  if (!value || typeof value !== 'object') return null
  return value as ErrorRecord
}

function trimmedString(value: unknown): string {
  return typeof value === 'string' ? value.trim() : ''
}

export function isHtmlErrorPayload(value: unknown): boolean {
  if (typeof value !== 'string') return false
  return HTML_SIGNATURE.test(value)
}

function collectErrorRecords(
  error: unknown,
  out: ErrorRecord[] = [],
  seen = new Set<unknown>(),
): ErrorRecord[] {
  const record = asRecord(error)
  if (!record || seen.has(record)) return out
  seen.add(record)
  out.push(record)

  for (const key of ['body', 'data', 'error', 'detail', 'response', 'feedback', 'metadata', 'cause', 'message']) {
    collectErrorRecords(record[key], out, seen)
  }

  return out
}

function platformCode(value: unknown): string {
  const code = trimmedString(value)
  return PLATFORM_ERROR_CODE.test(code) ? code : ''
}

function memohCodeOf(record: ErrorRecord): string {
  const code = trimmedString(record.code) || trimmedString(record.error_code)
  return code && !PLATFORM_ERROR_CODE.test(code) ? code : ''
}

function isKratosBody(record: ErrorRecord): boolean {
  return typeof record.code === 'number' && typeof record.reason === 'string'
}

function faultValue(value: unknown): ApiErrorFault | undefined {
  return typeof value === 'string' && (API_ERROR_FAULTS as readonly string[]).includes(value)
    ? (value as ApiErrorFault)
    : undefined
}

function readFault(record: ErrorRecord): ApiErrorFault | undefined {
  return faultValue(record.fault)
    ?? (isKratosBody(record) ? faultValue(asRecord(record.metadata)?.fault) : undefined)
}

function readStatus(record: ErrorRecord): number | undefined {
  if (typeof record.status === 'number') return record.status
  if (isKratosBody(record)) return record.code as number
  return undefined
}

function normalizeSubkeyToken(value: unknown): string {
  if (typeof value !== 'string' && typeof value !== 'number') return ''
  return String(value)
    .trim()
    .toUpperCase()
    .replace(/[^A-Z0-9]+/g, '_')
    .replace(/^_+|_+$/g, '')
}

function hasPresentArg(value: unknown): boolean {
  if (typeof value === 'number') return Number.isFinite(value)
  if (typeof value === 'string') return value.trim().length > 0
  return false
}

export function resolvePlatformErrorSubkey(
  reason: string,
  args: Record<string, unknown>,
): string | undefined {
  if (reason === 'PROMOTION_CODE_MIN_SUBTOTAL_NOT_MET') {
    return hasPresentArg(args.min_amount) ? 'WITH_AMOUNT' : undefined
  }
  const subkeyArg = REASON_SUBKEY_ARG[reason]
  if (!subkeyArg) return undefined
  const token = normalizeSubkeyToken(args[subkeyArg])
  return token || undefined
}

function platformErrorOf(record: ErrorRecord): PlatformError | null {
  if (typeof record.code === 'string') {
    const reason = platformCode(record.code)
    if (!reason) return null
    const args = asRecord(record.args) ?? {}
    const subkey = resolvePlatformErrorSubkey(reason, args)
    return {
      reason,
      ...(subkey ? { subkey } : {}),
      args,
      message: trimmedString(record.detail) || undefined,
      requestId: trimmedString(record.request_id) || undefined,
      traceId: trimmedString(record.trace_id) || undefined,
      status: readStatus(record),
      fault: readFault(record),
    }
  }

  const reason = platformCode(record.reason)
  if (!reason) return null
  const metadata = asRecord(record.metadata) ?? {}
  const args = Object.fromEntries(Object.entries(metadata).filter(([key]) => !CORRELATION_KEYS.has(key)))
  const subkey = resolvePlatformErrorSubkey(reason, args)
  return {
    reason,
    ...(subkey ? { subkey } : {}),
    args,
    message: trimmedString(record.message) || undefined,
    requestId: trimmedString(metadata.request_id) || undefined,
    traceId: trimmedString(metadata.trace_id) || undefined,
    status: readStatus(record),
    fault: readFault(record),
  }
}

export function parsePlatformError(error: unknown): PlatformError | null {
  const records = collectErrorRecords(error)
  for (const record of records) {
    if (record instanceof Error) continue
    const parsed = platformErrorOf(record)
    if (parsed) return parsed
  }
  for (const record of records) {
    const parsed = platformErrorOf(record)
    if (parsed) return parsed
  }
  return null
}

export function apiErrorReason(error: unknown): string | undefined {
  return parsePlatformError(error)?.reason
}

export function apiErrorCorrelation(error: unknown): ErrorCorrelation {
  const records = collectErrorRecords(error)
  const readKey = (record: ErrorRecord, keys: string[]): string | undefined => {
    for (const key of keys) {
      const candidate = record[key]
      if (typeof candidate === 'string' && candidate.trim()) return candidate.trim()
    }
    return undefined
  }

  for (const record of records) {
    const requestId = readKey(record, ['request_id', 'requestId'])
    const traceId = readKey(record, ['trace_id', 'traceId'])
    if (requestId || traceId) return { requestId, traceId }
  }

  for (const record of records) {
    if (!(record.headers instanceof Headers)) continue
    const requestId = record.headers.get('X-Request-ID')?.trim() || undefined
    const traceId = record.headers.get('X-Trace-ID')?.trim() || undefined
    if (requestId || traceId) return { requestId, traceId }
  }

  return { requestId: undefined, traceId: undefined }
}

export function hasApiErrorCorrelation(error: unknown): boolean {
  const { requestId, traceId } = apiErrorCorrelation(error)
  return Boolean(requestId || traceId)
}

function pickErrorDetail(error: unknown): string {
  if (typeof error === 'string') {
    const trimmed = error.trim()
    if (trimmed && !isHtmlErrorPayload(trimmed)) return trimmed
    return ''
  }

  for (const record of collectErrorRecords(error)) {
    for (const key of ['detail', 'message', 'error']) {
      const value = record[key]
      if (typeof value === 'string') {
        const trimmed = value.trim()
        if (trimmed && !isHtmlErrorPayload(trimmed)) return trimmed
      }
    }
  }

  return ''
}

export function parseMemohError(error: unknown): MemohError | null {
  for (const record of collectErrorRecords(error)) {
    const code = memohCodeOf(record)
    if (!code) continue
    return {
      code,
      args: asRecord(record.args) ?? {},
      message: pickErrorDetail(record) || undefined,
      ...apiErrorCorrelation(error),
      status: readStatus(record),
      fault: readFault(record),
    }
  }
  return null
}

export function isApiErrorCode(error: unknown, code: string): boolean {
  return parseMemohError(error)?.code === code
}

export function apiErrorStatus(error: unknown): number | undefined {
  const parsed = parseMemohError(error)
  if (parsed?.status !== undefined) return parsed.status
  const platform = parsePlatformError(error)
  if (platform?.status !== undefined) return platform.status

  for (const record of collectErrorRecords(error)) {
    if (typeof record.status === 'number') return record.status
  }
  return undefined
}

export function apiErrorFault(error: unknown): ApiErrorFault | undefined {
  for (const record of collectErrorRecords(error)) {
    const fault = readFault(record)
    if (fault) return fault
  }
  return undefined
}

export function isApiErrorAnswered(error: unknown): boolean {
  return apiErrorStatus(error) !== undefined && apiErrorFault(error) !== 'canceled'
}

export function shouldPreserveIdempotencyKeyOnError(error: unknown): boolean {
  const status = apiErrorStatus(error)
  if (status === undefined) return true
  if (status >= 500 && status <= 599) return true
  return TRANSIENT_IDEMPOTENCY_STATUSES.has(status)
}

function pickStatusMessage(error: unknown): string | undefined {
  const status = apiErrorStatus(error)
  if (status === undefined) return undefined
  if (status === 499) return ''
  if (DEFAULT_STATUS_MESSAGES[status]) return DEFAULT_STATUS_MESSAGES[status]
  if (status >= 500) return `Server error (${status})`
  if (status >= 400) return `Request error (${status})`
  return undefined
}

export function resolveApiErrorMessage(
  error: unknown,
  fallback = 'Request failed, please try again later',
  options: ResolveApiErrorMessageOptions = {},
): string {
  if (error instanceof UserFacingError) {
    const text = error.message.trim()
    if (text && !containsWorkspaceSecretMarker(text)) return options.prefixFallback ? `${fallback}: ${text}` : text
  }

  if (apiErrorStatus(error) === 499 || apiErrorFault(error) === 'canceled') {
    return ''
  }

  if (extractApiError(error)) return fallback

  const memoh = parseMemohError(error)
  if (memoh) {
    const text = memoh.message || memoh.code
    return containsWorkspaceSecretMarker(text) ? fallback : options.prefixFallback ? `${fallback}: ${text}` : text
  }

  const platform = parsePlatformError(error)
  if (platform) {
    const text = platform.message || platform.reason
    return containsWorkspaceSecretMarker(text) ? fallback : options.prefixFallback ? `${fallback}: ${text}` : text
  }

  const statusMessage = pickStatusMessage(error)
  if (statusMessage !== undefined) {
    if (!statusMessage) return ''
    return options.prefixFallback ? `${fallback}: ${statusMessage}` : statusMessage
  }

  if (error instanceof TypeError) {
    return options.prefixFallback ? `${fallback}: Network error` : 'Network error'
  }

  return fallback
}

export function resolveApiError(
  error: unknown,
  fallback = 'Request failed, please try again later',
  options: ResolveApiErrorMessageOptions = {},
): ApiErrorView {
  const memoh = parseMemohError(error)
  const platform = parsePlatformError(error)
  const args = memoh?.args ?? platform?.args
  return {
    message: resolveApiErrorMessage(error, fallback, options),
    code: memoh?.code,
    reason: platform?.reason,
    ...(platform?.subkey ? { subkey: platform.subkey } : {}),
    ...(args && Object.keys(args).length > 0 ? { args } : {}),
    status: apiErrorStatus(error),
    ...apiErrorCorrelation(error),
  }
}

export function withErrorResponse(error: unknown, response: Response | undefined): unknown {
  const correlation = apiErrorCorrelation({ error, response })
  const status = response?.status
  const isHtml = isHtmlErrorPayload(error)
    || (response?.headers.get('content-type')?.toLowerCase().includes('text/html') ?? false)

  if (isHtml && typeof status === 'number') {
    return {
      status,
      message: DEFAULT_STATUS_MESSAGES[status] ?? `Gateway error (${status})`,
      ...correlation,
    }
  }

  if (!correlation.requestId && !correlation.traceId) return error
  if (error instanceof Error) return Object.assign(error, correlation)
  return {
    ...(asRecord(error) ?? { message: typeof error === 'string' && !isHtmlErrorPayload(error) ? error : undefined }),
    ...correlation,
  }
}

async function readResponseErrorBody(response: Response): Promise<unknown> {
  const contentType = response.headers.get('content-type')?.toLowerCase() ?? ''
  if (contentType.includes('text/html')) return undefined
  try {
    return await response.clone().json()
  } catch {
    try {
      const text = await response.clone().text()
      if (text && !isHtmlErrorPayload(text)) {
        return { message: text.trim() }
      }
    } catch {
      return undefined
    }
  }
  return undefined
}

export function platformApiError(
  response: Response,
  body: unknown,
  fallback = 'Request failed, please try again later',
): PlatformApiError {
  const parsed = parsePlatformError(body)
  const correlation = apiErrorCorrelation({ body, response })
  const message = resolveApiErrorMessage(
    body ? { ...asRecord(body), status: response.status } : { status: response.status },
    fallback,
  )
  return new PlatformApiError(response.status, message || fallback, {
    reason: parsed?.reason,
    subkey: parsed?.subkey,
    args: parsed?.args,
    body,
    ...correlation,
  })
}

export async function platformApiErrorFromResponse(
  response: Response,
  fallback = 'Request failed, please try again later',
): Promise<PlatformApiError> {
  return platformApiError(response, await readResponseErrorBody(response), fallback)
}

export async function apiErrorFromResponse(
  response: Response,
  fallback = 'Request failed, please try again later',
): Promise<Error & ErrorCorrelation & { status: number; cause?: unknown }> {
  const body = await readResponseErrorBody(response)
  const correlation = apiErrorCorrelation({ body, response })
  const message = resolveApiErrorMessage(
    body ? { ...asRecord(body), status: response.status } : { status: response.status },
    fallback,
  )

  return Object.assign(new Error(message || fallback), {
    ...correlation,
    status: response.status,
    cause: body,
  })
}
