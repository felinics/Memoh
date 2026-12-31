import type { UIMessage } from './protocol-types'
import {
  isRuntimeSteerTurnId,
  type ChatAssistantTurn,
  type ChatMessage,
  type ChatUserTurn,
  type ContentBlock,
  type ErrorBlock,
} from './types'
import { isRuntimeRunActive, type RuntimeTranscriptSlice } from './runtime-projection'

type RuntimeChatTurn = ChatUserTurn | ChatAssistantTurn

function isSameError(block: ErrorBlock, error: ErrorBlock): boolean {
  if (block.request_id && error.request_id) return block.request_id === error.request_id
  if (block.trace_id && error.trace_id) return block.trace_id === error.trace_id
  return error.code ? block.code === error.code : !block.code && block.content === error.content
}

function appendRuntimeErrors(messages: ContentBlock[], incoming: readonly UIMessage[]): void {
  for (const error of incoming.filter(block => block.type === 'error')) {
    const known = messages.some(block => block.type === 'error' && isSameError(block, error))
    if (!known) messages.push({ ...error, id: messages.reduce((max, block) => Math.max(max, block.id), -1) + 1 })
  }
}

export function insertRuntimeTurns(
  messages: ChatMessage[],
  turns: RuntimeChatTurn[],
  fallbackIndex: number,
): void {
  let cursor = 0
  for (const turn of turns) {
    let index: number
    if (turn.turnPosition !== undefined) {
      const position = turn.turnPosition
      index = messages.findIndex((other, i) =>
        i >= cursor && (other.turnPosition === undefined || other.turnPosition > position),
      )
      if (index < 0) index = messages.length
    } else if (isRuntimeSteerTurnId(turn.turnId)) {
      index = messages.length
    } else {
      index = Math.max(cursor, fallbackIndex)
    }
    messages.splice(index, 0, turn)
    cursor = index + 1
  }
}

export function markRuntimeTurn(
  turn: RuntimeChatTurn,
  slice: RuntimeTranscriptSlice,
  originalUser: boolean,
): RuntimeChatTurn {
  const steered = Boolean(turn.turnId) && (slice.steerTurnIds ?? []).includes(turn.turnId!)
  const nestedAssistantSegment = turn.role === 'assistant' && Boolean(turn.turnId) && (
    isRuntimeSteerTurnId(turn.turnId)
    || slice.turns.some(other => other.role === 'user' && other.turn_id.trim() === turn.turnId)
  )
  if (originalUser || !turn.turnId || (turn.role === 'assistant' && !nestedAssistantSegment)) {
    turn.turnId = slice.turnId
    turn.turnPosition ??= slice.turnPosition
  }
  turn.runtimeRunId = slice.runId
  if (turn.role === 'user' && steered) turn.runtimeSteer = true
  if (turn.role === 'user' && slice.continuation) turn.runtimeContinuation = true
  turn.__optimistic = false
  if (turn.role === 'assistant') turn.streaming = slice.streaming
  return turn
}

export type ErrorDetails = Pick<ErrorBlock, 'code' | 'content' | 'args' | 'request_id' | 'trace_id'>

function fillErrorBlockDetails(block: ErrorBlock, source: ErrorDetails): void {
  if (!block.code || block.code !== source.code) return
  if (!block.request_id && !block.trace_id && (source.request_id || source.trace_id)) {
    block.request_id = source.request_id
    block.trace_id = source.trace_id
  }
  if (!block.args && source.args) {
    block.args = source.args
    if (source.content) block.content = source.content
    return
  }
  if (!block.content) block.content = source.content
}

export function inheritErrorDetails(next: ChatAssistantTurn, current: ChatAssistantTurn): void {
  const known = current.messages.filter(isErrorBlock)
  if (known.length === 0) return
  for (const block of next.messages.filter(isErrorBlock)) {
    const source = known.find(other => other.code === block.code)
    if (source) fillErrorBlockDetails(block, source)
  }
}

export function fillTurnErrorDetails(turn: ChatAssistantTurn, source: ErrorDetails): boolean {
  const blocks = turn.messages.filter(isErrorBlock)
  for (const block of blocks) fillErrorBlockDetails(block, source)
  return blocks.length > 0
}

function isErrorBlock(block: ContentBlock): block is ErrorBlock {
  return block.type === 'error'
}

export function reconcileRuntimeTurns(
  existing: RuntimeChatTurn[],
  incoming: RuntimeChatTurn[],
  slice: RuntimeTranscriptSlice,
): RuntimeChatTurn[] {
  const used = new Set<RuntimeChatTurn>()
  const resolved = incoming.map((next) => {
    const current = existing.find(turn =>
      !used.has(turn)
      && turn.role === next.role
      && turn.turnId === next.turnId,
    )
    if (!current) return next
    used.add(current)
    if (slice.status === 'completed' && !slice.operation
      && current.role === 'assistant' && current.settled && current.messages.length > 0) {
      return current
    }
    // A completed retry can be replayed over its own persisted replacement.
    // Keep the stored user row as the history cursor for that same turn.
    if (!isRuntimeRunActive(slice.status) && current.role === 'user' && current.settled
      && (!slice.operation || (next.role === 'user' && current.turnId === slice.turnId && current.text === next.text))) {
      return current
    }
    if (current.role === 'assistant' && next.role === 'assistant') inheritErrorDetails(next, current)
    const renderId = current.id
    const settledPosition = current.turnPosition ?? next.turnPosition
    if (current.role === 'assistant' && next.role === 'assistant'
      && current.turnPosition !== undefined && !next.streaming
      && current.messages.some(block => block.type !== 'error' && block.type !== 'status')
      && next.messages.every(block => block.type === 'error' || block.type === 'status')) {
      const messages = [...current.messages]
      appendRuntimeErrors(messages, next.messages)
      next.messages = messages
    }
    Object.assign(current, next, { id: renderId, turnPosition: settledPosition, settled: false })
    return current
  })
  if (!incoming.some(turn => turn.role === 'assistant')) {
    const assistant = existing.find(turn => turn.role === 'assistant')
    if (assistant && !used.has(assistant)) resolved.push(assistant)
  }
  if (!incoming.some(turn => turn.role === 'user')) {
    for (const user of existing) {
      if (user.role === 'user' && !used.has(user)) resolved.unshift(user)
    }
  }
  return resolved
}

export function admissibleRuntimeTurns<T extends ChatMessage>(
  messages: readonly ChatMessage[],
  slice: RuntimeTranscriptSlice,
  resolved: T[],
): T[] {
  if (isRuntimeRunActive(slice.status)) return resolved
  let newestSettled: number | undefined
  for (const turn of messages) {
    if (turn.settled !== true || turn.turnPosition === undefined) continue
    if (newestSettled === undefined || turn.turnPosition > newestSettled) {
      newestSettled = turn.turnPosition
    }
  }
  if (newestSettled === undefined) return resolved
  const onScreenTurnIds = new Set<string>()
  for (const turn of messages) {
    const turnId = turn.turnId?.trim()
    if (turnId) onScreenTurnIds.add(turnId)
  }
  const settledWindow = newestSettled
  return resolved.filter((turn) => {
    if (messages.includes(turn)) return true
    const turnId = turn.turnId?.trim()
    if (turnId && onScreenTurnIds.has(turnId)) return true
    return turn.turnPosition === undefined || turn.turnPosition > settledWindow
  })
}
