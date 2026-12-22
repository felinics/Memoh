import { useQueryClient, type QueryClient } from '@tanstack/react-query'
import { useEffect, useEffectEvent, useRef, type RefObject } from 'react'
import {
  currentWorkspaceSessionKey,
  hasWorkspaceScope,
  integrationKeys,
  openAttentionEventsStream,
  runEventStream,
  sessionKeys,
  useCurrentTeamId,
  useNotificationSettings,
  useUnreadAttentionQuery,
  useWorkspaceSessionKey,
  verifyWorkspaceActor,
  type IntegrationSseEvent,
  type TeamSessionItem,
} from '@/data'
import { getBrowserHost } from '@/infra/browser-host'
import { getMessages, type Messages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'

const BROADCAST_CHANNEL_NAME = 'memoh:attention-notify'
const DEDUPE_TTL_MS = 30_000
const CLAIM_DELAY_MS = 50

type AttentionChannelMessage =
  | { readonly kind: 'bid'; readonly sessionId: string; readonly through: number; readonly tabId: string }
  | { readonly kind: 'claimed' | 'read'; readonly sessionId: string; readonly through: number }

interface ParsedAttentionFrame {
  readonly type: string
  readonly botId: string
  readonly sessionId: string
  readonly title: string
  readonly attentionKind: string
  readonly attentionAt: string
  readonly readThrough: string
  readonly readAt: string
  readonly scheduleId: string
  readonly marked: boolean
}

export interface UseAttentionNotificationsOptions {
  readonly teamId?: string
  readonly sessions?: readonly TeamSessionItem[]
  readonly viewedSession?: RefObject<string | null>
  readonly enabled?: boolean
  readonly onNavigateToSession?: (botId: string, sessionId: string, notice: boolean, scheduleId?: string) => void
}

function readTrimmedString(value: unknown): string {
  return typeof value === 'string' ? value.trim() : ''
}

function parseAttentionFrame(event: IntegrationSseEvent): ParsedAttentionFrame {
  return {
    type: readTrimmedString(event.type).toLowerCase(),
    botId: readTrimmedString(event.bot_id),
    sessionId: readTrimmedString(event.session_id),
    title: readTrimmedString(event.title),
    attentionKind: readTrimmedString(event.attention_kind).toLowerCase(),
    attentionAt: readTrimmedString(event.attention_at),
    readThrough: readTrimmedString(event.read_through),
    readAt: readTrimmedString(event.read_at),
    scheduleId: readTrimmedString(event.schedule_id),
    marked: event.marked === true,
  }
}

function resolveNotificationBody(kind: string, m: Messages): string {
  switch (kind) {
    case 'reply':
      return m.notifications_kind_reply()
    case 'failed':
      return m.notifications_kind_failed()
    case 'needs_input':
      return m.notifications_kind_needs_input()
    case 'update':
      return m.notifications_kind_update()
    default:
      return m.notifications_kind_reply()
  }
}

function isSessionVisibleInFocusedTab(
  activeSessionId: string | null | undefined,
  sessionId: string,
): boolean {
  if (!sessionId || typeof document === 'undefined') return false
  if (document.visibilityState !== 'visible') return false
  if (typeof document.hasFocus === 'function' && !document.hasFocus()) return false
  return (activeSessionId?.trim() ?? '') === sessionId
}

function createTabId(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return crypto.randomUUID()
  }
  return `${Date.now().toString(36)}-${Math.random().toString(36).slice(2, 10)}`
}

// The database stores microsecond cursors. Date.parse alone can make a
// slightly older read look identical to the answer the user has not seen.
function attentionTime(raw: string) {
  const subMillisecond = /\.\d{3}(\d{1,3})/.exec(raw)?.[1] ?? ''
  return Date.parse(raw) * 1000 + Number(subMillisecond.padEnd(3, '0'))
}

interface Notice {
  through: number
  controller: AbortController
  lowestTabId: string
  timer?: ReturnType<typeof setTimeout>
}

interface NotificationTarget {
  botId: string
  sessionId: string
  notice: boolean
  scheduleId?: string
}

const validId = (id: unknown) => typeof id === 'string' && /^[\w-]+$/.test(id)

