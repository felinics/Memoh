import { getBotsByBotIdSessionsEvents } from '@memohai/sdk'
import { getBrowserHost } from '@/infra/browser-host'
import { sdkWebSocketUrl, withWsTicket } from './client'
import { apiErrorStatus } from './errors'
import { fetchSSEProblem } from './sse'

const PERMANENT_HTTP_STATUSES = new Set([401, 403, 404])
const PERMANENT_WS_CLOSE_CODES = new Set([1008, 4001, 4003, 4004, 4401, 4403, 4404])

function isPermanentError(error: unknown): boolean {
  const status = apiErrorStatus(error)
  return status !== undefined && PERMANENT_HTTP_STATUSES.has(status)
}

function isPermanentWsClose(event: unknown): boolean {
  if (!event || typeof event !== 'object') return false
  const code = (event as { code?: unknown }).code
  return typeof code === 'number' && PERMANENT_WS_CLOSE_CODES.has(code)
}

function isBrowserOffline(): boolean {
  return typeof navigator !== 'undefined' && navigator.onLine === false
}

export interface WSUserInputAnswer {
  question_id: string
  option_ids?: string[]
  custom_text?: string
  text?: string
  skipped?: boolean
}

export interface WSTurnOptions {
  model_id?: string
  reasoning_effort?: string
  workspace_target_id?: string
}

export interface RuntimeCursor {
  epoch: number
  seq: number
}

export type WSClientMessage =
  | ({
      type: 'message'
      invocation_id: string
      session_id?: string
      composer_scope?: string
      workdir_id?: string
      text?: string
      attachments?: unknown[]
      requested_skills?: unknown[]
    } & WSTurnOptions)
  | ({
      type: 'retry_message'
      invocation_id: string
      session_id: string
      turn_id: string
    } & WSTurnOptions)
  | ({
      type: 'edit_message'
      invocation_id: string
      session_id: string
      turn_id: string
      text?: string
      attachments?: unknown[]
    } & WSTurnOptions)
  | {
      type: 'abort'
      run_id: string
      session_id: string
      control_id: string
    }
  | {
      type: 'tool_approval_response'
      run_id: string
      session_id: string
      decision_id: string
      control_id: string
      decision: 'approve' | 'reject'
      option_id?: string
      reason?: string
    }
  | {
      type: 'user_input_response'
      run_id: string
      session_id: string
      decision_id: string
      control_id: string
      answers?: WSUserInputAnswer[]
      canceled?: boolean
      reason?: string
    }
  | {
      type: 'runtime_subscribe'
      session_id: string
      cursor?: RuntimeCursor
    }
  | {
      type: 'runtime_unsubscribe'
      session_id: string
    }

export interface WSStreamEvent {
  type:
    | 'run_accepted'
    | 'model_preference_settled'
    | 'run_rejected'
    | 'error'
    | 'session_created'
    | 'command_result'
    | 'command_error'
    | 'runtime_snapshot'
    | 'runtime_delta'
    | 'runtime_dropped'
    | 'control_ack'
  invocation_id?: string
  control_id?: string
  [key: string]: unknown
}

const KNOWN_WS_EVENT_TYPES = new Set<string>([
  'run_accepted',
  'model_preference_settled',
  'run_rejected',
  'error',
  'session_created',
  'command_result',
  'command_error',
  'runtime_snapshot',
  'runtime_delta',
  'runtime_dropped',
  'control_ack',
])

function reliableRequestKey(message: WSClientMessage): string {
  switch (message.type) {
    case 'message':
    case 'retry_message':
    case 'edit_message': {
      const id = message.invocation_id.trim()
      return id ? `invocation:${id}` : ''
    }
    case 'abort':
    case 'tool_approval_response':
    case 'user_input_response': {
      const id = message.control_id.trim()
      return id ? `control:${id}` : ''
    }
    default:
      return ''
  }
}

