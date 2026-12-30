import type {
  RuntimeCurrentRunView,
  RuntimeDelta,
  RuntimeRunOperation,
  RuntimeSnapshot,
  UIMessage,
  UIRuntimeDeltaEvent,
  UIRuntimeSnapshotEvent,
  UITurn,
} from './protocol-types'
import { RUNTIME_STEER_TURN_PREFIX } from './types'

export interface RuntimeTranscriptSlice {
  runId: string
  turnId: string
  /**
   * The sequence admission drew for turnId. Undefined only for frames from a
   * server that predates the field; those turns stay unnumbered and fall back
   * to timestamp ordering.
   */
  turnPosition?: number
  /**
   * The originating send's client-issued id, echoed back by the server. Empty
   * for frames from before this field existed or pre-ledger runs.
   */
  invocationId: string
  continuation?: boolean
  /**
   * Turn ids in this frame that came from the queue's steer inputs.
   */
  steerTurnIds?: string[]
  status: RuntimeCurrentRunView['status'] | null
  operation: RuntimeRunOperation | null
  turns: UITurn[]
  streaming: boolean
}

export interface RuntimeProjectionState {
  botId: string
  sessionId: string
  epoch: string
  seq: number
  currentRunView: RuntimeCurrentRunView | null
  transcript: RuntimeTranscriptSlice
}

export type RuntimeProjectionInput = UIRuntimeSnapshotEvent | UIRuntimeDeltaEvent

const activeRunStatuses = new Set<RuntimeCurrentRunView['status']>([
  'admitting',
  'running',
  'waiting_decision',
  'aborting',
  'finishing',
])

export function isRuntimeRunActive(status?: string | null): boolean {
  return activeRunStatuses.has(status as RuntimeCurrentRunView['status'])
}

/**
 * Configuration saves still own the session execution slot, but are not an
 * assistant response. The server marks them from the first admitting frame.
 */
function safeTrim(value: unknown): string {
  return typeof value === 'string' ? value.trim() : ''
}

export function isRuntimeRunStreaming(run?: RuntimeCurrentRunView | null): boolean {
  return !run?.configuration_only && isRuntimeRunActive(run?.status)
}

function userTurnsForRun(run: RuntimeCurrentRunView) {
  if (run.user_turns?.length) return run.user_turns
  const fallback = run.request_user_turn ?? run.operation?.replacement_user_turn
  return fallback ? [{ ...fallback }] : []
}

/**
 * A run owns several turns, not one: an applied steer opens its own canonical
 * turn inside the same run, and output after it is filed there.
 */
export function runOwnsTurn(
  run: RuntimeCurrentRunView | null | undefined,
  turnId: string,
): boolean {
  const target = safeTrim(turnId)
  if (!run || !target) return false
  if (safeTrim(run.turn_id) === target || safeTrim(run.resume_turn?.turn_id) === target) return true
  if (userTurnsForRun(run).some(turn => safeTrim(turn.turn_id) === target)) return true
  return (run.steer_turns ?? []).some((steer) => {
    if (safeTrim(steer.turn_id) === target) return true
    return target === provisionalSteerTurnId(steer.item_id)
  })
}

/**
 * Canonical ownership predicate for history replacement: preserves every turn
 * owned by a streaming run (including steer turns) and any terminal error run
 * whose failure has not yet landed in durable history.
 */
export function isTurnOwnedByRuntimeRun(
  run: RuntimeCurrentRunView | null | undefined,
  turnId: string,
): boolean {
  return Boolean(
    run
    && runOwnsTurn(run, turnId)
    && !run.configuration_only
    && (isRuntimeRunStreaming(run)
      || ((run.status === 'errored' || run.status === 'lost')
        && (run.error_code || run.messages.some(message => message.type === 'error')))),
  )
}