function createNotifyCoordinator(
  scope: string,
  isViewing: (sessionId: string) => boolean,
) {
  const tabId = createTabId()
  const handled = new Map<string, { through: number; until: number }>()
  const notices = new Map<string, Notice>()
  let channel: BroadcastChannel | undefined
  try {
    if (typeof BroadcastChannel !== 'undefined') {
      channel = new BroadcastChannel(`${BROADCAST_CHANNEL_NAME}:${scope}`)
    }
  } catch {
    // Restricted browsing contexts can still display a notification in this tab.
  }

  function post(message: AttentionChannelMessage) {
    try {
      channel?.postMessage(message)
    } catch {
      // Best-effort deduplication. The notification tag also replaces duplicates.
    }
  }

  function handledThrough(sessionId: string) {
    const prior = handled.get(sessionId)
    return prior && prior.until > Date.now() ? prior.through : 0
  }

  function remember(sessionId: string, through: number) {
    const now = Date.now()
    for (const [id, cursor] of handled) {
      if (cursor.until <= now) handled.delete(id)
    }
    if (through > handledThrough(sessionId)) handled.set(sessionId, { through, until: now + DEDUPE_TTL_MS })
  }

  function dismiss(sessionId: string) {
    const notice = notices.get(sessionId)
    if (!notice) return
    notices.delete(sessionId)
    clearTimeout(notice.timer)
    notice.controller.abort()
  }

  function track(sessionId: string, through: number): Notice {
    const notice = { through, controller: new AbortController(), lowestTabId: tabId }
    notices.set(sessionId, notice)
    return notice
  }

  function acknowledge(sessionId: string, through: number, read: boolean) {
    remember(sessionId, through)
    const notice = notices.get(sessionId)
    if (notice && notice.through <= through && (read || notice.timer !== undefined)) dismiss(sessionId)
  }

  function reconcile(sessions: readonly TeamSessionItem[]) {
    if (!notices.size) return
    // The unread summary is capped before access filtering. Only an
    // annotated session row can confirm a read missed during a disconnect.
    for (const { id, session } of sessions) {
      if (session.unread || !session.attention_at || !notices.has(id)) continue
      const through = attentionTime(session.attention_at)
      if (Number.isFinite(through)) acknowledge(id, through, true)
    }
  }

  if (channel) {
    channel.onmessage = (event: MessageEvent<AttentionChannelMessage>) => {
      const msg = event.data
      if (!msg || !Number.isFinite(msg.through) || typeof msg.sessionId !== 'string') return
      const { sessionId, through } = msg
      if (msg.kind === 'claimed' || msg.kind === 'read') {
        acknowledge(sessionId, through, msg.kind === 'read')
      } else if (msg.kind === 'bid') {
        // The tab displaying the conversation does not bid, but must also
        // suppress the notification in other tabs of this workspace.
        const notice = notices.get(sessionId)
        if (isViewing(sessionId) || handledThrough(sessionId) >= through) {
          post({ kind: 'claimed', sessionId, through })
        } else if (notice?.through === through && msg.tabId < notice.lowestTabId) {
          notice.lowestTabId = msg.tabId
        }
      }
    }
  }

  function onRead({ sessionId, readAt }: ParsedAttentionFrame) {
    const through = attentionTime(readAt)
    if (!sessionId || !Number.isFinite(through)) return
    // An already-read event can arrive before the attention it covers.
    acknowledge(sessionId, through, true)
    post({ kind: 'read', sessionId, through })
  }

  function scheduleNotify(
    frame: ParsedAttentionFrame,
    fire: (signal: AbortSignal, done: () => void) => Promise<void>,
  ) {
    const { sessionId } = frame
    const through = attentionTime(frame.readThrough || frame.attentionAt)
    if (!Number.isFinite(through)) return
    const previous = notices.get(sessionId)
    if (handledThrough(sessionId) >= through || (previous && previous.through >= through)) return
    dismiss(sessionId)
    if (isViewing(sessionId)) {
      remember(sessionId, through)
      post({ kind: 'claimed', sessionId, through })
      return
    }

    const notice = track(sessionId, through)
    const done = () => {
      if (notices.get(sessionId) === notice) dismiss(sessionId)
    }
    notice.timer = setTimeout(() => {
      notice.timer = undefined
      if (notice.lowestTabId !== tabId || isViewing(sessionId)) {
        done()
        return
      }
      void fire(notice.controller.signal, done).then(() => {
        remember(sessionId, through)
        post({ kind: 'claimed', sessionId, through })
      }, () => {
        // Some browsers expose Notification but reject its constructor.
        // Keep the unread entry and allow delivery to be retried.
        done()
      })
    }, CLAIM_DELAY_MS)
    post({ kind: 'bid', sessionId, through, tabId })
  }

  function dispose() {
    for (const id of notices.keys()) dismiss(id)
    channel?.close()
  }
  return { scheduleNotify, onRead, reconcile, dispose }
}

type NotifyCoordinator = ReturnType<typeof createNotifyCoordinator>

function invalidateAttentionCaches(
  queryClient: QueryClient,
  teamId: string,
  frame: ParsedAttentionFrame,
): void {
  void queryClient.invalidateQueries({ queryKey: integrationKeys.unread(teamId) })

  if (frame.botId) {
    void queryClient.invalidateQueries({ queryKey: sessionKeys.botLists(teamId, frame.botId) })
    if (frame.sessionId) {
      void queryClient.invalidateQueries({
        queryKey: sessionKeys.detail(teamId, frame.botId, frame.sessionId),
      })
    }
    return
  }

  if (frame.type === 'session_read' || frame.type === 'dropped') {
    void queryClient.invalidateQueries({ queryKey: sessionKeys.all })
  }
}