function acknowledgedRequestKey(event: WSStreamEvent): string {
  if (
    event.type === 'run_accepted'
    || event.type === 'run_rejected'
    || event.type === 'command_result'
    || event.type === 'command_error'
    || event.type === 'error'
  ) {
    const id = event.invocation_id?.trim()
    return id ? `invocation:${id}` : ''
  }
  if (event.type === 'control_ack') {
    const id = event.control_id?.trim()
    return id ? `control:${id}` : ''
  }
  return ''
}

interface PendingRequest {
  payload: string
  dispatched: boolean
}

export interface ChatWebSocket {
  send: (msg: WSClientMessage) => void
  abort: (runId: string, sessionId: string, controlId: string) => void
  forget: (invocationId: string) => 'queued' | 'sent' | undefined
  bindSession: (invocationId: string, sessionId: string) => void
  close: () => void
  readonly connected: boolean
  readonly reconnecting?: boolean
  hasPendingAbort?: (runId: string, sessionId: string) => boolean
  onOpen: (() => void) | null
  onClose: (() => void) | null
}

export interface ConnectChatWebSocketOptions {
  wsAuthMode?: 'cookie' | 'ticket'
  ticketResolver?: (wsUrl: string) => Promise<string>
  WebSocketCtor?: typeof WebSocket
  initialReconnectDelayMs?: number
  maxReconnectDelayMs?: number
}

