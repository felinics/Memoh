import { create } from 'zustand'
import {
  createAssistantStreamRegistry,
  createChatDecisions,
  createFirstSendTracker,
  createInvocationId,
  createRuntimeClient,
  createTranscriptController,
  isRuntimeRunActive,
  isTurnOwnedByRuntimeRun,
  messageIdentityId,
  stringRecord,
  type ChatAssistantTurn,
  type ChatAttachment,
  type ChatMessage,
  type ChatUserTurn,
  type ChatViewTarget,
  type FetchMessagesOptions,
  type RequestedSkillSelection,
  type RuntimeCurrentRunView,
  type RuntimeProjectionChange,
  type RuntimeProjectionState,
  type SendMessageOptions,
  type SendMessageResult,
  type SendMessageStage,
  type TranscriptController,
  type UIControlAckEvent,
  type UIRuntimeEvent,
  type UITurn,
} from '@memohai/core/chat-engine'
import type { CommandEventRecord } from '../composer/commands'
import { hasUnsavedMessageEdits } from '../composer/useUserEditDraft'
import { createLivePrompts } from '../prompts/live-prompts'
import { createQuestionDrafts } from '../prompts/question-drafts'
import {
  apiErrorCorrelation,
  connectBotActivityStream,
  connectChatWebSocket,
  fetchMessages as fetchMessagesApi,
  parseMemohError,
  registerSessionResetHook,
  registerTeamSwitchHook,
  resolveApiErrorMessage,
  UserFacingError,
  type BotActivityEvent,
  type BotActivityStreamHandle,
  type ChatWebSocket,
  type ConnectBotActivityOptions,
  type ConnectChatWebSocketOptions,
  type WSClientMessage,
  type WSStreamEvent,
} from '@/data'
import { onPageHide } from '@/infra/browser-actions'
import { getMessages } from '@/infra/i18n'

export const DRAFT_SESSION_KEY = '__draft__'
export const FIRST_SEND_CONFIRM_TIMEOUT_MS = 30_000
export const INITIAL_SNAPSHOT_WAIT_MS = 8_000
export const STOP_CONFIRM_TIMEOUT_MS = 15_000
export const MAX_CACHED_TRANSCRIPTS = 12

export class StreamFailureError extends UserFacingError {
  readonly stage: SendMessageStage
  readonly source?: unknown
  readonly outcomeUnknown: boolean

  constructor(
    message: string,
    stage: SendMessageStage,
    source?: unknown,
    options: { outcomeUnknown?: boolean } = {},
  ) {
    super(message, source !== undefined ? { cause: source } : undefined)
    this.name = 'StreamFailureError'
    this.stage = stage
    this.source = source
    this.outcomeUnknown = options.outcomeUnknown === true
  }
}

// How far a failed turn got. A new send the server accepted (bindRunId stamped
// runtimeRunId on the turn) stays in history with its failure, so nothing
// returns to the composer. A retry or edit replaces a turn history already has
// and counts as streamed only once replacement output arrived.
export function failureStage(
  assistantTurn: ChatAssistantTurn,
  replacesTurn: boolean,
  replacementHasOutput: boolean,
): SendMessageStage {
  if (replacesTurn) return replacementHasOutput ? 'stream' : 'startup'
  return assistantTurn.runtimeRunId?.trim() ? 'stream' : 'startup'
}

function wsFrameErrorCode(event: unknown): string {
  if (!event || typeof event !== 'object') return ''
  const code = (event as { code?: unknown }).code
  return typeof code === 'string' ? code.trim() : ''
}

function resolveWsEventMessage(event: unknown, fallback: string): string {
  const resolved = resolveApiErrorMessage(event, '')
  if (resolved) return resolved
  if (event && typeof event === 'object') {
    const rec = event as { message?: unknown; error?: unknown }
    if (typeof rec.message === 'string' && rec.message.trim()) return rec.message.trim()
    if (typeof rec.error === 'string' && rec.error.trim()) return rec.error.trim()
  }
  return fallback
}

export interface StartupSendFailure {
  botId: string
  sessionId: string
  composerScope: string
  error: string
  restoreInput: string
  restoreAttachments?: ChatAttachment[]
  restoreRequestedSkills?: RequestedSkillSelection[]
}

export interface StoppedSendContext {
  botId: string
  targetSessionId: string
  firstSend: boolean
  viewTarget: ChatViewTarget
  assistantTurn: ChatAssistantTurn | null
  userTurn: ChatUserTurn | null
  composerScope: string
  text: string
  attachments?: ChatAttachment[]
  requestedSkills: RequestedSkillSelection[]
  options: SendMessageOptions
}

export interface SettleStoppedSendDeps {
  currentBotId: () => string | null
  currentSessionId: () => string | null
  transcriptForTarget: (target: ChatViewTarget) => TranscriptController
  refreshCurrentSession: (botId: string, sessionId: string) => Promise<void>
  removeTurnFromSession: (botId: string, sessionId: string, turn: ChatMessage) => void
  isSessionStreaming?: (botId: string, sessionId: string) => boolean
  markSessionRead?: (sessionId: string) => void
  removeUnreadSession?: (sessionId: string) => void
  cleanupFailedDeferredSession: (botId: string, sessionId: string, composerScope: string) => Promise<void> | void
  rememberStartupSendFailure?: (failure: StartupSendFailure) => void
}

function isEarlierThanWindow(
  existing: ChatMessage,
  incomingFirst: UITurn,
  incomingIds: ReadonlySet<string>,
  incomingTurnIds: ReadonlySet<string>,
): boolean {
  if (incomingIds.has(messageIdentityId(existing))) return false
  if (existing.turnId && incomingTurnIds.has(existing.turnId)) return false
  const firstPos = incomingFirst.turn_position
  if (typeof existing.turnPosition === 'number' && typeof firstPos === 'number') {
    return existing.turnPosition < firstPos
  }
  const existingTs = Date.parse(existing.timestamp)
  const firstTs = Date.parse(incomingFirst.timestamp ?? '')
  if (Number.isFinite(existingTs) && Number.isFinite(firstTs)) {
    return existingTs < firstTs
  }
  return true
}

export function applyPersistedHistory(
  transcript: TranscriptController,
  turns: UITurn[],
  sessionId: string,
): void {
  if (!transcript.hasLoadedOlder || turns.length === 0) {
    transcript.batch(() => {
      transcript.replaceMessages(turns, sessionId, { preserveLive: true })
      if (turns.length === 0) {
        transcript.markHistoryEmpty()
      }
    })
    return
  }
  const incomingFirst = turns[0]!
  const incomingIds = new Set(turns.map((t) => String(t.id ?? '').trim()).filter(Boolean))
  const incomingTurnIds = new Set(turns.map((t) => (t.turn_id ?? '').trim()).filter(Boolean))
  const staleInWindow = transcript.messages.filter((msg) =>
    msg.settled === true
    && !msg.streaming
    && (msg.role === 'system' || !msg.__optimistic)
    && !isEarlierThanWindow(msg, incomingFirst, incomingIds, incomingTurnIds)
    && !incomingIds.has(messageIdentityId(msg)),
  )
  transcript.batch(() => {
    for (const stale of staleInWindow) {
      transcript.removeFromView(stale)
    }
    transcript.mergeMessages(turns, sessionId)
  })
}

/** True when the turn produced real assistant output (excluding status and error blocks). */
export function hasAssistantOutput(turn: Pick<ChatAssistantTurn, 'messages'> | null | undefined): boolean {
  if (!turn?.messages?.length) return false
  return turn.messages.some((block) => block.type !== 'status' && block.type !== 'error')
}

export function isRuntimeEvent(event: WSStreamEvent): event is WSStreamEvent & UIRuntimeEvent {
  return (
    event.type === 'runtime_snapshot'
    || event.type === 'runtime_delta'
    || event.type === 'runtime_dropped'
  )
}

function normalizeSessionKey(sessionId: string): string {
  return sessionId.trim() || DRAFT_SESSION_KEY
}

function sessionRuntimeKey(botId: string, sessionId: string): string {
  return `${botId.trim()}\u0000${normalizeSessionKey(sessionId)}`
}

interface SessionRuntimeConnection {
  botId: string
  sessionId: string
  prepared: boolean
  pending: RuntimeProjectionChange[]
  initialSnapshotReady: Promise<void>
  resolveInitialSnapshot: (() => void) | null
}

interface DeferredAbort {
  runId: string
  botId: string
}

interface PendingWsOperation {
  botId: string
  sessionId: string
  kind: 'edit_message' | 'retry_message'
  turnId: string
  text?: string
  phase: 'pending' | 'unconfirmed' | 'replaying'
  onSettled?: (accepted: boolean) => void
}

export interface ChatRuntimeErrorScope {
  botId?: string
  sessionId?: string
}

