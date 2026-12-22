import { client } from '@memohai/sdk/client'
import {
  apiErrorFromResponse,
  parseMemohError,
  resolveApiErrorMessage,
  withErrorResponse,
} from './errors'

export interface SSEErrorEvent {
  type: 'error'
  code?: string
  args?: Record<string, unknown>
  detail?: string
  message: string
  request_id?: string
  trace_id?: string
}

export function isSSEErrorEvent(value: unknown): value is SSEErrorEvent {
  if (!value || typeof value !== 'object') return false
  const event = value as Record<string, unknown>
  return (
    event.type === 'error'
    && typeof event.message === 'string'
    && (event.detail === undefined || typeof event.detail === 'string')
    && (event.code === undefined || typeof event.code === 'string')
    && (event.args === undefined || (Boolean(event.args) && typeof event.args === 'object' && !Array.isArray(event.args)))
    && (event.request_id === undefined || typeof event.request_id === 'string')
    && (event.trace_id === undefined || typeof event.trace_id === 'string')
  )
}

export function localizeSSEErrorEvent<T extends SSEErrorEvent>(
  event: T,
  fallback = 'Stream error',
): T {
  return {
    ...event,
    message: resolveApiErrorMessage(event, fallback),
  }
}

export function normalizeSSEFailure(error: unknown, fallback: string): unknown {
  if (parseMemohError(error)) return error
  if (error instanceof Error) return error
  if (typeof error === 'string' && error.trim()) return new Error(error)
  if (error && typeof error === 'object') {
    const record = error as Record<string, unknown>
    if (typeof record.message === 'string' || typeof record.status === 'number') return error
  }
  return new Error(fallback)
}

export const fetchSSEProblem: typeof fetch = async (input, init) => {
  const configuredFetch = client.getConfig().fetch ?? globalThis.fetch
  const response = await configuredFetch(input, init)
  if (response.ok) return response

  let body: unknown
  try {
    body = await response.clone().json()
  } catch {
    throw await apiErrorFromResponse(response, response.statusText || `HTTP ${response.status}`)
  }
  if (body && typeof body === 'object' && !Array.isArray(body)) {
    throw withErrorResponse({ ...body, status: response.status }, response)
  }
  throw await apiErrorFromResponse(response, response.statusText || `HTTP ${response.status}`)
}

export interface JsonSseRequestOptions {
  headers: { Accept: 'text/event-stream' }
  signal: AbortSignal | undefined
  fetch: typeof fetchSSEProblem
  onSseError: (error: unknown) => void
  responseValidator: (data: unknown) => Promise<void>
  sseMaxRetryAttempts: 1
}

export interface StreamJsonSseConfig<TEvent extends { type: string }> {
  signal?: AbortSignal | null
  invalidEventMessage: string
  failureMessage: string
  isEvent: (value: unknown) => value is TEvent
  open: (request: JsonSseRequestOptions) => Promise<{ stream: unknown }>
  normalizeEvent?: (event: TEvent) => TEvent
}

export async function openJsonSseStream<TEvent extends { type: string }>(
  config: StreamJsonSseConfig<TEvent>,
): Promise<{ stream: AsyncGenerator<TEvent, void, unknown> }> {
  let streamError: unknown
  const request: JsonSseRequestOptions = {
    headers: { Accept: 'text/event-stream' },
    signal: config.signal ?? undefined,
    fetch: fetchSSEProblem,
    onSseError: (error: unknown) => {
      streamError = error
    },
    responseValidator: async (data: unknown) => {
      if (!config.isEvent(data)) throw new Error(config.invalidEventMessage)
    },
    sseMaxRetryAttempts: 1,
  }

  const result = await config.open(request)

  return {
    stream: (async function* () {
      for await (const raw of result.stream as AsyncGenerator<unknown, void, unknown>) {
        if (!config.isEvent(raw)) throw new Error(config.invalidEventMessage)
        streamError = undefined
        const localized = raw.type === 'error'
          ? (localizeSSEErrorEvent(raw as unknown as SSEErrorEvent, config.failureMessage) as unknown as TEvent)
          : raw
        yield config.normalizeEvent ? config.normalizeEvent(localized) : localized
      }

      if (streamError) {
        throw normalizeSSEFailure(streamError, config.failureMessage)
      }
    })(),
  }
}

export async function* streamJsonSse<TEvent extends { type: string }>(
  config: StreamJsonSseConfig<TEvent>,
): AsyncGenerator<TEvent, void, unknown> {
  const { stream } = await openJsonSseStream(config)
  yield* stream
}