function cloneUIMessage(message: UIMessage): UIMessage {
  if (message.type === 'tool') {
    return {
      ...message,
      tool_call_id: typeof message.tool_call_id === 'string' ? message.tool_call_id : '',
      name: typeof message.name === 'string' ? message.name : '',
      progress: Array.isArray(message.progress) ? [...message.progress] : undefined,
      approval: message.approval ? { ...message.approval } : undefined,
      execution_location: message.execution_location ? { ...message.execution_location } : undefined,
      user_input: message.user_input
        ? {
            ...message.user_input,
            questions: message.user_input.questions?.map(question => ({
              ...question,
              options: question.options?.map(option => ({ ...option })),
            })),
          }
        : undefined,
      background_task: message.background_task ? { ...message.background_task } : undefined,
    }
  }
  if (message.type === 'attachments') {
    return {
      ...message,
      attachments: Array.isArray(message.attachments)
        ? message.attachments.map(attachment => ({ ...attachment }))
        : [],
    }
  }
  if (
    message.type === 'text'
    || message.type === 'reasoning'
    || message.type === 'error'
    || message.type === 'notice'
    || message.type === 'command'
  ) {
    return {
      ...message,
      content: typeof message.content === 'string' ? message.content : '',
    }
  }
  return { ...message }
}

function cloneRunView(run: RuntimeCurrentRunView): RuntimeCurrentRunView {
  const messages = run.messages ?? []
  return {
    ...run,
    messages: messages.map(cloneUIMessage),
    user_turns: run.user_turns?.map(turn => ({
      ...turn,
      attachments: turn.attachments?.map(attachment => ({ ...attachment })),
      reply: turn.reply ? { ...turn.reply } : undefined,
      forward: turn.forward ? { ...turn.forward } : undefined,
    })),
    steer_turns: run.steer_turns?.map(turn => ({ ...turn })),
    request_user_turn: run.request_user_turn
      ? {
          ...run.request_user_turn,
          attachments: run.request_user_turn.attachments?.map(attachment => ({ ...attachment })),
          reply: run.request_user_turn.reply ? { ...run.request_user_turn.reply } : undefined,
          forward: run.request_user_turn.forward ? { ...run.request_user_turn.forward } : undefined,
        }
      : undefined,
    operation: run.operation
      ? {
          ...run.operation,
          replacement_user_turn: run.operation.replacement_user_turn
            ? { ...run.operation.replacement_user_turn }
            : undefined,
        }
      : undefined,
  }
}

function emptyTranscript(): RuntimeTranscriptSlice {
  return {
    runId: '',
    turnId: '',
    turnPosition: undefined,
    invocationId: '',
    continuation: false,
    steerTurnIds: [],
    status: null,
    operation: null,
    turns: [],
    streaming: false,
  }
}

