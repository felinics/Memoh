import type { QueryClient } from '@tanstack/react-query'
import {
  TRANSCRIPT_PAGE_SIZE,
  isRuntimeRunActive,
} from '@memohai/core/chat-engine'
import {
  appQueryClient,
  currentWorkspaceSessionKey,
  getCurrentTeamId,
  messageKeys,
  registerSessionResetHook,
  registerTeamSwitchHook,
  sessionKeys,
  type WSStreamEvent,
} from '@/data'
import {
  createCommandEventRegistry,
  resolveCommandScopeKey,
  type CommandEventScopeRef,
} from '../composer/commands'
import { getTurnEndInvalidator } from '../messages/turn-end-invalidation'
import {
  DRAFT_SESSION_KEY,
  createChatRuntimeEngine,
  useChatRuntimeStore,
  type ChatRuntimeEngine,
  type ChatRuntimeEngineTransport,
  type ChatScopeError,
} from './chat-runtime-store'

export interface SessionPromotedEvent {
  botId: string
  viewId: string
  sessionId: string
  workdirId: string
  invocationId: string
}

type SessionPromotedListener = (event: SessionPromotedEvent) => void

export function formatCommandEventMessage(event: WSStreamEvent): string | undefined {
  if (typeof event.message === 'string' && event.message.trim()) {
    return event.message.trim()
  }
  const result = event.result as
    | {
        title?: unknown
        text?: unknown
        notice?: unknown
        items?: Array<{ title?: unknown; description?: unknown }>
      }
    | undefined
  if (!result || typeof result !== 'object') {
    return typeof event.code === 'string' && event.code.trim() ? event.code.trim() : undefined
  }
  if (typeof result.text === 'string' && result.text.trim()) {
    return result.text.trim()
  }
  if (typeof result.notice === 'string' && result.notice.trim()) {
    return result.notice.trim()
  }
  if (Array.isArray(result.items) && result.items.length > 0) {
    const labels = result.items
      .map((item) => (typeof item?.title === 'string' ? item.title.trim() : ''))
      .filter(Boolean)
    if (labels.length > 0) {
      const title = typeof result.title === 'string' && result.title.trim() ? result.title.trim() : 'Result'
      return `${title}: ${labels.join(', ')}`
    }
  }
  if (typeof result.title === 'string' && result.title.trim()) {
    return result.title.trim()
  }
  return undefined
}

export interface ChatRuntimeHost {
  readonly engine: ChatRuntimeEngine
  retainBot: (botId: string) => () => void
  retainSession: (botId: string, sessionId: string) => () => void
  notifySessionPromoted: SessionPromotedListener
  subscribeSessionPromoted: (listener: SessionPromotedListener) => () => void
  beginCommand: (scope: CommandEventScopeRef, invocationId: string, command?: string) => string | null
  clearCommand: (scope: CommandEventScopeRef) => void
  setScopeError: (scopeKey: string, message: ChatScopeError | null) => void
  isBotActive: (botId: string) => boolean
  getScopeGeneration: () => number
  reset: () => void
}

export interface CreateChatRuntimeHostOptions {
  transport?: ChatRuntimeEngineTransport
  queryClient?: QueryClient
  getTeamId?: () => string
}