export interface ChatRuntimeEngineCallbacks {
  onSessionPromoted?: (payload: {
    botId: string
    viewId: string
    sessionId: string
    workdirId: string
    invocationId: string
  }) => void
  onWorkdirMismatch?: (payload: { botId: string; sessionId: string; invocationId: string }) => void
  onCommandEvent?: (event: WSStreamEvent, scope: { botId: string; sessionId: string; composerScope: string }) => void
  onRuntimeSnapshotReconnected?: (
    botId: string,
    sessionId: string,
    options: { hasActiveRun: boolean; alreadyRefreshedMessages: boolean },
  ) => void
  onLateAcceptance?: (botId: string, sessionId: string, invocationId: string) => void
  onUnconfirmed?: (botId: string, sessionId: string, invocationId: string) => void
  onWebSocketConnectionChange?: (botId: string, connected: boolean) => void
  onSessionRunChange?: (
    botId: string,
    sessionId: string,
    run: RuntimeCurrentRunView | null,
    previousRun: RuntimeCurrentRunView | null,
    meta: { steerChanged: boolean },
  ) => void
  onTurnEnded?: (
    botId: string,
    sessionId: string,
    previousRun: RuntimeCurrentRunView,
    nextRun: RuntimeCurrentRunView | null,
  ) => void
  onActivityEvent?: (botId: string, event: BotActivityEvent) => void
  onActivityCoverageChange?: (botId: string, covered: boolean) => void
  onRefreshSession?: (botId: string, sessionId: string) => Promise<void>
  onShowError?: (message: string, scope?: ChatRuntimeErrorScope, error?: unknown) => void
}

export interface ChatRuntimeEngineTransport {
  connectChatWebSocket?: (
    botId: string,
    onStreamEvent: (event: WSStreamEvent) => void,
    options?: ConnectChatWebSocketOptions,
  ) => ChatWebSocket
  connectBotActivityStream?: (
    botId: string,
    options: ConnectBotActivityOptions,
  ) => BotActivityStreamHandle
  fetchMessages?: (
    botId: string,
    sessionId: string,
    options?: FetchMessagesOptions,
  ) => Promise<UITurn[]>
  scheduleFrame?: (callback: () => void) => void
  createId?: () => string
}

export interface ChatRuntimeEngine {
  readonly assistantStreams: ReturnType<typeof createAssistantStreamRegistry>
  readonly firstSend: ReturnType<typeof createFirstSendTracker>
  readonly livePrompts: ReturnType<typeof createLivePrompts>
  readonly decisions: ReturnType<typeof createChatDecisions>
  readonly runtimeClient: ReturnType<typeof createRuntimeClient>
  getOrCreateTranscript: (botId: string, sessionId: string) => TranscriptController
  getTranscript: (botId: string, sessionId: string) => TranscriptController | undefined
  clearBotTranscripts: (botId: string) => void
  finishAssistantTurn: (botId: string, sessionId: string, turn: ChatAssistantTurn) => void
  finalizeStreamFailure: (
    botId: string,
    sessionId: string,
    turn: ChatAssistantTurn,
    error: Error,
    keepTurn?: boolean,
  ) => void
  removeTurnFromSession: (botId: string, sessionId: string, turn: ChatMessage) => void
  reattachTurnToSession: (botId: string, sessionId: string, turn: ChatMessage) => void
  startWebSocket: (botId: string, options?: ConnectChatWebSocketOptions) => ChatWebSocket
  stopWebSocket: () => void
  ensureWebSocket: (botId: string) => boolean
  sendWebSocketMessage: (botId: string, message: WSClientMessage, onSettled?: (accepted: boolean) => void) => boolean
  startActivityStream: (botId: string, options?: Partial<ConnectBotActivityOptions>) => BotActivityStreamHandle
  stopActivityStream: () => void
  isActivityCovered: (botId: string) => boolean
  startSessionRuntime: (botId: string, sessionId: string) => void
  stopSessionRuntime: (botId: string, sessionId: string) => void
  commitInitialHistory: (
    botId: string,
    sessionId: string,
    applyHistory: () => void,
    waitMs?: number,
  ) => Promise<void>
  beginFirstSend: (params: {
    target: ChatViewTarget
    invocationId: string
    requestedWorkdirId?: string
    reveal: (sessionId: string) => void
    timeoutMs?: number
  }) => () => void
  refusalOf: (invocationId: string, refusal: StreamFailureError) => StreamFailureError
  abortRun: (invocationId: string) => boolean
  abort: (target: ChatViewTarget, options?: { awaitOutcome?: boolean }) => void
  awaitStopOutcome: (invocationId: string, abortError: Error, timeoutMs?: number) => boolean
  settleStoppedSend: (deps: SettleStoppedSendDeps, send: StoppedSendContext) => Promise<SendMessageResult | null>
  handleWebSocketEvent: (event: WSStreamEvent, sourceBotId?: string) => void
  handleWebSocketClosed: (botId: string) => void
  currentRun: (sessionId: string) => RuntimeCurrentRunView | null
  projection: (sessionId: string) => RuntimeProjectionState | undefined
  hasDeferredAbort: (invocationId: string) => boolean
  hasPendingChanges: () => boolean
  reset: () => void
}

