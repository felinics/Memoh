import type {
  ChatAttachment,
  FetchMessagesOptions,
  UITurn,
} from './protocol-types'
import {
  messageIdentityId,
  nextId,
  stringRecord,
} from './normalize'
import type {
  ChatAssistantTurn,
  ChatMessage,
  ChatUserTurn,
} from './types'
import type { RuntimeTranscriptSlice } from './runtime-projection'
import { createTranscriptHistory } from './transcript-history'
import { createTranscriptDecisions } from './transcript-decisions'
import { findTurnByTurnId as findTurnByTurnIdInMessages } from './transcript-queries'
import {
  admissibleRuntimeTurns,
  fillTurnErrorDetails,
  insertRuntimeTurns,
  markRuntimeTurn,
  reconcileRuntimeTurns,
  type ErrorDetails,
} from './runtime-transcript-merge'

export interface TranscriptSnapshot {
  readonly messages: readonly ChatMessage[]
  readonly visibleMessages: readonly ChatMessage[]
  readonly loadingOlder: boolean
  readonly loadOlderFailed: boolean
  readonly hasMoreOlder: boolean
  readonly hasLoadedOlder: boolean
}

export interface TranscriptDeps {
  getCurrentBotId: () => string | null
  getSessionId: () => string | null
  fetchMessages: (botId: string, sessionId: string, options?: FetchMessagesOptions) => Promise<UITurn[]>
  getCurrentUserId?: () => string | undefined
  isTurnRuntimeOwned?: (sessionId: string, turnId: string) => boolean
  parseStreamError?: (error: Error) => ErrorDetails
  onLoadOlderError?: (error: unknown) => void
  onChange?: () => void
}

function defaultParseStreamError(error: Error): ErrorDetails {
  const rec = error as Error & {
    code?: unknown
    args?: Record<string, unknown>
    requestId?: unknown
    request_id?: unknown
    traceId?: unknown
    trace_id?: unknown
    details?: { code?: unknown, args?: Record<string, unknown> }
  }
  const code = typeof rec.code === 'string' && rec.code.trim()
    ? rec.code.trim()
    : typeof rec.details?.code === 'string' && rec.details.code.trim()
      ? rec.details.code.trim()
      : undefined
  const args = stringRecord(rec.args ?? rec.details?.args)
  const requestId = typeof rec.requestId === 'string' && rec.requestId.trim()
    ? rec.requestId.trim()
    : typeof rec.request_id === 'string' && rec.request_id.trim()
      ? rec.request_id.trim()
      : undefined
  const traceId = typeof rec.traceId === 'string' && rec.traceId.trim()
    ? rec.traceId.trim()
    : typeof rec.trace_id === 'string' && rec.trace_id.trim()
      ? rec.trace_id.trim()
      : undefined
  return {
    code,
    content: error.message.trim(),
    args,
    request_id: requestId,
    trace_id: traceId,
  }
}

// An active tool gets its arguments and progress after the initial placeholder.
// These payloads are not encoded in the turn fingerprint.
function sameToolPayloads(turn: ChatMessage, cached: ChatMessage): boolean {
  if (turn.role !== 'assistant' || cached.role !== 'assistant') return true
  for (const [index, block] of turn.messages.entries()) {
    if (block.type !== 'tool') continue
    const previous = cached.messages[index]
    if (previous?.type !== 'tool' || !Object.is(block.input, previous.input)) return false
    const next = block.progress
    const prior = previous.progress
    if (next === prior) continue
    if (!next || !prior || next.length !== prior.length) return false
    if (next.some((value, i) => !Object.is(value, prior[i]))) return false
  }
  return true
}

export const TRANSCRIPT_PAGE_SIZE = 100

/**
 * Pure TypeScript transcript state machine owning one session view and every
 * mutation of that view (history load/pagination, live runtime projection
 * merge, optimistic send/rollback, and decision mutations).
 */