export function createChatRuntimeHost(options: CreateChatRuntimeHostOptions = {}): ChatRuntimeHost {
  const queryClient = options.queryClient ?? appQueryClient
  const resolveTeamId = options.getTeamId ?? getCurrentTeamId
  const commandRegistry = createCommandEventRegistry()
  const promotedListeners = new Set<SessionPromotedListener>()
  const botRefCounts = new Map<string, number>()
  const sessionRefCounts = new Map<string, number>()
  let activeConnectedBotId = ''
  let scopeGeneration = 0

  function syncCommandEventToStore(scope: CommandEventScopeRef) {
    const key = resolveCommandScopeKey(scope)
    if (!key) return
    const record = commandRegistry.getCommandEvent(scope) ?? null
    useChatRuntimeStore.getState().setCommandEvent(key, record)
  }

  async function refreshSessionMessages(botId: string, sessionId: string) {
    await queryClient.invalidateQueries({
      queryKey: messageKeys.list(resolveTeamId(), botId, {
        session_id: sessionId,
        limit: TRANSCRIPT_PAGE_SIZE,
      }),
    })
  }

  function clearUnconfirmedNotice(botId: string, sessionId: string, invocationId: string) {
    const store = useChatRuntimeStore.getState()
    for (const sid of [sessionId, DRAFT_SESSION_KEY]) {
      const key = `${botId}:${sid}`
      const error = store.errorBannerByScope[key]
      if (!error || typeof error === 'string' || error.unconfirmedInvocationId !== invocationId) continue
      store.setErrorBanner(key, null)
    }
  }

  const engine = createChatRuntimeEngine(
    {
      onWebSocketConnectionChange: (_botId, connected) => {
        useChatRuntimeStore.getState().setWsConnected(connected)
      },
      onSessionRunChange: (botId, sessionId, run, previousRun, { steerChanged }) => {
        if (run?.invocation_id) clearUnconfirmedNotice(botId, sessionId, run.invocation_id)
        const store = useChatRuntimeStore.getState()
        store.setSessionRun(sessionId, run)
        const wasActive = Boolean(previousRun && isRuntimeRunActive(previousRun.status))
        const isActive = Boolean(run && isRuntimeRunActive(run.status))
        if (previousRun == null && !wasActive && !isActive && !steerChanged) {
          return
        }
        const runChanged = previousRun?.run_id !== run?.run_id || wasActive !== isActive
        if (runChanged || steerChanged) {
          store.bumpQueueVersion(sessionId)
        }
      },
      onTurnEnded: (botId, sessionId, previousRun) => {
        getTurnEndInvalidator(queryClient).notifyTurnEnded(botId, sessionId)
        const opKind = previousRun.operation?.kind
        if (opKind === 'edit' || opKind === 'retry') {
          const teamId = resolveTeamId()
          void queryClient.invalidateQueries({ queryKey: sessionKeys.botLists(teamId, botId) })
          void queryClient.invalidateQueries({ queryKey: sessionKeys.detail(teamId, botId, sessionId) })
        }
      },
      onUnconfirmed: (botId, sessionId, invocationId) => {
        setScopeError(`${botId}:${sessionId}`, { unconfirmedInvocationId: invocationId })
      },
      onLateAcceptance: (botId, sessionId, invocationId) => {
        clearUnconfirmedNotice(botId, sessionId, invocationId)
        void refreshSessionMessages(botId, sessionId)
        void queryClient.invalidateQueries({ queryKey: sessionKeys.botLists(resolveTeamId(), botId) })
      },
      onSessionPromoted: notifySessionPromoted,
      onCommandEvent: (event, scope) => {
        const store = useChatRuntimeStore.getState()
        const resolvedBotId = scope.botId.trim() || store.activeBotId || ''
        const resolvedSessionId = scope.sessionId.trim()
        const scopeRef: CommandEventScopeRef = {
          botId: resolvedBotId,
          sessionId: resolvedSessionId || null,
          composerScope: scope.composerScope.trim() || (resolvedBotId ? `${resolvedBotId}:primary` : null),
        }
        const message = formatCommandEventMessage(event)
        const recorded = commandRegistry.recordCommandEvent(scopeRef, {
          invocation_id: typeof event.invocation_id === 'string' ? event.invocation_id : undefined,
          type: event.type === 'command_error' ? 'command_error' : 'command_result',
          terminal: event.terminal !== false,
          message,
          payload: event,
        })
        if (recorded) {
          syncCommandEventToStore(scopeRef)
        }
        const resultKind = (event.result as { kind?: unknown } | undefined)?.kind
        if (
          resolvedSessionId
          && (resultKind === 'queue_accepted' || event.action_id === 'steer' || event.action_id === 'queue')
        ) {
          store.bumpQueueVersion(resolvedSessionId)
        }
      },
      onActivityEvent: (botId, event) => {
        const teamId = resolveTeamId()
        if (event.type === 'dropped') {
          void queryClient.invalidateQueries({ queryKey: sessionKeys.botLists(teamId, botId) })
          void queryClient.invalidateQueries({ queryKey: messageKeys.botLists(teamId, botId) })
          return
        }
        if (
          event.type === 'session_created'
          || event.type === 'session_title_changed'
          || event.type === 'session_touched'
        ) {
          void queryClient.invalidateQueries({ queryKey: sessionKeys.botLists(teamId, botId) })
        }
        if (event.type === 'session_invalidated') {
          const targetSessionId = typeof event.session_id === 'string' ? event.session_id.trim() : ''
          if (targetSessionId) {
            const isRetained = sessionRefCounts.has(`${botId}\u0000${targetSessionId}`)
            if (!isRetained) {
              // Hidden/cached session: invalidate so the next revisit fetches fresh history.
              engine.getTranscript(botId, targetSessionId)?.clearHistoryView({ hasMoreOlder: true })
              void refreshSessionMessages(botId, targetSessionId)
            } else {
              // Currently mounted session: runtime admission publishes session_invalidated on every
              // turn before persistence. Never wipe the active transcript (that destroys optimistic
              // turns and triggers a 1-frame flash); skip refresh while a live run/optimistic turn
              // owns the view, and reconcile idle external resets in place via refreshSessionMessages.
              const activeRun = useChatRuntimeStore.getState().activeRunsBySession[targetSessionId]
              const transcript = engine.getTranscript(botId, targetSessionId)
              const isLive =
                Boolean(activeRun && isRuntimeRunActive(activeRun.status))
                || engine.assistantStreams.assistantStreamsForSession(botId, targetSessionId).length > 0
                || Boolean(
                  transcript?.messages.some(
                    (msg) => msg.streaming || (msg.role !== 'system' && msg.__optimistic === true),
                  ),
                )
              if (!isLive) {
                void refreshSessionMessages(botId, targetSessionId)
              }
            }
          } else {
            engine.clearBotTranscripts(botId)
            void queryClient.invalidateQueries({ queryKey: messageKeys.botLists(teamId, botId) })
          }
          return
        }
        if (event.type === 'session_touched' && event.session_id) {
          const activeSessionId = useChatRuntimeStore.getState().activeSessionId
          if (event.session_id !== activeSessionId || event.reason === 'background_task') {
            void refreshSessionMessages(botId, event.session_id)
          }
        }
      },
      onActivityCoverageChange: (botId, covered) => {
        useChatRuntimeStore.getState().setActivityCovered(botId, covered)
      },
      onRuntimeSnapshotReconnected: (botId, sessionId, { alreadyRefreshedMessages }) => {
        if (!alreadyRefreshedMessages) {
          void refreshSessionMessages(botId, sessionId)
        }
      },
      onRefreshSession: refreshSessionMessages,
      onShowError: (message, scope) => {
        const store = useChatRuntimeStore.getState()
        const resolvedBotId = scope?.botId?.trim() || store.activeBotId || ''
        const resolvedSessionId = scope?.sessionId?.trim()
          || (scope?.botId?.trim() ? DRAFT_SESSION_KEY : store.activeSessionId || DRAFT_SESSION_KEY)
        store.setErrorBanner(`${resolvedBotId}:${resolvedSessionId}`, message)
      },
    },
    options.transport,
  )

  function connectBot(botId: string) {
    if (activeConnectedBotId === botId) return
    activeConnectedBotId = botId
    engine.startWebSocket(botId)
    engine.startActivityStream(botId, { workspace: currentWorkspaceSessionKey(resolveTeamId()) })
  }

  function disconnectBot() {
    activeConnectedBotId = ''
    engine.stopWebSocket()
    engine.stopActivityStream()
  }

  function retainBot(botId: string): () => void {
    const bid = botId.trim()
    if (!bid) return () => {}
    const nextCount = (botRefCounts.get(bid) ?? 0) + 1
    botRefCounts.set(bid, nextCount)
    connectBot(bid)

    let released = false
    return () => {
      if (released) return
      released = true
      const current = (botRefCounts.get(bid) ?? 1) - 1
      if (current <= 0) {
        botRefCounts.delete(bid)
      } else {
        botRefCounts.set(bid, current)
      }
      if (activeConnectedBotId === bid && !botRefCounts.has(bid)) {
        const fallbackBot = botRefCounts.keys().next().value as string | undefined
        if (fallbackBot) {
          connectBot(fallbackBot)
        } else {
          disconnectBot()
        }
      }
    }
  }

  function retainSession(botId: string, sessionId: string): () => void {
    const bid = botId.trim()
    const sid = sessionId.trim()
    if (!bid || !sid) return () => {}
    const key = `${bid}\u0000${sid}`
    const prevCount = sessionRefCounts.get(key) ?? 0
    sessionRefCounts.set(key, prevCount + 1)
    if (prevCount === 0) {
      engine.startSessionRuntime(bid, sid)
    }

    let released = false
    return () => {
      if (released) return
      released = true
      const nextCount = (sessionRefCounts.get(key) ?? 1) - 1
      if (nextCount <= 0) {
        sessionRefCounts.delete(key)
        engine.stopSessionRuntime(bid, sid)
      } else {
        sessionRefCounts.set(key, nextCount)
      }
    }
  }

  function notifySessionPromoted(payload: SessionPromotedEvent) {
    void queryClient.invalidateQueries({
      queryKey: sessionKeys.botLists(resolveTeamId(), payload.botId),
    })
    for (const listener of promotedListeners) listener(payload)
  }

  function subscribeSessionPromoted(listener: SessionPromotedListener): () => void {
    promotedListeners.add(listener)
    return () => {
      promotedListeners.delete(listener)
    }
  }

  function beginCommand(scope: CommandEventScopeRef, invocationId: string, command?: string): string | null {
    const key = commandRegistry.beginCommandEvent(scope, invocationId, command)
    if (key) {
      syncCommandEventToStore(scope)
    }
    return key
  }

  function clearCommand(scope: CommandEventScopeRef): void {
    commandRegistry.clearCommandEvent(scope)
    const key = resolveCommandScopeKey(scope)
    if (key) {
      useChatRuntimeStore.getState().setCommandEvent(key, null)
    }
  }

  function setScopeError(scopeKey: string, message: ChatScopeError | null): void {
    useChatRuntimeStore.getState().setErrorBanner(scopeKey, message)
  }

  function reset(): void {
    scopeGeneration += 1
    botRefCounts.clear()
    sessionRefCounts.clear()
    commandRegistry.reset()
    disconnectBot()
    engine.reset()
  }

  return {
    engine,
    retainBot,
    retainSession,
    notifySessionPromoted,
    subscribeSessionPromoted,
    beginCommand,
    clearCommand,
    setScopeError,
    isBotActive: (botId) => activeConnectedBotId === botId,
    getScopeGeneration: () => scopeGeneration,
    reset,
  }
}

let sharedHost: ChatRuntimeHost | null = null

export function getChatRuntimeHost(): ChatRuntimeHost {
  sharedHost ??= createChatRuntimeHost()
  return sharedHost
}

registerSessionResetHook('chat-runtime-host', () => {
  sharedHost?.reset()
})

registerTeamSwitchHook('chat-runtime-host', () => {
  sharedHost?.reset()
})