export function createChatRuntimeEngine(
  callbacks: ChatRuntimeEngineCallbacks = {},
  transport: ChatRuntimeEngineTransport = {},
): ChatRuntimeEngine {
  const nextId = transport.createId ?? createInvocationId
  const connectWs = transport.connectChatWebSocket ?? connectChatWebSocket
  const connectActivity = transport.connectBotActivityStream ?? connectBotActivityStream

  const transcripts = new Map<string, TranscriptController>()
  const sessionRuntimeConnections = new Map<string, SessionRuntimeConnection>()
  const preCommittedHistory = new Set<string>()
  const deferredAbortByInvocation = new Map<string, DeferredAbort>()
  const pendingOperations = new Map<string, PendingWsOperation>()
  const confirmationTimers = new Map<string, {
    cancel: () => void
    replay: 'none' | 'bound' | 'retried'
  }>()
  const stopTimers = new Map<string, ReturnType<typeof setTimeout>>()
  const activityCoverage = new Map<string, boolean>()

  function finishAssistantTurnInController(
    controller: TranscriptController,
    turn: ChatAssistantTurn,
  ): boolean {
    if (controller.messages.includes(turn)) {
      controller.finishAssistantTurn(turn)
      return true
    }
    const match = controller.messages.find(
      (item): item is ChatAssistantTurn => item.role === 'assistant' && item.id === turn.id,
    )
    if (match) {
      controller.finishAssistantTurn(match)
      return true
    }
    return false
  }

  function finishAssistantTurn(botId: string, sessionId: string, turn: ChatAssistantTurn): void {
    const primary = getTranscript(botId, sessionId)
    if (primary && finishAssistantTurnInController(primary, turn)) return
    const draft = getTranscript(botId, DRAFT_SESSION_KEY)
    if (draft && draft !== primary && finishAssistantTurnInController(draft, turn)) return
    turn.streaming = false
  }

  function findAssistantTurnInController(
    controller: TranscriptController,
    turn: ChatAssistantTurn,
  ): ChatAssistantTurn | undefined {
    if (controller.messages.includes(turn)) return turn
    return controller.messages.find(
      (item): item is ChatAssistantTurn =>
        item.role === 'assistant'
        && (
          item.id === turn.id
          || (Boolean(turn.turnId) && item.turnId === turn.turnId)
          || (Boolean(turn.runtimeRunId) && item.runtimeRunId === turn.runtimeRunId)
        ),
    )
  }

  function finalizeStreamFailure(
    botId: string,
    sessionId: string,
    turn: ChatAssistantTurn,
    error: Error,
    keepTurn = false,
  ): void {
    const sid = normalizeSessionKey(sessionId)
    const primary = getTranscript(botId, sid)
    const primaryMatch = primary ? findAssistantTurnInController(primary, turn) : undefined
    if (primary && primaryMatch) {
      primary.finishAssistantTurn(primaryMatch)
      primary.finalizeStreamFailure(primaryMatch, botId, sid, error, keepTurn)
      return
    }
    const draft = getTranscript(botId, DRAFT_SESSION_KEY)
    const draftMatch = draft && draft !== primary ? findAssistantTurnInController(draft, turn) : undefined
    if (draft && draftMatch) {
      draft.finishAssistantTurn(draftMatch)
      draft.finalizeStreamFailure(draftMatch, botId, DRAFT_SESSION_KEY, error, keepTurn)
      return
    }
    turn.streaming = false
  }

  const assistantStreams = createAssistantStreamRegistry({
    finishAssistantTurn: (turn) => {
      for (const controller of transcripts.values()) {
        if (finishAssistantTurnInController(controller, turn)) return
      }
      turn.streaming = false
    },
  })
  const firstSend = createFirstSendTracker()

  let activeWebSocket: ChatWebSocket | null = null
  let activeWebSocketBotId = ''
  let webSocketGeneration = 0
  let activeActivityHandle: BotActivityStreamHandle | null = null
  let activeActivityBotId = ''

  function getTranscript(botId: string, sessionId: string): TranscriptController | undefined {
    return transcripts.get(sessionRuntimeKey(botId, sessionId))
  }

  function hasActiveStreamForTurn(botId: string, sessionId: string, turnId: string): boolean {
    const id = turnId.trim()
    if (!id) return false
    return assistantStreams
      .assistantStreamsForSession(botId, sessionId)
      .some((stream) => stream.assistantTurn.turnId === id)
  }

  function hasPendingFirstSend(botId: string, sid: string): boolean {
    if (sid === DRAFT_SESSION_KEY) {
      for (const invocationId of firstSend.awaitingConfirmationIds()) {
        const stream = assistantStreams.getAssistantStream(invocationId)
        if (stream && stream.botId === botId) return true
      }
      return false
    }
    for (const invocationId of firstSend.awaitingConfirmationIds()) {
      const entry = firstSend.entryForInvocation(invocationId)
      if (entry?.sessionId === sid) return true
    }
    return false
  }

  function pendingOperationFor(botId: string, sid: string) {
    for (const entry of pendingOperations) {
      const op = entry[1]
      if (op.botId === botId && op.sessionId === sid) return entry
    }
  }

  function isTranscriptProtected(
    key: string,
    botId: string,
    sid: string,
    controller: TranscriptController,
    protectedKey: string,
  ): boolean {
    if (key === protectedKey) return true
    if (hasUnsavedMessageEdits(controller)) return true
    if (sessionRuntimeConnections.has(key)) return true
    const storeState = useChatRuntimeStore.getState()
    const activeSid = storeState.activeSessionId?.trim() || DRAFT_SESSION_KEY
    if (storeState.activeBotId?.trim() === botId && activeSid === sid) return true
    if (sid === DRAFT_SESSION_KEY && controller.messages.length > 0) return true
    if (controller.loadingOlder) return true
    if (assistantStreams.assistantStreamsForSession(botId, sid).length > 0) return true
    if (controller.messages.some((msg) => msg.streaming)) return true
    if (sid !== DRAFT_SESSION_KEY) {
      const projRun = currentRun(sid)
      if (projRun && (isRuntimeRunActive(projRun.status) || (projRun.steer_turns?.length ?? 0) > 0)) {
        return true
      }
      const storeRun = storeState.activeRunsBySession[sid]
      if (storeRun && (isRuntimeRunActive(storeRun.status) || (storeRun.steer_turns?.length ?? 0) > 0)) {
        return true
      }
    }
    if (hasPendingFirstSend(botId, sid)) return true
    const operation = pendingOperationFor(botId, sid)
    if (operation && operation[1].phase !== 'unconfirmed') return true
    return false
  }

  function evictColdTranscripts(protectedKey: string): void {
    if (transcripts.size <= MAX_CACHED_TRANSCRIPTS) return
    for (const [candidateKey, candidateController] of transcripts.entries()) {
      if (transcripts.size <= MAX_CACHED_TRANSCRIPTS) break
      const sepIdx = candidateKey.indexOf('\u0000')
      const candBot = sepIdx === -1 ? '' : candidateKey.slice(0, sepIdx)
      const candSid = sepIdx === -1 ? candidateKey : candidateKey.slice(sepIdx + 1)
      if (isTranscriptProtected(candidateKey, candBot, candSid, candidateController, protectedKey)) {
        continue
      }
      candidateController.clearHistoryView({ hasMoreOlder: true })
      questionDrafts.forget(candSid)
      const operation = pendingOperationFor(candBot, candSid)
      if (operation) pendingOperations.delete(operation[0])
      preCommittedHistory.delete(candidateKey)
      transcripts.delete(candidateKey)
    }
  }

  function getOrCreateTranscript(botId: string, sessionId: string): TranscriptController {
    const bid = botId.trim()
    const sid = normalizeSessionKey(sessionId)
    const key = sessionRuntimeKey(bid, sid)
    let controller = transcripts.get(key)
    if (controller) {
      transcripts.delete(key)
      transcripts.set(key, controller)
      return controller
    }
    controller = createTranscriptController({
      getCurrentBotId: () => bid,
      getSessionId: () => sid,
      isTurnRuntimeOwned: (targetSessionId, turnId) =>
        isTurnOwnedByRuntimeRun(currentRun(targetSessionId), turnId)
        || hasActiveStreamForTurn(bid, targetSessionId, turnId),
      parseStreamError: (error) => {
        const parsed = parseMemohError(error)
        const { requestId: request_id, traceId: trace_id } = apiErrorCorrelation(error)
        const content = resolveApiErrorMessage(error, error.message).trim()
        return {
          code: parsed?.code || undefined,
          content,
          args: stringRecord(parsed?.args),
          request_id,
          trace_id,
        }
      },
      fetchMessages: async (targetBotId, targetSessionId, opts) => {
        if (transport.fetchMessages) {
          return transport.fetchMessages(targetBotId, targetSessionId, opts)
        }
        const res = await fetchMessagesApi(targetBotId, {
          session_id: targetSessionId,
          limit: opts?.limit,
          before: opts?.before,
          before_message_id: opts?.beforeMessageId,
        })
        return (res.items ?? []) as unknown as UITurn[]
      },
    })
    transcripts.set(key, controller)
    evictColdTranscripts(key)
    return controller
  }

  function clearBotTranscripts(botId: string): void {
    const prefix = `${botId.trim()}\u0000`
    if (prefix === '\u0000') return
    for (const key of preCommittedHistory) {
      if (key.startsWith(prefix)) preCommittedHistory.delete(key)
    }
    for (const [key, controller] of transcripts.entries()) {
      if (key.startsWith(prefix)) {
        questionDrafts.forget(key.slice(prefix.length))
        controller.clearHistoryView({ hasMoreOlder: true })
      }
    }
  }

  function removeTurnFromController(controller: TranscriptController, turn: ChatMessage): boolean {
    if (controller.messages.includes(turn)) {
      controller.removeFromView(turn)
      return true
    }
    const existing = controller.messages.find((item) => item.id === turn.id)
    if (existing) {
      controller.removeFromView(existing)
      return true
    }
    return false
  }

  function removeTurnFromSession(botId: string, sessionId: string, turn: ChatMessage): void {
    const primary = getTranscript(botId, sessionId)
    if (primary && removeTurnFromController(primary, turn)) return
    const draft = getTranscript(botId, DRAFT_SESSION_KEY)
    if (draft && draft !== primary) {
      removeTurnFromController(draft, turn)
    }
  }

  function removeOptimisticTurnsForInvocation(botId: string, sessionId: string, invocationId: string): void {
    const inv = invocationId.trim()
    if (!inv) return
    const targets = [getTranscript(botId, sessionId), getTranscript(botId, DRAFT_SESSION_KEY)]
    const visited = new Set<TranscriptController>()
    for (const controller of targets) {
      if (!controller || visited.has(controller)) continue
      visited.add(controller)
      const toRemove = controller.messages.filter(
        (item) => item.role !== 'system' && item.invocationId === inv && item.__optimistic === true && !item.turnId,
      )
      if (toRemove.length === 0) continue
      controller.batch(() => {
        for (const item of toRemove) {
          controller.removeFromView(item)
        }
      })
    }
  }

  function reattachTurnToSession(botId: string, sessionId: string, turn: ChatMessage): void {
    const sid = normalizeSessionKey(sessionId)
    const controller = getOrCreateTranscript(botId, sid)
    controller.reattachTurnToSession(botId, sid, turn)
  }

  function promoteDraftTranscript(botId: string, sessionId: string, invocationId: string): void {
    const draftTranscript = getTranscript(botId, DRAFT_SESSION_KEY)
    if (!draftTranscript || draftTranscript.messages.length === 0) return
    // Other first sends can still be awaiting confirmation in this same draft.
    const turns = draftTranscript.messages.filter(
      (turn) => turn.role !== 'system' && turn.invocationId === invocationId,
    )
    const promotedTranscript = getOrCreateTranscript(botId, sessionId)
    if (promotedTranscript.messages.length === 0) {
      promotedTranscript.appendToView(...turns)
    }
    draftTranscript.batch(() => {
      for (const turn of turns) draftTranscript.removeFromView(turn)
    })
    const stream = assistantStreams.getAssistantStream(invocationId)
    if (stream?.runId && stream.assistantTurn.turnId) {
      promotedTranscript.bindRuntimeTurn(invocationId, stream.assistantTurn.turnId, stream.runId)
    }
  }

  function clearConfirmationTimer(invocationId: string) {
    const pending = confirmationTimers.get(invocationId)
    if (pending) {
      pending.cancel()
      confirmationTimers.delete(invocationId)
    }
  }

  function clearStopTimer(invocationId: string) {
    const timer = stopTimers.get(invocationId)
    if (timer) {
      clearTimeout(timer)
      stopTimers.delete(invocationId)
    }
  }

  function sendOutcomeUnknownError(): StreamFailureError {
    return new StreamFailureError(
      'Unable to confirm whether the message was accepted by the server.',
      'startup',
      undefined,
      { outcomeUnknown: true },
    )
  }

  function refusalOf(invocationId: string, refusal: StreamFailureError): StreamFailureError {
    const retried = firstSend.isResent(invocationId) || confirmationTimers.get(invocationId)?.replay === 'retried'
    clearConfirmationTimer(invocationId)
    return retried ? sendOutcomeUnknownError() : refusal
  }

  const livePrompts = createLivePrompts()
  const questionDrafts = createQuestionDrafts()
  const runtimeClient = createRuntimeClient({
    send: (message) => {
      // Subscribing (also after a gap) suspends decisions until a snapshot.
      if (message.type === 'runtime_subscribe' || message.type === 'runtime_unsubscribe') {
        livePrompts.update(message.session_id, null)
      }
      activeWebSocket?.send(message as WSClientMessage)
    },
    scheduleFrame: transport.scheduleFrame,
    onProjection: (sessionId, change) => {
      const botId = activeWebSocketBotId
      if (!botId) return
      const connection = sessionRuntimeConnections.get(sessionRuntimeKey(botId, sessionId))
      if (!connection) return
      if (activeWebSocket?.connected) {
        questionDrafts.observe(sessionId, change.current.currentRunView)
        livePrompts.update(sessionId, change.current.currentRunView)
      }
      if (!connection.prepared) {
        connection.pending.push(change)
        if (change.event.type === 'runtime_snapshot') {
          connection.resolveInitialSnapshot?.()
          connection.resolveInitialSnapshot = null
        }
        return
      }
      const taggedChange: RuntimeProjectionChange = change.event.type === 'runtime_snapshot'
        ? { ...change, reconnected: true }
        : change
      applyProjectionChange(botId, sessionId, taggedChange)
    },
  })

  function currentRun(sessionId: string): RuntimeCurrentRunView | null {
    return runtimeClient.projection(sessionId)?.currentRunView ?? null
  }

  const controls = createChatDecisions({
    normalizeTarget: (target) => ({
      botId: target?.botId?.trim() ?? '',
      sessionId: target?.sessionId?.trim() || null,
      viewId: target?.viewId?.trim() || 'primary',
    }),
    transcriptForTarget: (target) => getOrCreateTranscript(
      target?.botId?.trim() ?? '',
      target?.sessionId?.trim() ?? '',
    ),
    currentRun,
    ensureWebSocket,
    send: (botId, message) => sendWebSocketMessage(botId, message as WSClientMessage),
    createControlId: nextId,
    connectionLostMessage: () => 'WebSocket connection lost.',
    resolveErrorMessage: (error, fallback) => resolveWsEventMessage(error, fallback),
    showError: (message, error) => {
      const errSessionId = error && typeof error === 'object' && 'session_id' in error
        ? String((error as { session_id?: unknown }).session_id ?? '').trim()
        : ''
      callbacks.onShowError?.(
        message,
        {
          botId: activeWebSocketBotId || undefined,
          sessionId: errSessionId || undefined,
        },
        error,
      )
    },
  })

  const decisions: ChatRuntimeEngine['decisions'] = {
    ...controls,
    respondToolApproval(approval, decision, target, optionId, reason) {
      if (target?.botId !== activeWebSocketBotId || !livePrompts.owns(target, approval)) return Promise.resolve(false)
      return controls.respondToolApproval(approval, decision, target, optionId, reason)
    },
    respondUserInput(request, payload, target) {
      if (target?.botId !== activeWebSocketBotId || !livePrompts.owns(target, request)) return Promise.resolve()
      return controls.respondUserInput(request, payload, target)
    },
  }

  function sendAbortControl(runId: string, botId?: string, sessionId?: string): boolean {
    const rid = runId.trim()
    const sid = sessionId?.trim() ?? ''
    if (!rid || !sid || !activeWebSocket) return false
    if (botId?.trim() && botId.trim() !== activeWebSocketBotId) return false
    if (!activeWebSocket.connected && !activeWebSocket.reconnecting) {
      callbacks.onShowError?.(getMessages().chat_tools_userInputConnectionLost(), {
        botId: activeWebSocketBotId,
        sessionId: sid,
      })
      return false
    }
    if (activeWebSocket.hasPendingAbort?.(rid, sid)) return true
    const controlId = nextId()
    activeWebSocket.abort(rid, sid, controlId)
    decisions.trackAbort(controlId, sid, rid)
    return true
  }

  function replayDeferredAbort(invocationId: string, sessionId: string) {
    const deferred = deferredAbortByInvocation.get(invocationId)
    if (!deferred) return
    deferredAbortByInvocation.delete(invocationId)
    sendAbortControl(deferred.runId, deferred.botId, sessionId)
  }

  function abortRun(invocationId: string): boolean {
    const runId = assistantStreams.requestAbort(invocationId)
    if (!runId) return true
    const stream = assistantStreams.getAssistantStream(invocationId)
    const sid = stream?.sessionId.trim() ?? ''
    if (!sid) {
      deferredAbortByInvocation.set(invocationId, {
        runId,
        botId: stream?.botId ?? activeWebSocketBotId,
      })
      return true
    }
    return sendAbortControl(runId, stream?.botId, sid)
  }

  function awaitStopOutcome(
    invocationId: string,
    abortError: Error,
    timeoutMs = STOP_CONFIRM_TIMEOUT_MS,
  ): boolean {
    const stream = assistantStreams.getAssistantStream(invocationId)
    if (
      !stream
      || stream.replacesTurn
      || hasAssistantOutput(stream.assistantTurn)
      || firstSend.isAwaitingConfirmation(invocationId)
      || !assistantStreams.markStopping(invocationId)
    ) {
      return false
    }
    clearStopTimer(invocationId)
    const timer = setTimeout(() => {
      stopTimers.delete(invocationId)
      if (!assistantStreams.getAssistantStream(invocationId)?.stopping) return
      assistantStreams.clearStopping(invocationId)
      assistantStreams.rejectAssistantStream(invocationId, abortError)
    }, timeoutMs)
    stopTimers.set(invocationId, timer)
    return true
  }

  function abort(target: ChatViewTarget, options: { awaitOutcome?: boolean } = {}) {
    const botId = target.botId.trim()
    const sessionId = target.sessionId?.trim() || null
    const viewId = target.viewId.trim() || 'primary'
    const abortError = new Error('aborted')
    abortError.name = 'AbortError'

    const invocationSet = new Set<string>(
      sessionId
        ? assistantStreams.assistantStreamsForSession(botId, sessionId).map((s) => s.invocationId)
        : assistantStreams.activeUnboundInvocationIds(botId, `${botId}:${viewId}`),
    )
    if (!sessionId) {
      const pendingFirst = firstSend.entryFor({ botId, viewId })
      if (pendingFirst?.invocationId) {
        invocationSet.add(pendingFirst.invocationId)
      }
    }
    const invocationIds = [...invocationSet]

    let runtimeAborted = false
    if (sessionId) {
      const run = currentRun(sessionId)
      if (run && isRuntimeRunActive(run.status)) {
        runtimeAborted = sendAbortControl(run.run_id, botId, sessionId)
      }
    }

    for (const invocationId of invocationIds) {
      clearConfirmationTimer(invocationId)
      const stream = assistantStreams.getAssistantStream(invocationId)
      const firstEntry = firstSend.entryForInvocation(invocationId)
      const awaitingRunAccept = !stream?.runId
      if (awaitingRunAccept) {
        activeWebSocket?.forget(invocationId)
      }
      const stopSent = runtimeAborted || abortRun(invocationId)
      if (firstEntry) {
        firstSend.finish(invocationId)
      }
      if (!awaitingRunAccept && options.awaitOutcome && stopSent && awaitStopOutcome(invocationId, abortError)) {
        continue
      }
      clearStopTimer(invocationId)
      assistantStreams.clearStopping(invocationId)
      assistantStreams.rejectAssistantStream(invocationId, abortError)
    }
  }

  async function settleStoppedSend(
    deps: SettleStoppedSendDeps,
    send: StoppedSendContext,
  ): Promise<SendMessageResult | null> {
    const { botId, targetSessionId, assistantTurn, userTurn, options } = send
    const turnId = (assistantTurn?.turnId || userTurn?.turnId || '').trim()
    const existingTranscript = targetSessionId
      ? deps.transcriptForTarget({ ...send.viewTarget, botId, sessionId: targetSessionId })
      : null
    const syncedAssistant = turnId
      ? existingTranscript?.findTurnByTurnId(turnId, 'assistant')
      : undefined
    const hasOutput = hasAssistantOutput(assistantTurn)
      || (syncedAssistant?.role === 'assistant' && hasAssistantOutput(syncedAssistant))

    if (!assistantTurn || !userTurn || hasOutput) {
      if (hasOutput && targetSessionId && (deps.currentSessionId() ?? '').trim() === targetSessionId) {
        deps.markSessionRead?.(targetSessionId)
      }
      return null
    }

    if (targetSessionId) {
      const priorSettledUserIds = new Set<string>()
      if (existingTranscript) {
        for (const msg of existingTranscript.messages) {
          if (msg.role !== 'user' || msg.settled !== true) continue
          const identity = msg.turnId?.trim() || messageIdentityId(msg)
          if (identity) priorSettledUserIds.add(identity)
        }
      }
      try {
        await deps.refreshCurrentSession(botId, targetSessionId)
        const transcript = deps.transcriptForTarget({ ...send.viewTarget, botId, sessionId: targetSessionId })
        const resolvedTurnId = (assistantTurn.turnId || userTurn.turnId || '').trim() || turnId
        const expectedText = send.text.trim()
        const expectedAttachments = send.attachments?.length ?? 0
        const matchedPersistedUser = resolvedTurnId
          ? transcript.findTurnByTurnId(resolvedTurnId, 'user')
          : transcript.messages.find((turn) => {
              if (turn.role !== 'user' || turn.settled !== true) return false
              const identity = turn.turnId?.trim() || messageIdentityId(turn)
              if (identity && priorSettledUserIds.has(identity)) return false
              if (send.firstSend) return true
              if (turn.text.trim() !== expectedText) return false
              return expectedAttachments === 0 || turn.attachments.length === expectedAttachments
            }) ?? null
        const keptUserTurn = Boolean(matchedPersistedUser)
        const stillStreaming = deps.isSessionStreaming?.(botId, targetSessionId) ?? false
        if (keptUserTurn || stillStreaming) {
          if (matchedPersistedUser && matchedPersistedUser !== userTurn && transcript.messages.includes(userTurn)) {
            transcript.removeFromView(userTurn)
          }
          const effectiveTurnId = resolvedTurnId || (matchedPersistedUser?.turnId?.trim() ?? '')
          const synced = effectiveTurnId ? transcript.findTurnByTurnId(effectiveTurnId, 'assistant') : undefined
          const hasPersistedAssistant = synced?.role === 'assistant' && hasAssistantOutput(synced)
          if (!hasPersistedAssistant && !stillStreaming) {
            deps.removeTurnFromSession(botId, targetSessionId, assistantTurn)
          }
          if ((deps.currentSessionId() ?? '').trim() === targetSessionId) {
            deps.markSessionRead?.(targetSessionId)
          }
          return null
        }
      } catch {
        return null
      }
    }

    deps.removeTurnFromSession(botId, targetSessionId, assistantTurn)
    deps.removeTurnFromSession(botId, targetSessionId, userTurn)
    const activeBotId = (deps.currentBotId() ?? '').trim()
    const onSession = (deps.currentSessionId() ?? '').trim() === targetSessionId
    if (send.firstSend && targetSessionId) {
      deps.removeUnreadSession?.(targetSessionId)
      await deps.cleanupFailedDeferredSession(botId, targetSessionId, send.composerScope)
    }
    options.onTurnAppendAborted?.()
    const restore = {
      restoreInput: send.text,
      restoreAttachments: send.attachments,
      restoreRequestedSkills: send.requestedSkills.map((item) => ({ ...item })),
    }
    if (options.restoreDraftOnFailure !== false && activeBotId === botId && (send.firstSend || onSession)) {
      deps.rememberStartupSendFailure?.({
        botId,
        sessionId: send.firstSend ? '' : targetSessionId,
        composerScope: send.composerScope,
        error: '',
        ...restore,
      })
    }
    return {
      ok: false,
      stage: 'startup',
      error: '',
      ...restore,
      composerScope: send.composerScope,
    }
  }

  function revealConfirmedFirstSend(invocationId: string, sourceBotId: string) {
    const entry = firstSend.entryForInvocation(invocationId)
    if (!entry || entry.revealed || !entry.sessionId || !entry.accepted) return
    const stream = assistantStreams.getAssistantStream(invocationId)
    const botId = (stream?.botId || sourceBotId || activeWebSocketBotId).trim()
    if (!botId || !firstSend.reveal(invocationId)) return
    clearConfirmationTimer(invocationId)
    promoteDraftTranscript(botId, entry.sessionId, invocationId)
    const promotedPayload = {
      botId,
      viewId: stream?.viewId || 'primary',
      sessionId: entry.sessionId,
      workdirId: entry.workdirId,
      invocationId,
    }
    firstSend.finish(invocationId)
    callbacks.onSessionPromoted?.(promotedPayload)
  }

  function beginFirstSend(params: {
    target: ChatViewTarget
    invocationId: string
    requestedWorkdirId?: string
    reveal: (sessionId: string) => void
    timeoutMs?: number
  }) {
    const invocationId = params.invocationId.trim()
    firstSend.begin(
      params.target,
      invocationId,
      params.requestedWorkdirId ?? '',
      params.reveal,
    )
    watchConfirmation(invocationId, params.timeoutMs)
    return () => {
      clearConfirmationTimer(invocationId)
      firstSend.finish(invocationId)
    }
  }

  function settleOperation(invocationId: string, outcome: 'accepted' | 'rejected' | 'unconfirmed') {
    const operation = pendingOperations.get(invocationId)
    if (!operation) return
    clearConfirmationTimer(invocationId)
    const onSettled = operation.onSettled
    if (outcome === 'unconfirmed') {
      // The server may already have admitted this replacement. Retain its identity,
      // but release the editor and its closure while waiting for a late receipt.
      operation.phase = 'unconfirmed'
      operation.onSettled = undefined
      callbacks.onUnconfirmed?.(operation.botId, operation.sessionId, invocationId)
    } else {
      pendingOperations.delete(invocationId)
    }
    onSettled?.(outcome === 'accepted')
    return operation
  }

  // Only a locally queued request is known to be unsent. Restore other
  // unconfirmed messages with a warning and never replay them here.
  function finishUnconfirmed(invocationId: string) {
    clearConfirmationTimer(invocationId)
    const operation = pendingOperations.get(invocationId)
    if (operation) {
      const state = activeWebSocketBotId === operation.botId ? activeWebSocket?.forget(invocationId) : undefined
      // A locally queued replay says nothing about the earlier dispatch.
      const unsent = state === 'queued' && operation.phase === 'pending'
      settleOperation(invocationId, unsent ? 'rejected' : 'unconfirmed')
      if (unsent) callbacks.onShowError?.(getMessages().chat_tools_userInputConnectionLost(), operation)
      return
    }
    const stream = assistantStreams.getAssistantStream(invocationId)
    if (stream) {
      const state = activeWebSocketBotId === stream.botId ? activeWebSocket?.forget(invocationId) : undefined
      const error = state === 'queued'
        ? new StreamFailureError(getMessages().chat_tools_userInputConnectionLost(), 'startup')
        : sendOutcomeUnknownError()
      assistantStreams.rejectAssistantStream(invocationId, error)
    }
    firstSend.finish(invocationId)
  }

  function watchConfirmation(invocationId: string, timeoutMs = FIRST_SEND_CONFIRM_TIMEOUT_MS, replayBound = false) {
    clearConfirmationTimer(invocationId)
    const finish = () => finishUnconfirmed(invocationId)
    const timer = setTimeout(finish, timeoutMs)
    // The user can accept a reload while a reconnect is still pending.
    // pagehide runs only on departure, not when the user cancels the prompt.
    const release = pendingOperations.has(invocationId) ? undefined : onPageHide(finish)
    confirmationTimers.set(invocationId, {
      cancel() {
        clearTimeout(timer)
        release?.()
      },
      replay: replayBound ? 'bound' : 'none',
    })
  }

  function handleSessionCreated(
    event: { invocation_id?: string; session_id?: string; workdir_id?: string },
    sourceBotId = '',
  ) {
    const invocationId = String(event.invocation_id ?? '').trim()
    const eventSessionId = String(event.session_id ?? '').trim()
    if (!invocationId || !eventSessionId) return

    const pending = assistantStreams.getAssistantStream(invocationId)
    if (!pending) {
      replayDeferredAbort(invocationId, eventSessionId)
      return
    }
    if (pending.runId && pending.sessionId === eventSessionId && !firstSend.isAwaitingConfirmation(invocationId)) return
    const botId = (pending.botId || sourceBotId || activeWebSocketBotId).trim()
    if (!botId) return

    const sessionId = assistantStreams.recordCreatedSession(invocationId, eventSessionId) || eventSessionId
    const requestedWorkdirId = firstSend.requestedWorkdirFor(invocationId)
    const actualWorkdirId = String(event.workdir_id ?? '').trim()
    if (requestedWorkdirId && actualWorkdirId !== requestedWorkdirId) {
      clearConfirmationTimer(invocationId)
      if (activeWebSocketBotId === botId) {
        activeWebSocket?.forget(invocationId)
      }
      abortRun(invocationId)
      callbacks.onWorkdirMismatch?.({ botId, sessionId, invocationId })
      assistantStreams.rejectAssistantStream(
        invocationId,
        new StreamFailureError('Session workdir does not match requested workdir.', 'startup', event),
      )
      firstSend.finish(invocationId)
      return
    }

    firstSend.admit(invocationId, sessionId, actualWorkdirId)
    if (activeWebSocketBotId === botId) {
      activeWebSocket?.bindSession(invocationId, sessionId)
    }
    replayDeferredAbort(invocationId, sessionId)

    if (firstSend.isAwaitingConfirmation(invocationId)) {
      revealConfirmedFirstSend(invocationId, botId)
      return
    }
    promoteDraftTranscript(botId, sessionId, invocationId)
    callbacks.onSessionPromoted?.({
      botId,
      viewId: pending.viewId || 'primary',
      sessionId,
      workdirId: actualWorkdirId,
      invocationId,
    })
  }

  function applyProjectionChange(
    botId: string,
    sessionId: string,
    change: RuntimeProjectionChange,
  ) {
    const transcript = getTranscript(botId, sessionId)
    const previousRun = change.previous.currentRunView
    const run = change.current.currentRunView
    if (run?.configuration_only || (!run && previousRun?.configuration_only)) {
      decisions.observeRun(sessionId, run)
      return
    }

    const isReconnectSnapshot = change.event.type === 'runtime_snapshot' && change.reconnected === true
    let refreshedMessages = false

    const confirmedId = run?.invocation_id?.trim()
    if (confirmedId && !firstSend.isAwaitingConfirmation(confirmedId)
      && (confirmationTimers.has(confirmedId) || pendingOperations.has(confirmedId))) {
      settleOperation(confirmedId, 'accepted')
      clearConfirmationTimer(confirmedId)
      if (activeWebSocketBotId === botId) activeWebSocket?.forget(confirmedId)
    }
    const activeStreams = assistantStreams.assistantStreamsForSession(botId, sessionId)
    if (isReconnectSnapshot && run && isRuntimeRunActive(run.status)) {
      for (const stream of activeStreams) {
        reattachTurnToSession(botId, sessionId, stream.assistantTurn)
      }
    }

    const needsResync = Boolean(transcript && !transcript.applyRuntimeTranscript(change.current.transcript))
    decisions.observeRun(sessionId, run)

    const prevSteerSignature = (previousRun?.steer_turns ?? [])
      .map((turn) => `${turn.item_id}:${turn.status}:${turn.turn_id ?? ''}`)
      .join('|')
    const nextSteerSignature = (run?.steer_turns ?? [])
      .map((turn) => `${turn.item_id}:${turn.status}:${turn.turn_id ?? ''}`)
      .join('|')
    const steerChanged = prevSteerSignature !== nextSteerSignature
    callbacks.onSessionRunChange?.(botId, sessionId, run ?? null, previousRun ?? null, { steerChanged })

    const wasActive = Boolean(previousRun && isRuntimeRunActive(previousRun.status))
    const isActive = Boolean(run && isRuntimeRunActive(run.status))
    if (wasActive && !isActive && previousRun) {
      callbacks.onTurnEnded?.(botId, sessionId, previousRun, run ?? null)
    }

    if (!run) {
      let resolvedStaleStream = false
      if (previousRun) {
        const invId = assistantStreams.invocationIdForEvent({
          run_id: previousRun.run_id,
          session_id: sessionId,
        })
        if (invId && assistantStreams.getAssistantStream(invId)) {
          clearStopTimer(invId)
          assistantStreams.resolveAssistantStream(invId)
          resolvedStaleStream = true
        }
      }
      if (change.event.type === 'runtime_snapshot') {
        for (const stream of activeStreams) {
          if (!stream.runId) continue
          clearStopTimer(stream.invocationId)
          assistantStreams.resolveAssistantStream(stream.invocationId)
          resolvedStaleStream = true
        }
      }
      if ((previousRun || resolvedStaleStream) && callbacks.onRefreshSession) {
        refreshedMessages = true
        void callbacks.onRefreshSession(botId, sessionId).catch(() => {})
      }
      if (isReconnectSnapshot) {
        callbacks.onRuntimeSnapshotReconnected?.(botId, sessionId, {
          hasActiveRun: false,
          alreadyRefreshedMessages: refreshedMessages,
        })
      }
      return
    }

    if (needsResync && isActive && callbacks.onRefreshSession) {
      refreshedMessages = true
      void callbacks.onRefreshSession(botId, sessionId).catch(() => {})
    }
    if (isActive) {
      if (isReconnectSnapshot) {
        callbacks.onRuntimeSnapshotReconnected?.(botId, sessionId, {
          hasActiveRun: true,
          alreadyRefreshedMessages: refreshedMessages,
        })
      }
      return
    }

    const invocationId = run.invocation_id?.trim()
      || assistantStreams.invocationIdForEvent({ run_id: run.run_id, session_id: sessionId })
    const pending = invocationId ? assistantStreams.getAssistantStream(invocationId) : undefined
    if (pending) {
      clearStopTimer(invocationId)
      if (run.status === 'completed') {
        assistantStreams.resolveAssistantStream(invocationId)
      } else if (run.status === 'aborted') {
        const err = new Error('aborted')
        err.name = 'AbortError'
        assistantStreams.rejectAssistantStream(invocationId, err)
      } else {
        const errorText = (run as { error?: string }).error || 'Run failed'
        assistantStreams.rejectAssistantStream(
          invocationId,
          new StreamFailureError(errorText, 'stream', run),
        )
      }
    }
    if ((pending || wasActive) && callbacks.onRefreshSession) {
      refreshedMessages = true
      void callbacks.onRefreshSession(botId, sessionId).catch(() => {})
    }
    if (isReconnectSnapshot) {
      callbacks.onRuntimeSnapshotReconnected?.(botId, sessionId, {
        hasActiveRun: false,
        alreadyRefreshedMessages: refreshedMessages,
      })
    }
  }

  function handleWebSocketEvent(event: WSStreamEvent, sourceBotId = '') {
    if (isRuntimeEvent(event)) {
      runtimeClient.handleEvent(event)
      return
    }
    if (event.type === 'control_ack') {
      decisions.handleControlAck(event as unknown as UIControlAckEvent)
      return
    }
    if (event.type === 'session_created') {
      handleSessionCreated(
        event as { invocation_id?: string; session_id?: string; workdir_id?: string },
        sourceBotId,
      )
      return
    }
    if (event.type === 'model_preference_settled') {
      assistantStreams.settleModelPreference(event as { invocation_id?: string })
      return
    }
    if (event.type === 'run_accepted') {
      const invocationId = String(event.invocation_id ?? '').trim()
      const turnId = String(event.turn_id ?? '').trim()
      const runId = String(event.run_id ?? '').trim()
      const sessionId = String(event.session_id ?? '').trim()
      settleOperation(invocationId, turnId ? 'accepted' : 'unconfirmed')
      if (!invocationId || !turnId) {
        if (invocationId && assistantStreams.getAssistantStream(invocationId)) {
          assistantStreams.rejectAssistantStream(invocationId, sendOutcomeUnknownError())
        }
        return
      }
      if (!firstSend.isAwaitingConfirmation(invocationId)) clearConfirmationTimer(invocationId)
      const accepted = assistantStreams.bindRunId(invocationId, runId, turnId)
      const first = firstSend.entryForInvocation(invocationId)
      // A valid acceptance also names the session. A requested workdir still
      // needs the separate session_created receipt to verify its binding.
      if (accepted && sessionId && first && !first.sessionId && !first.requestedWorkdirId) {
        handleSessionCreated({ invocation_id: invocationId, session_id: sessionId }, sourceBotId)
      }
      firstSend.accept(invocationId)
      revealConfirmedFirstSend(invocationId, sourceBotId)

      const botId = (accepted?.botId || sourceBotId || activeWebSocketBotId).trim()
      if (sessionId && botId) {
        if (!assistantStreams.getAssistantStream(invocationId)) {
          removeOptimisticTurnsForInvocation(botId, DRAFT_SESSION_KEY, invocationId)
          callbacks.onLateAcceptance?.(botId, sessionId, invocationId)
        }
        const transcript = getTranscript(botId, sessionId)
        transcript?.bindRuntimeTurn(
          invocationId,
          turnId,
          runId,
          typeof event.turn_position === 'number' ? event.turn_position : undefined,
        )
      }
      if (accepted?.abortRequested) {
        if (sessionId) {
          sendAbortControl(runId, botId, sessionId)
        } else {
          deferredAbortByInvocation.set(invocationId, { runId, botId })
        }
      }
      return
    }
    if (event.type === 'run_rejected') {
      const invocationId = String(event.invocation_id ?? '').trim()
      const operation = settleOperation(invocationId, 'rejected')
      const pending = invocationId ? assistantStreams.getAssistantStream(invocationId) : undefined
      const message = resolveWsEventMessage(event, 'Run rejected.')
      if (!pending) {
        const resolvedBotId = operation?.botId || sourceBotId || activeWebSocketBotId
        const resolvedSessionId = operation?.sessionId || String(event.session_id ?? '').trim()
        callbacks.onShowError?.(
          message,
          { botId: resolvedBotId || undefined, sessionId: resolvedSessionId || undefined },
          event,
        )
        return
      }
      if (!hasAssistantOutput(pending.assistantTurn)) {
        removeTurnFromSession(pending.botId, pending.sessionId, pending.assistantTurn)
      }
      assistantStreams.rejectAssistantStream(
        invocationId,
        refusalOf(invocationId, new StreamFailureError(message, 'startup', event)),
      )
      firstSend.finish(invocationId)
      return
    }
    if (event.type === 'command_result' || event.type === 'command_error') {
      const invocationId = String(event.invocation_id ?? '').trim()
      const pending = invocationId ? assistantStreams.getAssistantStream(invocationId) : undefined
      callbacks.onCommandEvent?.(event, {
        botId: pending?.botId || sourceBotId || activeWebSocketBotId,
        sessionId: String(event.session_id ?? pending?.sessionId ?? ''),
        composerScope: pending?.composerScope || String(event.composer_scope ?? ''),
      })
      if (event.type === 'command_result' && event.terminal !== false && invocationId && pending) {
        clearConfirmationTimer(invocationId)
        removeOptimisticTurnsForInvocation(pending.botId, pending.sessionId, invocationId)
        removeTurnFromSession(pending.botId, pending.sessionId, pending.assistantTurn)
        assistantStreams.discardAssistantStream(invocationId)
        firstSend.finish(invocationId)
        return
      }
      if (event.type === 'command_error' && invocationId && pending) {
        const message = resolveWsEventMessage(event, 'Command failed.')
        if (!hasAssistantOutput(pending.assistantTurn)) {
          removeTurnFromSession(pending.botId, pending.sessionId, pending.assistantTurn)
        }
        assistantStreams.rejectAssistantStream(
          invocationId,
          refusalOf(invocationId, new StreamFailureError(message, 'startup', event)),
        )
        firstSend.finish(invocationId)
      }
      return
    }
    if (event.type === 'error') {
      const invocationId = assistantStreams.invocationIdForEvent(event as {
        invocation_id?: string
        run_id?: string
        session_id?: string
      })
      const operation = invocationId ? settleOperation(invocationId, 'rejected') : undefined
      const pending = invocationId ? assistantStreams.getAssistantStream(invocationId) : undefined
      const message = resolveWsEventMessage(event, 'Stream error.')
      if (!pending) {
        const resolvedBotId = operation?.botId || sourceBotId || activeWebSocketBotId
        const resolvedSessionId = operation?.sessionId || String(event.session_id ?? '').trim()
        const runId = typeof event.run_id === 'string' ? event.run_id.trim() : ''
        // A late WS error frame for a run already accepted/settled by runtime_delta
        // belongs in the transcript error block rather than a duplicate composer banner.
        if (!operation && runId) {
          if (resolvedBotId && resolvedSessionId) {
            const transcript = getTranscript(resolvedBotId, resolvedSessionId)
            const { requestId: request_id, traceId: trace_id } = apiErrorCorrelation(event)
            const rawArgs = (event as { args?: unknown }).args
            const argsRecord = rawArgs && typeof rawArgs === 'object' && !Array.isArray(rawArgs)
              ? (rawArgs as Record<string, unknown>)
              : undefined
            transcript?.fillRunErrorDetails(runId, {
              code: wsFrameErrorCode(event) || undefined,
              content: message,
              args: stringRecord(argsRecord),
              request_id,
              trace_id,
            })
          }
          return
        }
        callbacks.onShowError?.(
          message,
          { botId: resolvedBotId || undefined, sessionId: resolvedSessionId || undefined },
          event,
        )
        return
      }
      const stage = failureStage(
        pending.assistantTurn,
        pending.replacesTurn,
        hasAssistantOutput(pending.assistantTurn),
      )
      const acceptedWithCode = Boolean(pending.assistantTurn.runtimeRunId?.trim())
        && Boolean(wsFrameErrorCode(event))
      if (stage === 'startup' && !hasAssistantOutput(pending.assistantTurn) && !acceptedWithCode) {
        removeTurnFromSession(pending.botId, pending.sessionId, pending.assistantTurn)
      }
      assistantStreams.rejectAssistantStream(
        invocationId,
        refusalOf(invocationId, new StreamFailureError(message, stage, event)),
      )
      firstSend.finish(invocationId)
      if (stage === 'stream' && pending.sessionId && callbacks.onRefreshSession) {
        void callbacks.onRefreshSession(pending.botId, pending.sessionId).catch(() => {})
      }
    }
  }

  function handleWebSocketClosed(botId: string, reconnecting = true) {
    const bid = botId.trim()
    for (const [invocationId, pending] of confirmationTimers) {
      const entry = firstSend.entryForInvocation(invocationId)
      const stream = assistantStreams.getAssistantStream(invocationId)
      if (stream && stream.botId && stream.botId !== bid) continue
      // The transport retains the original payload and invocation id. The
      // server deduplicates ordinary turns within a known session only.
      if (reconnecting && pending.replay !== 'none' && stream?.sessionId) {
        pending.replay = 'retried'
      } else if (!reconnecting || !entry?.sessionId) {
        finishUnconfirmed(invocationId)
      } else {
        // After `session_created`: bind the session id and mark resent so any subsequent refusal is outcomeUnknown.
        activeWebSocket?.bindSession(invocationId, entry.sessionId)
        firstSend.markResent(invocationId)
      }
    }
  }

  function syncRuntimeSubscriptionsForBot(botId: string) {
    const bid = botId.trim()
    for (const conn of sessionRuntimeConnections.values()) {
      if (conn.botId !== bid) {
        runtimeClient.unsubscribe(conn.sessionId)
      }
    }
    if (!bid) return
    for (const conn of sessionRuntimeConnections.values()) {
      if (conn.botId === bid) {
        runtimeClient.subscribe(conn.sessionId)
      }
    }
  }

  function stopWebSocket() {
    webSocketGeneration += 1
    const socket = activeWebSocket
    const prevBotId = activeWebSocketBotId
    if (prevBotId) handleWebSocketClosed(prevBotId, false)
    activeWebSocket = null
    activeWebSocketBotId = ''
    runtimeClient.onDisconnected()
    livePrompts.clear()
    socket?.close()
    if (prevBotId) {
      callbacks.onWebSocketConnectionChange?.(prevBotId, false)
    }
  }

  function startWebSocket(botId: string, options?: ConnectChatWebSocketOptions): ChatWebSocket {
    const bid = botId.trim()
    stopWebSocket()
    const generation = webSocketGeneration
    activeWebSocketBotId = bid
    syncRuntimeSubscriptionsForBot(bid)
    const socket = connectWs(
      bid,
      (event) => {
        if (generation !== webSocketGeneration || activeWebSocketBotId !== bid) return
        handleWebSocketEvent(event, bid)
      },
      options,
    )
    socket.onOpen = () => {
      if (generation !== webSocketGeneration || activeWebSocketBotId !== bid) return
      runtimeClient.onConnected()
      callbacks.onWebSocketConnectionChange?.(bid, true)
    }
    socket.onClose = () => {
      if (generation !== webSocketGeneration || activeWebSocketBotId !== bid) return
      runtimeClient.onDisconnected()
      livePrompts.clear()
      handleWebSocketClosed(bid, socket.reconnecting)
      callbacks.onWebSocketConnectionChange?.(bid, false)
    }
    activeWebSocket = socket
    callbacks.onWebSocketConnectionChange?.(bid, socket.connected)
    if (socket.connected) runtimeClient.onConnected()
    return socket
  }

  function ensureWebSocket(botId: string): boolean {
    const bid = botId.trim()
    if (!bid) return false
    if (!activeWebSocket || activeWebSocketBotId !== bid) {
      startWebSocket(bid)
    }
    return activeWebSocket !== null
  }

  function sendWebSocketMessage(botId: string, message: WSClientMessage, onSettled?: (accepted: boolean) => void): boolean {
    if (!ensureWebSocket(botId)) return false
    if (message.type === 'edit_message' || message.type === 'retry_message') {
      let inv = message.invocation_id.trim()
      const bid = botId.trim()
      const sid = message.session_id.trim()
      const turnId = message.turn_id.trim()
      const text = message.type === 'edit_message' ? message.text?.trim() : undefined
      const prior = pendingOperationFor(bid, sid)
      if (!inv || (prior && prior[1].phase !== 'unconfirmed')) return false
      let phase: PendingWsOperation['phase'] = 'pending'
      if (prior) {
        const [id, op] = prior
        if (op.kind === message.type && op.turnId === turnId && op.text === text) {
          inv = id
          phase = 'replaying'
          message = { ...message, invocation_id: id }
        }
        pendingOperations.delete(id)
      }
      pendingOperations.set(inv, { botId: bid, sessionId: sid, kind: message.type, turnId, text, phase, onSettled })
      watchConfirmation(inv)
    }
    if (message.type === 'message' && message.session_id && assistantStreams.getAssistantStream(message.invocation_id)) {
      // Slash commands may execute outside the session run ledger.
      watchConfirmation(message.invocation_id, FIRST_SEND_CONFIRM_TIMEOUT_MS, !message.text?.trimStart().startsWith('/'))
    }
    activeWebSocket!.send(message)
    return true
  }

  function stopActivityStream() {
    if (activeActivityHandle) {
      activeActivityHandle.close()
      activeActivityHandle = null
    }
    if (activeActivityBotId) {
      activityCoverage.set(activeActivityBotId, false)
      activeActivityBotId = ''
    }
  }

  function startActivityStream(
    botId: string,
    options: Partial<ConnectBotActivityOptions> = {},
  ): BotActivityStreamHandle {
    const bid = botId.trim()
    stopActivityStream()
    activeActivityBotId = bid
    activityCoverage.set(bid, false)
    const handle = connectActivity(bid, {
      ...options,
      onEvent: (event) => {
        options.onEvent?.(event)
        callbacks.onActivityEvent?.(bid, event)
      },
      onCoverageChange: (covered) => {
        activityCoverage.set(bid, covered)
        options.onCoverageChange?.(covered)
        callbacks.onActivityCoverageChange?.(bid, covered)
      },
    })
    activeActivityHandle = handle
    return handle
  }

  function isActivityCovered(botId: string): boolean {
    return activityCoverage.get(botId.trim()) === true
  }

  function startSessionRuntime(botId: string, sessionId: string) {
    const bid = botId.trim()
    const sid = sessionId.trim()
    if (!bid || !sid) return
    const key = sessionRuntimeKey(bid, sid)
    if (!sessionRuntimeConnections.has(key)) {
      const alreadyPrepared = preCommittedHistory.delete(key)
      let resolveInitialSnapshot: (() => void) | null = null
      const initialSnapshotReady = alreadyPrepared
        ? Promise.resolve()
        : new Promise<void>((resolve) => {
            resolveInitialSnapshot = resolve
          })
      sessionRuntimeConnections.set(key, {
        botId: bid,
        sessionId: sid,
        prepared: alreadyPrepared,
        pending: [],
        initialSnapshotReady,
        resolveInitialSnapshot,
      })
    }
    if (!activeWebSocketBotId || activeWebSocketBotId === bid) {
      runtimeClient.subscribe(sid)
    }
  }

  function stopSessionRuntime(botId: string, sessionId: string) {
    const bid = botId.trim()
    const sid = sessionId.trim()
    if (!bid || !sid) return
    const key = sessionRuntimeKey(bid, sid)
    preCommittedHistory.delete(key)
    const conn = sessionRuntimeConnections.get(key)
    conn?.resolveInitialSnapshot?.()
    sessionRuntimeConnections.delete(key)
    livePrompts.update(sid, null)
    if (!activeWebSocketBotId || activeWebSocketBotId === bid) {
      runtimeClient.unsubscribe(sid)
    }
  }

  async function commitInitialHistory(
    botId: string,
    sessionId: string,
    applyHistory: () => void,
    waitMs = INITIAL_SNAPSHOT_WAIT_MS,
  ): Promise<void> {
    const bid = botId.trim()
    const sid = sessionId.trim()
    if (!bid || !sid) {
      applyHistory()
      return
    }
    const key = sessionRuntimeKey(bid, sid)
    const connection = sessionRuntimeConnections.get(key)
    if (!connection) {
      applyHistory()
      preCommittedHistory.add(key)
      return
    }
    if (!connection.prepared && connection.resolveInitialSnapshot) {
      let timer: ReturnType<typeof setTimeout> | null = null
      try {
        await Promise.race([
          connection.initialSnapshotReady,
          new Promise<void>((resolve) => {
            timer = setTimeout(resolve, waitMs)
          }),
        ])
      } finally {
        if (timer) clearTimeout(timer)
      }
      // Abort commit if the session runtime was stopped or replaced while awaiting snapshot.
      if (sessionRuntimeConnections.get(key) !== connection) return
    }
    // Atomic synchronous commit: apply DB history + buffered runtime projections without yielding.
    applyHistory()
    connection.prepared = true
    connection.resolveInitialSnapshot = null
    const buffered = connection.pending.splice(0, connection.pending.length)
    for (const change of buffered) {
      applyProjectionChange(bid, sid, change)
    }
  }

  function reset() {
    for (const pending of confirmationTimers.values()) pending.cancel()
    confirmationTimers.clear()
    for (const timer of stopTimers.values()) clearTimeout(timer)
    stopTimers.clear()
    stopWebSocket()
    stopActivityStream()
    for (const conn of sessionRuntimeConnections.values()) {
      conn.resolveInitialSnapshot?.()
    }
    sessionRuntimeConnections.clear()
    preCommittedHistory.clear()
    deferredAbortByInvocation.clear()
    for (const id of pendingOperations.keys()) settleOperation(id, 'rejected')
    activityCoverage.clear()
    const abortError = new Error('reset')
    abortError.name = 'AbortError'
    assistantStreams.rejectAllStreams(abortError)
    firstSend.reset()
    decisions.reset()
    questionDrafts.reset()
    runtimeClient.reset()
    transcripts.clear()
  }

  return {
    assistantStreams,
    firstSend,
    decisions,
    livePrompts,
    runtimeClient,
    getOrCreateTranscript,
    getTranscript,
    clearBotTranscripts,
    finishAssistantTurn,
    finalizeStreamFailure,
    removeTurnFromSession,
    reattachTurnToSession,
    startWebSocket,
    stopWebSocket,
    ensureWebSocket,
    sendWebSocketMessage,
    startActivityStream,
    stopActivityStream,
    isActivityCovered,
    startSessionRuntime,
    stopSessionRuntime,
    commitInitialHistory,
    beginFirstSend,
    refusalOf,
    abortRun,
    abort,
    awaitStopOutcome,
    settleStoppedSend,
    handleWebSocketEvent,
    handleWebSocketClosed,
    currentRun,
    projection: runtimeClient.projection,
    hasDeferredAbort: (invocationId) => deferredAbortByInvocation.has(invocationId.trim()),
    // A different session may now be visible while this engine still owns
    // unacknowledged sends and unfinished edits from earlier conversations.
    hasPendingChanges: () => confirmationTimers.size > 0 || [...transcripts.values()].some(hasUnsavedMessageEdits),
    reset,
  }
}