function transcriptForRun(run: RuntimeCurrentRunView | null): RuntimeTranscriptSlice {
  if (!run || run.configuration_only) return emptyTranscript()
  const turnId = safeTrim(run.resume_turn?.turn_id) || safeTrim(run.turn_id)
  const turnPosition = run.resume_turn?.turn_position ?? run.turn_position
  const prefix = run.resume_turn?.messages ?? []
  const turns: UITurn[] = []
  const userTurns = userTurnsForRun(run)
  const positionOf = (segmentTurnId: string): number | undefined => {
    const id = safeTrim(segmentTurnId)
    if (!id) return undefined
    const owner = userTurns.find(turn => safeTrim(turn.turn_id) === id)
    if (owner?.turn_position !== undefined) return owner.turn_position
    if (id === turnId) return turnPosition
    return (run.steer_turns ?? []).find(steer => safeTrim(steer.turn_id) === id)?.turn_position
  }
  const active = isRuntimeRunActive(run.status)
  const steerTurnIds: string[] = []
  const steerTurns = [...(run.steer_turns ?? [])]
    .filter(steer => steer.status === 'applied' || active)
    .sort((left, right) => left.after_message_id - right.after_message_id
      || Date.parse(left.timestamp) - Date.parse(right.timestamp)
      || safeTrim(left.item_id).localeCompare(safeTrim(right.item_id)))
  const steerDurableTurnIds = new Set(steerTurns.map(steer => safeTrim(steer.turn_id)).filter(Boolean))
  for (const userTurn of userTurns.filter(turn => !steerDurableTurnIds.has(safeTrim(turn.turn_id)))) {
    const userTurnId = safeTrim(userTurn.turn_id) || turnId
    turns.push({
      ...userTurn,
      turn_id: userTurnId,
      turn_position: userTurn.turn_position ?? positionOf(userTurnId),
      id: `runtime:${userTurnId}:user`,
    })
  }
  const liveMessages = (run.messages ?? []).map(message => ({ ...message, id: message.id + prefix.length }))
  const runtimeStatus = active ? liveMessages.find(message => message.type === 'status') : undefined
  const assistantMessages = [
    ...prefix.map((message, id) => ({ ...message, id })),
    ...liveMessages.filter(message => message.type !== 'status'),
  ]
  const projectsAssistantContent = active
    || assistantMessages.length > 0
    || Boolean(run.error_code)
  if (projectsAssistantContent) {
    if (run.error_code && !assistantMessages.some(message => message.type === 'error')) {
      assistantMessages.push({
        id: nextMessageId([...assistantMessages, ...liveMessages]),
        type: 'error',
        code: run.error_code,
        request_id: run.request_id,
        trace_id: run.trace_id,
        content: '',
      })
    }
    let segmentStart = 0
    let segmentTurnId = turnId
    let segmentTimestamp = run.resume_turn?.timestamp || run.started_at
    for (const steer of steerTurns) {
      let segmentEnd = segmentStart
      while (segmentEnd < assistantMessages.length
        && assistantMessages[segmentEnd]!.id <= steer.after_message_id + prefix.length) {
        segmentEnd += 1
      }
      const segment = assistantMessages.slice(segmentStart, segmentEnd)
      if (segment.length > 0) {
        turns.push(runtimeAssistantTurn(segmentTurnId, segmentTimestamp, segment, positionOf(segmentTurnId)))
      }
      const durableTurnId = safeTrim(steer.turn_id)
      const durable = durableTurnId
        ? userTurns.find(turn => safeTrim(turn.turn_id) === durableTurnId)
        : undefined
      const steerTurnId = durableTurnId || provisionalSteerTurnId(steer.item_id)
      const steerTurnPosition = durable?.turn_position ?? steer.turn_position
      steerTurnIds.push(steerTurnId)
      turns.push({
        ...(durable ?? {
          turn_id: steerTurnId,
          role: 'user' as const,
          text: steer.text,
          timestamp: steer.timestamp,
        }),
        turn_id: steerTurnId,
        turn_position: steerTurnPosition,
        id: `runtime:${RUNTIME_STEER_TURN_PREFIX}${steer.item_id}:user`,
      })
      segmentStart = segmentEnd
      segmentTurnId = steerTurnId
      segmentTimestamp = steer.timestamp
    }
    const finalSegment: UIMessage[] = assistantMessages.slice(segmentStart)
    if (runtimeStatus) finalSegment.push(runtimeStatus)
    if (active || finalSegment.length > 0 || turns.every(turn => turn.role !== 'assistant')) {
      turns.push(runtimeAssistantTurn(segmentTurnId, segmentTimestamp, finalSegment, positionOf(segmentTurnId)))
    }
  }
  const invocationId = run.invocation_id?.trim() ?? ''
  return {
    runId: run.run_id,
    turnId,
    turnPosition,
    invocationId,
    continuation: invocationId.startsWith('follow-up:'),
    steerTurnIds,
    status: run.status,
    operation: run.operation ? { ...run.operation } : null,
    turns,
    streaming: isRuntimeRunActive(run.status),
  }
}

function provisionalSteerTurnId(itemID: string): string {
  return `${RUNTIME_STEER_TURN_PREFIX}${safeTrim(itemID)}`
}

function runtimeAssistantTurn(
  turnId: string,
  timestamp: string,
  messages: UIMessage[],
  turnPosition?: number,
): UITurn {
  return {
    turn_id: turnId,
    turn_position: turnPosition,
    role: 'assistant',
    id: `runtime:${turnId}:assistant`,
    timestamp,
    messages,
  }
}

function nextMessageId(messages: UIMessage[]): number {
  return messages.reduce((maximum, message) => Math.max(maximum, message.id), -1) + 1
}