export function connectChatWebSocket(
  botId: string,
  onStreamEvent: (event: WSStreamEvent) => void,
  options: ConnectChatWebSocketOptions = {},
): ChatWebSocket {
  const id = botId.trim()
  if (!id) throw new Error('bot id is required')

  const resolveBaseUrl = () =>
    sdkWebSocketUrl({
      url: '/bots/{bot_id}/web/ws',
      path: { bot_id: id },
    })

  const authMode = options.wsAuthMode ?? getBrowserHost().getRuntimeConfig().wsAuthMode
  const resolveTicket = options.ticketResolver ?? withWsTicket
  const SocketCtor = options.WebSocketCtor ?? WebSocket
  const initialDelay = options.initialReconnectDelayMs ?? 1000
  const maxDelay = options.maxReconnectDelayMs ?? 30_000

  let ws: WebSocket | null = null
  let isConnected = false
  let closed = false
  let permanentlyStopped = false
  let reconnectTimer: ReturnType<typeof setTimeout> | null = null
  let onlineListener: (() => void) | null = null
  let reconnectDelay = initialDelay
  const sendQueue: string[] = []
  const pendingReliableRequests = new Map<string, PendingRequest>()

  function dispatch(request: PendingRequest) {
    if (!ws || ws.readyState !== SocketCtor.OPEN) return
    ws.send(request.payload)
    request.dispatched = true
  }

  function clearOnlineListener() {
    if (onlineListener && typeof window !== 'undefined') {
      window.removeEventListener('online', onlineListener)
    }
    onlineListener = null
  }

  function waitForOnline() {
    if (closed || permanentlyStopped || onlineListener) return
    if (typeof window === 'undefined') {
      scheduleReconnect()
      return
    }
    const onOnline = () => {
      clearOnlineListener()
      if (closed || permanentlyStopped) return
      reconnectDelay = initialDelay
      connect()
    }
    onlineListener = onOnline
    window.addEventListener('online', onOnline, { once: true })
  }

  const handle: ChatWebSocket = {
    send(msg: WSClientMessage) {
      const payload = JSON.stringify(msg)
      const reliableKey = reliableRequestKey(msg)
      if (reliableKey) {
        const request = { payload, dispatched: false }
        pendingReliableRequests.set(reliableKey, request)
        dispatch(request)
        return
      }
      if (ws && ws.readyState === SocketCtor.OPEN) {
        ws.send(payload)
        return
      }
      sendQueue.push(payload)
    },
    abort(runId: string, sessionId: string, controlId: string) {
      const rid = runId.trim()
      const sid = sessionId.trim()
      const cid = controlId.trim()
      if (!rid || !sid || !cid) return
      handle.send({
        type: 'abort',
        run_id: rid,
        session_id: sid,
        control_id: cid,
      })
    },
    forget(invocationId: string) {
      const key = `invocation:${invocationId.trim()}`
      const request = pendingReliableRequests.get(key)
      if (!request) return undefined
      pendingReliableRequests.delete(key)
      return request.dispatched ? 'sent' : 'queued'
    },
    bindSession(invocationId: string, sessionId: string) {
      const key = `invocation:${invocationId.trim()}`
      const sid = sessionId.trim()
      const request = pendingReliableRequests.get(key)
      if (!request || !sid) return
      const message = JSON.parse(request.payload) as WSClientMessage
      if (message.type !== 'message' || message.session_id?.trim()) return
      request.payload = JSON.stringify({ ...message, session_id: sid })
    },
    close() {
      closed = true
      if (reconnectTimer) {
        clearTimeout(reconnectTimer)
        reconnectTimer = null
      }
      clearOnlineListener()
      if (ws) {
        const closing = ws
        ws = null
        closing.onopen = null
        closing.onclose = null
        closing.onerror = null
        closing.onmessage = null
        closing.close()
      }
      isConnected = false
      sendQueue.length = 0
      pendingReliableRequests.clear()
    },
    // Reliable controls survive a transient close. Repeated clicks must share
    // the control already awaiting acknowledgement, including during recovery.
    hasPendingAbort(runId, sessionId) {
      for (const [key, request] of pendingReliableRequests) {
        if (!key.startsWith('control:')) continue
        const message = JSON.parse(request.payload) as WSClientMessage
        if (message.type === 'abort' && message.run_id === runId && message.session_id === sessionId) return true
      }
      return false
    },
    get reconnecting() {
      return !isConnected && !closed && !permanentlyStopped
    },
    get connected() {
      return isConnected
    },
    onOpen: null,
    onClose: null,
  }

  function scheduleReconnect() {
    if (closed || permanentlyStopped) return
    if (isBrowserOffline()) {
      waitForOnline()
      return
    }
    if (reconnectTimer) return
    reconnectTimer = setTimeout(() => {
      reconnectTimer = null
      connect()
    }, reconnectDelay)
    reconnectDelay = Math.min(reconnectDelay * 2, maxDelay)
  }

  function openSocket(targetUrl: string) {
    const socket = new SocketCtor(targetUrl)
    ws = socket

    socket.onopen = () => {
      if (closed || ws !== socket) return
      isConnected = true
      reconnectDelay = initialDelay
      for (const request of pendingReliableRequests.values()) dispatch(request)
      while (sendQueue.length > 0 && socket.readyState === SocketCtor.OPEN) {
        const next = sendQueue.shift()
        if (next !== undefined) socket.send(next)
      }
      handle.onOpen?.()
    }

    socket.onclose = (event) => {
      if (closed || ws !== socket) return
      isConnected = false
      permanentlyStopped = isPermanentWsClose(event)
      handle.onClose?.()
      if (permanentlyStopped) return
      scheduleReconnect()
    }

    socket.onerror = () => {
      // `onclose` follows `onerror` and drives reconnection.
    }

    socket.onmessage = (event) => {
      if (closed || ws !== socket) return
      if (typeof event.data !== 'string') return
      let parsed: Record<string, unknown> | null = null
      try {
        parsed = JSON.parse(event.data) as Record<string, unknown> | null
      } catch {
        // Ignore unparsable frames.
        return
      }
      if (!parsed || typeof parsed !== 'object') return
      const eventType = String(parsed.type ?? '').trim()
      if (!KNOWN_WS_EVENT_TYPES.has(eventType)) return
      const streamEvent = parsed as WSStreamEvent
      const ackKey = acknowledgedRequestKey(streamEvent)
      if (ackKey) pendingReliableRequests.delete(ackKey)
      try {
        onStreamEvent(streamEvent)
      } catch (err) {
        console.error('[realtime] Failed to process WS event:', eventType, err)
      }
    }
  }

  function connect() {
    if (closed || permanentlyStopped) return
    if (isBrowserOffline()) {
      waitForOnline()
      return
    }
    const baseUrl = resolveBaseUrl()
    if (authMode === 'cookie') {
      openSocket(baseUrl)
      return
    }
    void resolveTicket(baseUrl)
      .then((ticketUrl) => {
        if (closed || permanentlyStopped) return
        openSocket(ticketUrl)
      })
      .catch((error: unknown) => {
        if (closed) return
        if (isPermanentError(error)) {
          permanentlyStopped = true
          return
        }
        scheduleReconnect()
      })
  }

  connect()
  return handle
}