export type ChatScopeError = string | { unconfirmedInvocationId: string }

// The desktop and compact shells remount the composer. Keep execution choices
// for the active view only, never in browser storage or across session changes.
export interface ComposerSelection {
  readonly scope: string
  readonly folderId?: string
  readonly folderTargetId?: string
  readonly targetId?: string
  readonly agentId?: string | null
  readonly configs?: Record<string, {
    modelId: string
    reasoningEffort: string
    permissionMode: string
    planMode: boolean
  }>
}

interface PromotedComputer {
  botId: string
  sessionId: string
  viewId: string
  targetId: string
}

export interface ChatRuntimeStoreState {
  promotedComputer: PromotedComputer | null
  rememberPromotedComputer: (computer: PromotedComputer) => void
  composerSelection: ComposerSelection | null
  updateComposerSelection: (scope: string, patch: Partial<Omit<ComposerSelection, 'scope'>>) => void
  activeBotId: string | null
  activeSessionId: string | null
  focusedViewId: string
  wsConnected: boolean
  activityCoveredByBot: Record<string, boolean>
  activeRunsBySession: Record<string, RuntimeCurrentRunView | null>
  queueVersionBySession: Record<string, number>
  commandEventsByScope: Record<string, CommandEventRecord | null>
  errorBannerByScope: Record<string, ChatScopeError | null>
  setActiveTarget: (botId: string | null, sessionId: string | null, viewId?: string, scope?: string) => void
  setWsConnected: (connected: boolean) => void
  setActivityCovered: (botId: string, covered: boolean) => void
  setSessionRun: (sessionId: string, run: RuntimeCurrentRunView | null) => void
  bumpQueueVersion: (sessionId: string) => void
  setCommandEvent: (scopeKey: string, record: CommandEventRecord | null) => void
  setErrorBanner: (scopeKey: string, message: ChatScopeError | null) => void
  reset: () => void
}