function applyRunPatches(
  run: RuntimeCurrentRunView | null,
  deltas: readonly RuntimeDelta[],
): RuntimeCurrentRunView | null {
  if (deltas.length === 0) return run

  let next: RuntimeCurrentRunView | null = null
  let messages: UIMessage[] = []
  let userTurns: NonNullable<RuntimeCurrentRunView['user_turns']> = []
  let steerTurns: NonNullable<RuntimeCurrentRunView['steer_turns']> = []
  let needsSort = false
  let pendingTextAppends: Map<number, { type: 'text' | 'reasoning'; chunks: string[]; fallback: UIMessage }> | null = null

  const initFrom = (source: RuntimeCurrentRunView | null) => {
    if (!source) {
      next = null
      messages = []
      userTurns = []
      steerTurns = []
      return
    }
    next = { ...source }
    messages = [...(source.messages ?? [])]
    userTurns = [...userTurnsForRun(source)]
    steerTurns = [...(source.steer_turns ?? [])]
  }

  const findMessageIndex = (id: number, type?: UIMessage['type']): number => {
    // Streaming appends overwhelmingly target the newest message at the tail.
    for (let i = messages.length - 1; i >= 0; i -= 1) {
      const msg = messages[i]!
      if (msg.id === id && (type === undefined || msg.type === type)) return i
    }
    return -1
  }

  const pushMessage = (msg: UIMessage) => {
    const tail = messages.length > 0 ? messages[messages.length - 1] : undefined
    if (tail && msg.id < tail.id) needsSort = true
    messages.push(msg)
  }

  const flushPendingTextAppends = () => {
    if (!pendingTextAppends || pendingTextAppends.size === 0) return
    for (const [id, entry] of pendingTextAppends) {
      const joined = entry.chunks.length === 1 ? entry.chunks[0]! : entry.chunks.join('')
      const index = findMessageIndex(id, entry.type)
      if (index < 0) {
        pushMessage({ ...entry.fallback, content: joined } as UIMessage)
        continue
      }
      const current = messages[index]
      if (current?.type !== 'text' && current?.type !== 'reasoning') continue
      const baseContent = typeof current.content === 'string' ? current.content : ''
      messages[index] = { ...current, content: baseContent + joined }
    }
    pendingTextAppends.clear()
  }

  initFrom(run)

  for (const delta of deltas) {
    if (delta.current_run_view) {
      flushPendingTextAppends()
      initFrom(cloneRunView(delta.current_run_view))
    }
    if (!next) continue

    const currentNext: RuntimeCurrentRunView = next
    const patch = delta.run
    if (patch && patch.run_id === currentNext.run_id) {
      let patched: RuntimeCurrentRunView = {
        ...currentNext,
        ...(patch.status !== undefined ? { status: patch.status } : {}),
        ...(patch.error_code !== undefined ? { error_code: patch.error_code } : {}),
        ...(patch.request_id !== undefined ? { request_id: patch.request_id } : {}),
        ...(patch.trace_id !== undefined ? { trace_id: patch.trace_id } : {}),
        ...(patch.updated_at !== undefined ? { updated_at: patch.updated_at } : {}),
        ...(patch.owner_lease_expires_at !== undefined
          ? { owner_lease_expires_at: patch.owner_lease_expires_at }
          : {}),
      }
      if (patch.clear_retry) {
        const { retry: _cleared, ...rest } = patched
        patched = rest
      } else if (patch.retry !== undefined) {
        patched = { ...patched, retry: { ...patch.retry } }
      }
      next = patched
    }

    if (delta.reset_messages) {
      pendingTextAppends?.clear()
      messages = []
      needsSort = false
    }

    if (delta.user_turn_upserts?.length) {
      for (const incoming of delta.user_turn_upserts) {
        const turnId = safeTrim(incoming.turn_id)
        if (!turnId) continue
        const cloned = {
          ...incoming,
          turn_id: turnId,
          attachments: incoming.attachments?.map(attachment => ({ ...attachment })),
          reply: incoming.reply ? { ...incoming.reply } : undefined,
          forward: incoming.forward ? { ...incoming.forward } : undefined,
        }
        const index = userTurns.findIndex(turn => safeTrim(turn.turn_id) === turnId)
        if (index < 0) userTurns.push(cloned)
        else userTurns[index] = cloned
      }
    }

    if (delta.steer_turn_upserts?.length) {
      for (const incoming of delta.steer_turn_upserts) {
        const itemId = safeTrim(incoming.item_id)
        if (!itemId) continue
        const index = steerTurns.findIndex(turn => safeTrim(turn.item_id) === itemId)
        if (index < 0) steerTurns.push({ ...incoming, item_id: itemId })
        else steerTurns[index] = { ...incoming, item_id: itemId }
      }
    }

    if (delta.steer_turn_removals?.length) {
      const removedSteerItems = new Set(delta.steer_turn_removals.map(item => safeTrim(item)).filter(Boolean))
      if (removedSteerItems.size > 0) {
        steerTurns = steerTurns.filter(turn => !removedSteerItems.has(safeTrim(turn.item_id)))
      }
    }

    if (delta.message_appends?.length) {
      pendingTextAppends ??= new Map()
      for (const append of delta.message_appends) {
        const appendContent = typeof append.content === 'string' ? append.content : ''
        const existing = pendingTextAppends.get(append.id)
        if (existing && existing.type === append.type) {
          existing.chunks.push(appendContent)
        } else {
          if (existing) flushPendingTextAppends()
          pendingTextAppends.set(append.id, {
            type: append.type,
            chunks: [appendContent],
            fallback: append,
          })
        }
      }
    }

    if (delta.progress_appends?.length) {
      for (const append of delta.progress_appends) {
        const index = findMessageIndex(append.id, 'tool')
        if (index < 0) continue
        const current = messages[index]
        if (current?.type !== 'tool') continue
        messages[index] = {
          ...current,
          ...(append.input !== undefined ? { input: append.input } : {}),
          progress: [...(current.progress ?? []), append.progress],
        }
      }
    }

    if (delta.message_upserts?.length) {
      flushPendingTextAppends()
      for (const incoming of delta.message_upserts) {
        const cloned = cloneUIMessage(incoming)
        const toolCallId = cloned.type === 'tool' ? cloned.tool_call_id?.trim() : ''
        const index = messages.findIndex(message =>
          message.id === cloned.id
          || (
            toolCallId
            && message.type === 'tool'
            && message.tool_call_id?.trim() === toolCallId
          ),
        )
        if (index < 0) pushMessage(cloned)
        else messages[index] = { ...cloned, id: messages[index]!.id }
      }
    }
  }

  if (!next) return null
  flushPendingTextAppends()
  if (needsSort) {
    messages.sort((left, right) => left.id - right.id)
  }
  const finalRun: RuntimeCurrentRunView = next
  return { ...finalRun, messages, user_turns: userTurns, steer_turns: steerTurns }
}