// ---------------------------------------------------------------------------
// Bot-level Activity SSE client (`/bots/{bot_id}/sessions/events`)
// ---------------------------------------------------------------------------

export interface BotActivityEvent {
  type: string
  session_id?: string
  updated_at?: string
  title?: string
  cache_invalidation?: boolean
  [key: string]: unknown
}

export interface BotActivityStreamHandle {
  close: () => void
  readonly covered: boolean
}

export interface ConnectBotActivityOptions {
  workspace?: string
  onEvent: (event: BotActivityEvent) => void
  onOpen?: () => void
  onError?: (error: unknown) => void
  onCoverageChange?: (covered: boolean) => void
  initialReconnectDelayMs?: number
  maxReconnectDelayMs?: number
  openStream?: (
    botId: string,
    signal: AbortSignal,
    onSseError: (err: unknown) => void,
  ) => Promise<{ stream: AsyncIterable<unknown> }>
}

function parseBotActivityFrame(raw: unknown): BotActivityEvent | null {
  if (typeof raw === 'string') {
    try {
      const parsed = JSON.parse(raw) as BotActivityEvent
      if (parsed && typeof parsed === 'object' && typeof parsed.type === 'string') {
        return parsed
      }
    } catch {
      return null
    }
    return null
  }
  if (raw && typeof raw === 'object' && 'type' in raw && typeof (raw as { type?: unknown }).type === 'string') {
    return raw as BotActivityEvent
  }
  return null
}

interface EventStreamOptions<T> {
  shareKey?: string
  onResume?: () => void
  signal: AbortSignal
  open: (onError: (error: unknown) => void) => Promise<{ stream: AsyncIterable<T> }>
  onEvent: (event: T) => void
  onDisconnect?: () => void
  onOpen?: () => void
  onError?: (error: unknown) => void
  initialReconnectDelayMs?: number
  maxReconnectDelayMs?: number
}

// On HTTP/1.1, three tabs with two long-lived subscriptions each can block
// even login and logout. Only share identical read streams within one account
// and team. The next waiting tab takes over when the owner closes or navigates.
export async function runEventStream<T>(options: EventStreamOptions<T>): Promise<void> {
  const { shareKey, signal } = options
  if (signal.aborted) return
  if (!shareKey || typeof window === 'undefined' || getBrowserHost().kind !== 'browser') {
    return readEventStream(options)
  }
  const navigation = performance.getEntriesByType?.('navigation')[0] as PerformanceNavigationTiming | undefined
  // A cached navigation can omit the protocol even on the same origin.
  if (!navigation || (navigation.nextHopProtocol && !navigation.nextHopProtocol.startsWith('http/1'))) {
    return readEventStream(options)
  }

  let channel: BroadcastChannel | undefined
  try {
    if (!navigator.locks || typeof BroadcastChannel === 'undefined') return readEventStream(options)
    const name = 'memoh:v15:events:' + shareKey
    const bus = new BroadcastChannel(name)
    channel = bus
    bus.onmessage = ({ data }) => {
      if (signal.aborted) return
      if (data?.kind === 'event' && data.event != null) options.onEvent(data.event)
      if (data?.kind === 'disconnect') options.onDisconnect?.()
      if (data?.kind === 'resume') options.onResume?.()
    }
    const lead = async (takeover: boolean) => {
      if (signal.aborted) return
      bus.onmessage = null
      await readEventStream({
        ...options,
        onEvent(event) {
          bus.postMessage({ kind: 'event', event })
          options.onEvent(event)
        },
        onDisconnect() {
          bus.postMessage({ kind: 'disconnect' })
          options.onDisconnect?.()
        },
        onResume() {
          bus.postMessage({ kind: 'resume' })
          options.onResume?.()
        },
      }, takeover)
    }
    await navigator.locks.request(name, { ifAvailable: true }, (lock) => {
      if (lock) return lead(false)
      return navigator.locks.request(name, { signal }, () => lead(true))
    })
  } catch {
    // Storage policies can deny the channel or lock even if the API exists.
    if (!signal.aborted) return readEventStream(options)
  } finally {
    channel?.close()
  }
}