export function createTranscriptController({
  getCurrentBotId,
  getSessionId,
  fetchMessages,
  getCurrentUserId,
  isTurnRuntimeOwned,
  parseStreamError = defaultParseStreamError,
  onLoadOlderError,
  onChange,
}: TranscriptDeps) {
  const messages: ChatMessage[] = []
  let olderStatus: 'idle' | 'loading' | 'failed' = 'idle'
  let hasMoreOlderState = true
  let hasLoadedOlderState = false

  const listeners = new Set<() => void>()
  const snapshotTurnCache = new WeakMap<ChatMessage, { fp: string; cloned: ChatMessage }>()
  let snapshot: TranscriptSnapshot = buildSnapshot()
  let batchDepth = 0
  let batchDirty = false

  function turnSnapshotFingerprint(turn: ChatMessage): string {
    if (turn.role === 'user') {
      return `u|${turn.id}|${turn.turnId ?? ''}|${turn.turnPosition ?? ''}|${turn.settled ? 1 : 0}|${turn.text.length}|${turn.text}|${turn.attachments.length}|${turn.__optimistic ? 1 : 0}|${turn.runtimeSteer ? 1 : 0}|${turn.runtimeContinuation ? 1 : 0}`
    }
    if (turn.role === 'system') {
      const bt = turn.backgroundTask
      return `s|${turn.id}|${bt.taskId}|${bt.status}|${bt.exitCode ?? ''}|${bt.stalled ? 1 : 0}|${bt.command?.length ?? 0}|${bt.outputTail?.length ?? 0}|${bt.outputTail?.slice(-16) ?? ''}`
    }
    const blockParts = turn.messages.map((block) => {
      if (block.type === 'tool') {
        const out = typeof block.output === 'string' ? block.output : ''
        const res = block.result === null || block.result === undefined ? '' : typeof block.result === 'string' ? `${block.result.length}:${block.result.slice(-16)}` : 'obj'
        const bt = block.backgroundTask
        return `t:${block.id}:${block.toolCallId}:${block.toolName}:${block.done ? 1 : 0}:${out.length}:${out.slice(-16)}:${res}:${block.approval?.status ?? ''}:${block.approval?.approval_id ?? ''}:${block.userInput?.status ?? ''}:${block.userInput?.user_input_id ?? ''}:${bt?.taskId ?? ''}:${bt?.status ?? ''}`
      }
      if (block.type === 'status') {
        return `st:${block.id}:${block.name ?? ''}`
      }
      if (block.type === 'attachments') {
        return `at:${block.id}:${Array.isArray(block.attachments) ? block.attachments.length : 0}`
      }
      const content = 'content' in block && typeof block.content === 'string' ? block.content : ''
      const extra = block.type === 'error'
        ? `:${block.code ?? ''}:${block.request_id ?? ''}:${block.trace_id ?? ''}`
        : block.type === 'reasoning'
          ? `:${block.reasoning_timing?.duration_ms ?? ''}`
          : ''
      return `${block.type}:${block.id}:${content.length}:${content.slice(0, 16)}:${content.slice(-24)}${extra}`
    })
    return `a|${turn.id}|${turn.turnId ?? ''}|${turn.turnPosition ?? ''}|${turn.streaming ? 1 : 0}|${turn.settled ? 1 : 0}|${turn.runtimeRunId ?? ''}|${turn.messages.length}|${blockParts.join('\u001f')}`
  }

  function snapshotTurn(turn: ChatMessage): ChatMessage {
    const fp = turnSnapshotFingerprint(turn)
    const cached = snapshotTurnCache.get(turn)
    if (cached && cached.fp === fp && sameToolPayloads(turn, cached.cloned)) return cached.cloned
    const cloned: ChatMessage = turn.role === 'assistant'
      ? { ...turn, messages: turn.messages.map((block) => ({ ...block })) }
      : { ...turn }
    snapshotTurnCache.set(turn, { fp, cloned })
    return cloned
  }

  function buildSnapshot(): TranscriptSnapshot {
    const frozenMessages = messages.map(snapshotTurn)
    return {
      messages: frozenMessages,
      visibleMessages: frozenMessages,
      loadingOlder: olderStatus === 'loading',
      loadOlderFailed: olderStatus === 'failed',
      hasMoreOlder: hasMoreOlderState,
      hasLoadedOlder: hasLoadedOlderState,
    }
  }

  function notify() {
    if (batchDepth > 0) {
      batchDirty = true
      return
    }
    snapshot = buildSnapshot()
    onChange?.()
    for (const listener of listeners) listener()
  }

  function batch<T>(fn: () => T): T {
    batchDepth += 1
    try {
      return fn()
    } finally {
      batchDepth -= 1
      if (batchDepth === 0 && batchDirty) {
        batchDirty = false
        notify()
      }
    }
  }

  function subscribe(listener: () => void): () => void {
    listeners.add(listener)
    return () => {
      listeners.delete(listener)
    }
  }

  function getSnapshot(): TranscriptSnapshot {
    return snapshot
  }

  let historyGeneration = 0
  let loadingOlderVersion = 0

  const history = createTranscriptHistory({
    messages,
    getCurrentUserId,
    isTurnRuntimeOwned: (turnId) => {
      const sid = getSessionId()?.trim()
      return !!sid && !!isTurnRuntimeOwned?.(sid, turnId)
    },
  })
  const {
    normalizeTurn,
    normalizeTurns,
  } = history
  const decisions = createTranscriptDecisions(messages)

  function findTurnByTurnId(turnId: string, role: 'user'): ChatUserTurn | null
  function findTurnByTurnId(turnId: string, role: 'assistant'): ChatAssistantTurn | null
  function findTurnByTurnId(turnId: string, role: 'user' | 'assistant'): ChatUserTurn | ChatAssistantTurn | null {
    return role === 'user'
      ? findTurnByTurnIdInMessages(messages, turnId, 'user')
      : findTurnByTurnIdInMessages(messages, turnId, 'assistant')
  }

  function replaceMessages(
    items: UITurn[],
    targetSessionId?: string,
    options?: { preserveLive?: boolean },
  ) {
    history.replaceMessages(items, targetSessionId, options)
    notify()
  }

  function mergeMessages(items: UITurn[], targetSessionId?: string) {
    history.mergeMessages(items, targetSessionId)
    notify()
  }

  const PAGE_SIZE = TRANSCRIPT_PAGE_SIZE

  function isActiveSessionTarget(botId: string, targetSessionId: string): boolean {
    const bid = botId.trim()
    const sid = targetSessionId.trim()
    return Boolean(bid && sid && getCurrentBotId() === bid && getSessionId() === sid)
  }

  function isCurrentHistoryContext(botId: string, targetSessionId: string, generation: number): boolean {
    return generation === historyGeneration && isActiveSessionTarget(botId, targetSessionId)
  }

  function clearHistoryView(options: { hasMoreOlder?: boolean } = {}) {
    historyGeneration += 1
    loadingOlderVersion += 1
    history.replaceMessages([], undefined, { preserveLive: false })
    hasMoreOlderState = options.hasMoreOlder === true
    hasLoadedOlderState = false
    olderStatus = 'idle'
    notify()
  }

  function markHistoryEmpty() {
    hasMoreOlderState = false
    hasLoadedOlderState = false
    notify()
  }

  function oldestSettledTurn(): ChatMessage | undefined {
    return messages.find(turn => turn.settled === true)
  }

  async function loadOlderMessages(): Promise<number> {
    const bid = (getCurrentBotId() ?? '').trim()
    const sid = (getSessionId() ?? '').trim()
    if (!bid || !sid || olderStatus === 'loading' || !hasMoreOlderState) return 0
    const first = oldestSettledTurn()
    if (!first) return 0
    const firstId = messageIdentityId(first)
    if (!firstId) return 0

    const generation = historyGeneration
    const version = ++loadingOlderVersion
    olderStatus = 'loading'
    notify()
    try {
      const maxDedupHops = 4
      let cursor = firstId
      for (let hop = 0; hop < maxDedupHops; hop++) {
        const turns = await fetchMessages(bid, sid, { limit: PAGE_SIZE, beforeMessageId: cursor })
        if (!isCurrentHistoryContext(bid, sid, generation)) return 0
        if (turns.length === 0) {
          hasMoreOlderState = false
          notify()
          return 0
        }

        const existingIds = new Set(messages.map(message => message.id))
        const normalized = normalizeTurns(turns, sid)
        const older = normalized.filter(turn => !existingIds.has(turn.id))
        if (older.length > 0) {
          messages.unshift(...older)
          hasLoadedOlderState = true
          notify()
          return older.length
        }

        const earliest = normalized[0] ? messageIdentityId(normalized[0]) : ''
        if (!earliest || earliest === cursor) {
          hasMoreOlderState = false
          notify()
          return 0
        }
        cursor = earliest
      }
      hasMoreOlderState = false
      notify()
      return 0
    } catch (error) {
      if (version === loadingOlderVersion) {
        olderStatus = 'failed'
        onLoadOlderError?.(error)
      }
      return 0
    } finally {
      if (version === loadingOlderVersion) {
        if (olderStatus === 'loading') olderStatus = 'idle'
        notify()
      }
    }
  }

  function reattachTurnToSession(botId: string, targetSessionId: string, turn: ChatMessage) {
    if (!isActiveSessionTarget(botId, targetSessionId)) return
    if (messages.includes(turn)) return
    const adoptedIndex = messages.findIndex(message => message.id === turn.id)
    if (adoptedIndex >= 0) {
      messages.splice(adoptedIndex, 1, turn)
      notify()
      return
    }
    const turnId = turn.role === 'system' ? '' : turn.turnId?.trim() ?? ''
    const turnIndex = turnId
      ? messages.findIndex(message =>
          message.role === turn.role
          && message.role !== 'system'
          && message.turnId === turnId,
        )
      : -1
    if (turnIndex >= 0) {
      messages.splice(turnIndex, 1, turn)
      notify()
      return
    }
    messages.push(turn)
    notify()
  }

  function appendToView(...turns: ChatMessage[]) {
    messages.push(...turns)
    notify()
  }

  function removeFromView(turn: ChatMessage) {
    const idx = messages.indexOf(turn)
    if (idx >= 0) {
      messages.splice(idx, 1)
      notify()
    }
  }

  function removeTurnFromSession(botId: string, targetSessionId: string, turn: ChatMessage) {
    if (botId.trim() && targetSessionId.trim() && !isActiveSessionTarget(botId, targetSessionId)) return
    removeFromView(turn)
  }

  function findMessageIndexForReplacement(turn: ChatMessage): number {
    const referenceIndex = messages.indexOf(turn)
    if (referenceIndex >= 0) return referenceIndex
    const id = messageIdentityId(turn)
    if (!id) return -1
    return messages.findIndex(message => messageIdentityId(message) === id)
  }

  function replaceTailFromTurn(turn: ChatMessage, replacements: ChatMessage[]): void {
    const idx = findMessageIndexForReplacement(turn)
    if (idx < 0) {
      appendToView(...replacements)
      return
    }
    // Replacing the first turn assigns a new position, but creates no older page.
    if (idx === 0 && turn.turnPosition === 1) hasMoreOlderState = false
    messages.splice(idx, messages.length - idx, ...replacements)
    notify()
  }

  function createOptimisticAssistantTurn(invocationId = ''): ChatAssistantTurn {
    return {
      id: nextId(),
      role: 'assistant',
      messages: [],
      timestamp: new Date().toISOString(),
      streaming: true,
      __optimistic: true,
      invocationId: invocationId.trim() || undefined,
    }
  }

  function createOptimisticUserTurn(
    text: string,
    attachments?: ChatAttachment[],
    invocationId = '',
  ): ChatUserTurn {
    return {
      id: nextId(),
      role: 'user',
      text,
      attachments: (attachments ?? []).map(attachment => ({
        type: attachment.type,
        base64: attachment.base64,
        name: attachment.name ?? '',
        mime: attachment.mime ?? '',
      })),
      timestamp: new Date().toISOString(),
      streaming: false,
      isSelf: true,
      __optimistic: true,
      invocationId: invocationId.trim() || undefined,
    }
  }

  function bindRuntimeTurn(invocationId: string, turnId: string, runId: string, turnPosition?: number) {
    const invocation = invocationId.trim()
    const turn = turnId.trim()
    const run = runId.trim()
    if (!invocation || !turn || !run) return
    if (messages.some(message => message.role !== 'system' && message.turnId === turn && message.invocationId !== invocation)) {
      // Hand optimistic render ids to their authoritative runtime twins before
      // removing the optimistic duplicates so active DOM animations never unmount.
      const adoptedByRole = new Map<string, string>()
      for (const message of messages) {
        if (message.role !== 'system' && message.invocationId === invocation && !adoptedByRole.has(message.role)) {
          adoptedByRole.set(message.role, message.id)
        }
      }
      for (const message of messages) {
        if (message.role === 'system' || message.turnId !== turn || message.invocationId === invocation) continue
        const priorId = adoptedByRole.get(message.role)
        if (!priorId || message.id === priorId) continue
        adoptedByRole.delete(message.role)
        message.serverId = message.serverId ?? message.id
        message.id = priorId
      }
      messages.splice(0, messages.length, ...messages.filter(message => message.role === 'system' || message.invocationId !== invocation))
      notify()
      return
    }
    let mutated = false
    for (const message of messages) {
      if (message.role === 'system' || message.invocationId !== invocation) continue
      message.turnId = turn
      message.runtimeRunId = run
      if (turnPosition !== undefined) message.turnPosition = turnPosition
      mutated = true
    }
    if (mutated) notify()
  }

  function applyRuntimeTranscript(slice: RuntimeTranscriptSlice): boolean {
    if (!slice.turnId || slice.turns.length === 0) return true
    if (slice.invocationId) bindRuntimeTurn(slice.invocationId, slice.turnId, slice.runId, slice.turnPosition)
    let firstUser = true
    const incoming = slice.turns
      .map(normalizeTurn)
      .filter((turn): turn is ChatUserTurn | ChatAssistantTurn => turn.role !== 'system')
      .map((turn) => {
        const originalUser = turn.role === 'user' && firstUser
        if (originalUser) firstUser = false
        return markRuntimeTurn(turn, slice, originalUser)
      })
    const assistants = incoming.filter((turn): turn is ChatAssistantTurn => turn.role === 'assistant')
    for (const assistant of assistants) assistant.streaming = false
    if (slice.streaming && assistants.length > 0) assistants[assistants.length - 1]!.streaming = true
    const incomingKeys = new Set(incoming.map(turn => `${turn.role}\u0000${turn.turnId ?? ''}`))
    const existing = messages.filter((turn): turn is ChatUserTurn | ChatAssistantTurn => {
      if (turn.role === 'system') return false
      if (turn.runtimeRunId === slice.runId || turn.turnId === slice.turnId) return true
      return incomingKeys.has(`${turn.role}\u0000${turn.turnId ?? ''}`)
    })
    const resolved = admissibleRuntimeTurns(messages, slice, reconcileRuntimeTurns(existing, incoming, slice))
    if (resolved.length === 0) return true

    const operationAnchor = slice.operation?.replace_from_message_id?.trim() ?? ''
    const anchor = operationAnchor
      ? messages.find(turn => messageIdentityId(turn) === operationAnchor)
      : undefined
    if (anchor) {
      replaceTailFromTurn(anchor, resolved)
      return true
    }
    if (operationAnchor && existing.length === 0) return false

    if (existing.length === 0) {
      insertRuntimeTurns(messages, resolved, messages.length)
      notify()
      return true
    }
    const indices = existing
      .map(turn => messages.indexOf(turn))
      .filter(index => index >= 0)
      .sort((left, right) => left - right)
    const insertAt = indices[0] ?? messages.length
    for (let index = indices.length - 1; index >= 0; index -= 1) {
      messages.splice(indices[index]!, 1)
    }
    insertRuntimeTurns(messages, resolved, insertAt)
    notify()
    return true
  }

  function nextAssistantMessageId(turn: ChatAssistantTurn): number {
    return turn.messages.reduce((maxId, message) => Math.max(maxId, message.id), -1) + 1
  }

  /** True when the turn already carries a renderable block, including a populated error card. */
  function hasRenderableAssistantBlock(turn: ChatAssistantTurn): boolean {
    return turn.messages.some(block =>
      block.type !== 'status' && (block.type !== 'error' || Boolean(block.code || block.content)),
    )
  }

  function finishAssistantTurn(turn: ChatAssistantTurn) {
    turn.streaming = false
    notify()
  }

  function appendAssistantError(assistantTurn: ChatAssistantTurn, details: ErrorDetails) {
    if (!details.content && !details.code) return
    assistantTurn.messages.push({ id: nextAssistantMessageId(assistantTurn), type: 'error', ...details })
    notify()
  }

  function fillRunErrorDetails(runId: string, source: ErrorDetails) {
    const run = runId.trim()
    if (!run) return
    const turn = messages.find((message): message is ChatAssistantTurn =>
      message.role === 'assistant' && message.runtimeRunId === run)
    if (turn && fillTurnErrorDetails(turn, source)) {
      notify()
    }
  }

  function finalizeStreamFailure(
    assistantTurn: ChatAssistantTurn,
    botId: string,
    targetSessionId: string,
    error: Error,
    keepTurn = false,
  ) {
    const details = parseStreamError(error)
    if (!hasRenderableAssistantBlock(assistantTurn)) {
      if (details.code || keepTurn) {
        appendAssistantError(assistantTurn, details)
        return
      }
      const turnId = assistantTurn.turnId?.trim()
      if (turnId) {
        removeRuntimeTurn(turnId)
        return
      }
      removeTurnFromSession(botId, targetSessionId, assistantTurn)
      return
    }
    if (error.name === 'AbortError') return
    if (fillTurnErrorDetails(assistantTurn, details)) {
      notify()
      return
    }
    appendAssistantError(assistantTurn, details)
  }

  function removeRuntimeTurn(turnId: string) {
    const id = turnId.trim()
    if (!id) return
    let removed = false
    for (let index = messages.length - 1; index >= 0; index -= 1) {
      const turn = messages[index]
      if (turn && turn.role !== 'system' && turn.turnId === id) {
        messages.splice(index, 1)
        removed = true
      }
    }
    if (removed) notify()
  }

  function markToolApprovalDecision(
    approvalId: string,
    status: 'approved' | 'rejected' | 'pending' | 'expired',
  ) {
    decisions.markToolApprovalDecision(approvalId, status)
    notify()
  }

  function markUserInputDecision(
    userInputId: string,
    status: 'submitted' | 'canceled' | 'expired',
    answers?: Parameters<typeof decisions.markUserInputDecision>[2],
  ) {
    decisions.markUserInputDecision(userInputId, status, answers)
    notify()
  }

  function restoreToolApprovalStates(snapshots: Parameters<typeof decisions.restoreToolApprovalStates>[0]) {
    decisions.restoreToolApprovalStates(snapshots)
    notify()
  }

  function restoreUserInputStates(snapshots: Parameters<typeof decisions.restoreUserInputStates>[0]) {
    decisions.restoreUserInputStates(snapshots)
    notify()
  }

  return {
    messages,
    get loadingOlder(): boolean {
      return olderStatus === 'loading'
    },
    get hasMoreOlder(): boolean {
      return hasMoreOlderState
    },
    get hasLoadedOlder(): boolean {
      return hasLoadedOlderState
    },
    getSnapshot,
    subscribe,
    batch,
    normalizeTurns,
    replaceMessages,
    mergeMessages,
    clearHistoryView,
    markHistoryEmpty,
    loadOlderMessages,
    reattachTurnToSession,
    appendToView,
    removeFromView,
    createOptimisticAssistantTurn,
    createOptimisticUserTurn,
    bindRuntimeTurn,
    applyRuntimeTranscript,
    finishAssistantTurn,
    snapshotToolApprovalStates: decisions.snapshotToolApprovalStates,
    restoreToolApprovalStates,
    snapshotUserInputStates: decisions.snapshotUserInputStates,
    restoreUserInputStates,
    finalizeStreamFailure,
    fillRunErrorDetails,
    findTurnByTurnId,
    markToolApprovalDecision,
    markUserInputDecision,
  }
}

export type TranscriptController = ReturnType<typeof createTranscriptController>