const INITIAL_STORE_STATE = {
  promotedComputer: null as PromotedComputer | null,
  composerSelection: null as ComposerSelection | null,
  activeBotId: null as string | null,
  activeSessionId: null as string | null,
  focusedViewId: 'primary',
  wsConnected: false,
  activityCoveredByBot: {} as Record<string, boolean>,
  activeRunsBySession: {} as Record<string, RuntimeCurrentRunView | null>,
  queueVersionBySession: {} as Record<string, number>,
  commandEventsByScope: {} as Record<string, CommandEventRecord | null>,
  errorBannerByScope: {} as Record<string, ChatScopeError | null>,
}

export const useChatRuntimeStore = create<ChatRuntimeStoreState>((set) => ({
  ...INITIAL_STORE_STATE,
  rememberPromotedComputer: (computer) => set({ promotedComputer: computer }),
  updateComposerSelection: (scope, patch) =>
    set((state) => state.composerSelection?.scope === scope
      ? { composerSelection: { ...state.composerSelection, ...patch } }
      : state),
  setActiveTarget: (botId, sessionId, viewId, scope) =>
    set((state) => ({
      composerSelection: scope && botId
        ? state.composerSelection?.scope === scope ? state.composerSelection : { scope }
        : null,
      promotedComputer: state.promotedComputer?.botId === botId
        && state.promotedComputer.sessionId === sessionId
        && state.promotedComputer.viewId === (viewId ?? state.focusedViewId)
        ? state.promotedComputer
        : null,
      activeBotId: botId,
      activeSessionId: sessionId,
      focusedViewId: viewId ?? state.focusedViewId,
    })),
  setWsConnected: (wsConnected) => set({ wsConnected }),
  setActivityCovered: (botId, covered) =>
    set((state) => {
      const id = botId.trim()
      if (!id || state.activityCoveredByBot[id] === covered) return state
      return {
        activityCoveredByBot: {
          ...state.activityCoveredByBot,
          [id]: covered,
        },
      }
    }),
  setSessionRun: (sessionId, run) =>
    set((state) => {
      const sid = sessionId.trim()
      if (!sid) return state
      const prev = state.activeRunsBySession[sid] ?? null
      if (
        prev === run
        || (
          prev !== null
          && run !== null
          && prev.run_id === run.run_id
          && prev.status === run.status
          && prev.invocation_id === run.invocation_id
          && prev.started_at === run.started_at
          && prev.updated_at === run.updated_at
          && prev.error_code === run.error_code
          && prev.retry?.attempt === run.retry?.attempt
          && prev.retry?.retry_at === run.retry?.retry_at
          && (prev.steer_turns?.length ?? 0) === (run.steer_turns?.length ?? 0)
        )
      ) {
        return state
      }
      return {
        activeRunsBySession: {
          ...state.activeRunsBySession,
          [sid]: run,
        },
      }
    }),
  bumpQueueVersion: (sessionId) =>
    set((state) => {
      const sid = sessionId.trim()
      if (!sid) return state
      return {
        queueVersionBySession: {
          ...state.queueVersionBySession,
          [sid]: (state.queueVersionBySession[sid] ?? 0) + 1,
        },
      }
    }),
  setCommandEvent: (scopeKey, record) =>
    set((state) => {
      const key = scopeKey.trim()
      if (!key) return state
      if (record === null) {
        if (!(key in state.commandEventsByScope)) return state
        const next = { ...state.commandEventsByScope }
        delete next[key]
        return { commandEventsByScope: next }
      }
      return {
        commandEventsByScope: {
          ...state.commandEventsByScope,
          [key]: record,
        },
      }
    }),
  setErrorBanner: (scopeKey, message) =>
    set((state) => {
      const key = scopeKey.trim()
      if (!key) return state
      if (!message) {
        if (!(key in state.errorBannerByScope)) return state
        const next = { ...state.errorBannerByScope }
        delete next[key]
        return { errorBannerByScope: next }
      }
      return {
        errorBannerByScope: {
          ...state.errorBannerByScope,
          [key]: message,
        },
      }
    }),
  reset: () => set({ ...INITIAL_STORE_STATE }),
}))

const registeredEngines = new Set<ChatRuntimeEngine>()

export function registerChatRuntimeEngine(engine: ChatRuntimeEngine): () => void {
  registeredEngines.add(engine)
  return () => {
    registeredEngines.delete(engine)
  }
}

export function resetAllChatRuntimeState(): void {
  for (const engine of registeredEngines) {
    engine.reset()
  }
  useChatRuntimeStore.getState().reset()
}

registerSessionResetHook('chat-runtime-store', () => {
  resetAllChatRuntimeState()
})

registerTeamSwitchHook('chat-runtime-store', () => {
  resetAllChatRuntimeState()
})