export function applyRuntimeRunPatches(
  run: RuntimeCurrentRunView | null,
  deltas: readonly RuntimeDelta[],
): RuntimeCurrentRunView | null {
  return applyRunPatches(run, deltas)
}

export function applyRuntimeRunPatch(
  run: RuntimeCurrentRunView | null,
  delta: RuntimeDelta,
): RuntimeCurrentRunView | null {
  return applyRunPatches(run, [delta])
}

export function projectRuntimeTranscript(run: RuntimeCurrentRunView | null): RuntimeTranscriptSlice {
  return transcriptForRun(run)
}

export function createEmptyRuntimeProjection(sessionId = ''): RuntimeProjectionState {
  return {
    botId: '',
    sessionId,
    epoch: '',
    seq: 0,
    currentRunView: null,
    transcript: emptyTranscript(),
  }
}

export function reduceRuntimeProjection(
  state: RuntimeProjectionState,
  input: RuntimeProjectionInput,
): RuntimeProjectionState {
  if (input.type === 'runtime_snapshot') {
    const snapshot: RuntimeSnapshot = input.snapshot
    const currentRunView = snapshot.current_run_view
      ? cloneRunView(snapshot.current_run_view)
      : null
    return {
      botId: snapshot.bot_id,
      sessionId: input.session_id,
      epoch: input.epoch,
      seq: input.seq,
      currentRunView,
      transcript: transcriptForRun(currentRunView),
    }
  }

  const currentRunView = applyRuntimeRunPatch(state.currentRunView, input.delta)
  return {
    ...state,
    sessionId: input.session_id,
    epoch: input.epoch,
    seq: input.seq,
    currentRunView,
    transcript: transcriptForRun(currentRunView),
  }
}