async function readEventStream<T>(options: EventStreamOptions<T>, resuming = false): Promise<void> {
  const { signal, initialReconnectDelayMs: initial = 1_000, maxReconnectDelayMs: max = 30_000 } = options
  let delay = initial
  while (!signal.aborted) {
    if (isBrowserOffline() && typeof window !== 'undefined') {
      if (await waitForReconnect(signal) === 'aborted') return
      delay = initial
    }

    let firstFrame: number | undefined
    let failed = false
    let permanent = false
    const onError = (error: unknown) => {
      if (signal.aborted || failed) return
      failed = true
      permanent = isPermanentError(error)
      options.onError?.(error)
    }
    try {
      const { stream } = await options.open(onError)
      if (signal.aborted || permanent) return
      for await (const event of stream) {
        if (signal.aborted || permanent) return
        // The SDK constructs a lazy iterator even for failed HTTP requests.
        if (firstFrame === undefined) {
          firstFrame = Date.now()
          // The server does not replay events missed during a reconnect or
          // ownership change. Reconcile only after the new stream is live.
          if (resuming) options.onResume?.()
          options.onOpen?.()
        }
        options.onEvent(event)
      }
    } catch (error) {
      onError(error)
    } finally {
      options.onDisconnect?.()
    }
    if (signal.aborted || permanent) return
    resuming = true
    if (firstFrame !== undefined && Date.now() - firstFrame >= 10_000) delay = initial
    const reason = await waitForReconnect(signal, delay)
    if (reason === 'aborted') return
    delay = reason === 'online' ? initial : Math.min(delay * 2, max)
  }
}

function waitForReconnect(signal: AbortSignal, delay?: number): Promise<'aborted' | 'online' | 'timer'> {
  if (signal.aborted) return Promise.resolve('aborted')
  return new Promise((resolve) => {
    const onAbort = () => finish('aborted')
    const onOnline = () => finish('online')
    const timer = delay === undefined ? undefined : setTimeout(() => finish('timer'), delay)
    function finish(reason: 'aborted' | 'online' | 'timer') {
      clearTimeout(timer)
      signal.removeEventListener('abort', onAbort)
      if (typeof window !== 'undefined') window.removeEventListener('online', onOnline)
      resolve(reason)
    }
    signal.addEventListener('abort', onAbort, { once: true })
    if (typeof window !== 'undefined') window.addEventListener('online', onOnline, { once: true })
  })
}

export function connectBotActivityStream(
  botId: string,
  options: ConnectBotActivityOptions,
): BotActivityStreamHandle {
  const id = botId.trim()
  if (!id) throw new Error('bot id is required')

  const controller = new AbortController()
  let isCovered = false

  const setCovered = (next: boolean) => {
    if (isCovered === next) return
    isCovered = next
    options.onCoverageChange?.(next)
  }

  const signal = controller.signal
  void runEventStream<unknown>({
    ...options,
    shareKey: options.workspace ? JSON.stringify([options.workspace, 'activity', id]) : undefined,
    signal,
    open: (onSseError) => options.openStream
      ? options.openStream(id, signal, onSseError)
      : getBotsByBotIdSessionsEvents({
          path: { bot_id: id },
          signal,
          headers: { Accept: 'text/event-stream' },
          credentials: 'include',
          fetch: fetchSSEProblem,
          sseMaxRetryAttempts: 1,
          onSseError,
        }),
    onEvent(raw) {
      const event = parseBotActivityFrame(raw)
      if (!event) return
      if (event.type === 'activity_ready') setCovered(event.cache_invalidation === true)
      options.onEvent(event)
    },
    onDisconnect: () => setCovered(false),
    onResume: () => options.onEvent({ type: 'dropped' }),
  })

  return {
    close() {
      controller.abort()
      setCovered(false)
    },
    get covered() {
      return isCovered
    },
  }
}