export function useAttentionNotifications({
  teamId,
  sessions,
  viewedSession,
  enabled = true,
  onNavigateToSession,
}: UseAttentionNotificationsOptions = {}): void {
  const queryClient = useQueryClient()
  const { teamId: activeTeamId } = useCurrentTeamId()
  const effectiveTeamId = teamId ?? activeTeamId
  const workspace = useWorkspaceSessionKey()
  const scopeReady = enabled && Boolean(workspace) && hasWorkspaceScope(effectiveTeamId)

  const notificationSettings = useNotificationSettings()
  const unreadQuery = useUnreadAttentionQuery({
    enabled: scopeReady,
    teamId: effectiveTeamId,
  })

  const unreadCount = scopeReady ? (unreadQuery.data?.items?.length ?? 0) : 0

  useEffect(() => {
    const host = getBrowserHost()
    void host.window.setBadgeCount?.(unreadCount)
  }, [unreadCount])

  useEffect(() => {
    return () => {
      void getBrowserHost().window.setBadgeCount?.(0)
    }
  }, [])

  const coordinatorRef = useRef<NotifyCoordinator | null>(null)
  const workspaceSignal = useRef<AbortSignal | null>(null)
  const isViewing = useEffectEvent((sessionId: string) =>
    isSessionVisibleInFocusedTab(viewedSession?.current, sessionId),
  )
  const navigate = useEffectEvent((target: NotificationTarget) => {
    onNavigateToSession?.(target.botId, target.sessionId, target.notice, target.scheduleId)
  })
  const open = useEffectEvent(async (target: NotificationTarget, scope: string) => {
    // Once tapped, navigation survives a read or a replacement notification.
    const signal = workspaceSignal.current
    if (!signal || signal.aborted || currentWorkspaceSessionKey() !== scope) return
    try {
      await verifyWorkspaceActor(scope, effectiveTeamId, signal)
      if (!signal.aborted && currentWorkspaceSessionKey() === scope) navigate(target)
    } catch (error) {
      if (!signal.aborted) toastApiError(error, getMessages().common_requestFailed())
    }
  })

  const handleAttentionEvent = useEffectEvent((event: IntegrationSseEvent, scope: string) => {
    if (scope !== workspace || currentWorkspaceSessionKey() !== scope) return
    const frame = parseAttentionFrame(event)
    if (!frame.type || frame.type === 'ping' || frame.type === 'attention_ready') return
    invalidateAttentionCaches(queryClient, effectiveTeamId, frame)

    const coordinator = coordinatorRef.current
    if (!coordinator) return
    if (frame.type === 'session_read') {
      coordinator.onRead(frame)
      return
    }
    if (frame.type !== 'session_attention' || frame.marked || frame.attentionKind === 'marked') return
    if (!validId(frame.botId) || !validId(frame.sessionId)) return

    coordinator.scheduleNotify(frame, async (signal, done) => {
      const host = getBrowserHost()
      if (signal.aborted || currentWorkspaceSessionKey() !== scope) return done()
      const m = getMessages()
      const target = {
        botId: frame.botId,
        sessionId: frame.sessionId,
        notice: frame.attentionKind === 'update',
        scheduleId: frame.scheduleId || undefined,
      }
      const payload = {
        ...target,
        title: frame.title || m.app_name(),
        body: resolveNotificationBody(frame.attentionKind, m),
        tag: `memoh:attention:${frame.sessionId}`,
        attentionAt: frame.attentionAt,
      }
      await host.notify(payload, {
        signal,
        onClose: done,
        onClick: () => { done(); void open(target, scope) },
      })
      if (host.kind !== 'browser') done()
    })
  })

  useEffect(() => {
    if (!scopeReady || !notificationSettings.active) return
    const coordinator = createNotifyCoordinator(
      workspace,
      id => isViewing(id),
    )
    coordinatorRef.current = coordinator
    return () => {
      coordinatorRef.current = null
      coordinator.dispose()
    }
  }, [scopeReady, workspace, notificationSettings.active])

  useEffect(() => {
    if (sessions) coordinatorRef.current?.reconcile(sessions)
  }, [sessions, scopeReady, workspace, notificationSettings.active])

  useEffect(() => {
    if (!scopeReady) return
    const controller = new AbortController()
    const { signal } = controller
    workspaceSignal.current = signal
    void runEventStream({
      shareKey: JSON.stringify([workspace, 'attention', effectiveTeamId]),
      signal,
      open: () => openAttentionEventsStream({ signal, teamId: effectiveTeamId }),
      onEvent: (event) => handleAttentionEvent(event, workspace),
      onResume: () => handleAttentionEvent({ type: 'dropped' }, workspace),
    })

    return () => {
      controller.abort()
    }
  }, [effectiveTeamId, scopeReady, workspace])
}

export function AttentionNotificationBridge(props: UseAttentionNotificationsOptions) {
  useAttentionNotifications(props)
  return null
}
