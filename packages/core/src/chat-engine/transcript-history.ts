import type {
  UIMessage,
  UISystemTurn,
  UITurn,
} from './protocol-types'
import {
  messageIdentityId,
  nextId,
  normalizeAttachment,
  normalizeForwardRef,
  normalizeReplyRef,
  normalizeTimestamp,
  resolveIsSelf,
  skillActivationTextFromRaw,
  sortChatMessages,
} from './normalize'
import {
  isBackgroundTaskActive,
  normalizeBackgroundTask,
  reconcileBackgroundTasksInMessages,
} from './background-tasks'
import { inheritErrorDetails } from './runtime-transcript-merge'
import type {
  ChatMessage,
  ContentBlock,
  ToolCallBlock,
} from './types'

export function turnIdentityKey(turn: ChatMessage): string {
  if (turn.role === 'system') return ''
  const turnId = turn.turnId?.trim() ?? ''
  return turnId ? `${turnId}:${turn.role}` : ''
}

/**
 * Hand prior render keys to incoming settled twins so live -> settled
 * handovers never remount list items. Stored DB ids survive on `serverId` for
 * pagination cursors.
 */
export function adoptRenderIdentity(existingMessages: readonly ChatMessage[], incoming: ChatMessage[]): void {
  if (existingMessages.length === 0 || incoming.length === 0) return
  const byStoredId = new Map<string, ChatMessage>()
  const unnamedByIdentity = new Map<string, ChatMessage[]>()
  for (const existing of existingMessages) {
    const storedId = existing.settled === true ? messageIdentityId(existing) : ''
    if (storedId) {
      if (!byStoredId.has(storedId)) byStoredId.set(storedId, existing)
      continue
    }
    const key = turnIdentityKey(existing)
    if (!key) continue
    const unnamed = unnamedByIdentity.get(key)
    if (unnamed) unnamed.push(existing)
    else unnamedByIdentity.set(key, [existing])
  }

  const claimed = new Set<string>()
  const unmatched: ChatMessage[] = []
  for (const twin of incoming) {
    const prior = byStoredId.get(messageIdentityId(twin))
    if (!prior) {
      unmatched.push(twin)
      continue
    }
    claimed.add(prior.id)
    if (twin.id === prior.id) continue
    twin.serverId = twin.serverId ?? twin.id
    twin.id = prior.id
  }
  for (const twin of unmatched) {
    const key = turnIdentityKey(twin)
    if (!key) continue
    const prior = unnamedByIdentity.get(key)?.shift()
    if (!prior || twin.id === prior.id || claimed.has(prior.id)) continue
    claimed.add(prior.id)
    twin.serverId = twin.serverId ?? twin.id
    twin.id = prior.id
  }
}

export interface TranscriptHistoryDeps {
  messages: ChatMessage[]
  /** Optional current user id resolver for `resolveIsSelf` on channel messages. */
  getCurrentUserId?: () => string | undefined
  /** Current runtime authority distinguishing missing DB rows from vanished turns. */
  isTurnRuntimeOwned?: (turnId: string) => boolean
}

export function createTranscriptHistory(deps: TranscriptHistoryDeps) {
  function normalizeUIMessage(msg: UIMessage): ContentBlock {
    switch (msg.type) {
      case 'tool': {
        const backgroundTask = normalizeBackgroundTask(msg.background_task)
        const block: ToolCallBlock = {
          ...msg,
          tool_call_id: typeof msg.tool_call_id === 'string' ? msg.tool_call_id : '',
          name: typeof msg.name === 'string' ? msg.name : '',
          toolCallId: typeof msg.tool_call_id === 'string' ? msg.tool_call_id : '',
          toolName: typeof msg.name === 'string' ? msg.name : '',
          result: msg.output ?? null,
          running: backgroundTask
            ? isBackgroundTaskActive(backgroundTask)
            : Boolean(msg.running),
          done: backgroundTask
            ? !isBackgroundTaskActive(backgroundTask)
            : !msg.running,
          approval: msg.approval,
          userInput: msg.user_input,
          backgroundTask: backgroundTask ?? undefined,
          progress: Array.isArray(msg.progress) ? [...msg.progress] : undefined,
        }
        return block
      }
      case 'attachments':
        return {
          ...msg,
          attachments: Array.isArray(msg.attachments)
            ? msg.attachments.map(normalizeAttachment)
            : [],
        }
      case 'status':
        return {
          ...msg,
          name: typeof msg.name === 'string' ? msg.name : '',
        }
      case 'text':
      case 'reasoning':
      case 'error':
      case 'notice':
      case 'command':
        // Go's UIMessage carries `json:"content,omitempty"`, so empty strings are omitted
        // on the wire (initial deltas, code-only notices/errors/commands). Normalize once here.
        return {
          ...msg,
          content: typeof msg.content === 'string' ? msg.content : '',
        }
      default:
        return { ...(msg as ContentBlock) }
    }
  }

  function normalizeTurn(turn: UITurn): ChatMessage {
    if (turn.role === 'user') {
      const userMessageKind = (turn.user_message_kind ?? '').trim()
        || (turn.skill_activation ? 'skill_activation' : undefined)
      return {
        id: String(turn.id ?? nextId()),
        turnId: turn.turn_id,
        turnPosition: turn.turn_position ?? undefined,
        role: 'user',
        text: turn.skill_activation
          ? skillActivationTextFromRaw(turn.text ?? '', turn.skill_activation)
          : turn.text ?? '',
        userMessageKind,
        skillActivation: turn.skill_activation,
        attachments: (turn.attachments ?? []).map(normalizeAttachment),
        reply: normalizeReplyRef(turn.reply),
        forward: normalizeForwardRef(turn.forward),
        timestamp: normalizeTimestamp(turn.timestamp),
        platform: (turn.platform ?? '').trim() || undefined,
        senderDisplayName: (turn.sender_display_name ?? '').trim() || undefined,
        senderAvatarUrl: (turn.sender_avatar_url ?? '').trim() || undefined,
        senderUserId: (turn.sender_user_id ?? '').trim() || undefined,
        externalMessageId: (turn.external_message_id ?? '').trim() || undefined,
        streaming: false,
        isSelf: resolveIsSelf(turn, deps.getCurrentUserId?.()),
      }
    }
    if (turn.role === 'system') {
      const task = normalizeBackgroundTask((turn as UISystemTurn).background_task)
        ?? { taskId: String(turn.id ?? nextId()), status: 'completed' }
      return {
        id: String(turn.id ?? `system-${task.taskId}`),
        turnId: turn.turn_id,
        turnPosition: turn.turn_position ?? undefined,
        role: 'system',
        kind: 'background_task',
        backgroundTask: task,
        timestamp: normalizeTimestamp(turn.timestamp),
        platform: (turn.platform ?? '').trim() || undefined,
        streaming: false,
      }
    }
    return {
      id: String(turn.id ?? nextId()),
      turnId: turn.turn_id,
      turnPosition: turn.turn_position ?? undefined,
      role: 'assistant',
      ...(turn.runtime_forkable !== undefined ? { runtimeForkable: turn.runtime_forkable } : {}),
      messages: (turn.messages ?? []).map(normalizeUIMessage),
      timestamp: normalizeTimestamp(turn.timestamp),
      platform: (turn.platform ?? '').trim() || undefined,
      externalMessageId: (turn.external_message_id ?? '').trim() || undefined,
      streaming: false,
    }
  }

  function normalizeTurns(items: UITurn[], _targetSessionId?: string) {
    const normalized = items.map(normalizeTurn)
    for (const turn of normalized) turn.settled = true
    reconcileBackgroundTasksInMessages(normalized)
    return normalized
  }

  function inheritLiveErrorDetails(incoming: ChatMessage[]) {
    const byId = new Map(deps.messages.map(turn => [turn.id, turn]))
    for (const twin of incoming) {
      const prior = byId.get(twin.id)
      if (twin.role === 'assistant' && prior?.role === 'assistant') inheritErrorDetails(twin, prior)
    }
  }

  function isLiveBoundaryTurn(turn: ChatMessage): boolean {
    if (turn.role === 'system') return false
    const turnId = turn.turnId?.trim() ?? ''
    if (!turnId) return turn.__optimistic === true
    return deps.isTurnRuntimeOwned?.(turnId) === true
  }

  function mergeRetainedByPosition(next: ChatMessage[], retained: ChatMessage[]): ChatMessage[] {
    if (retained.length === 0) return next
    const merged = [...next]
    for (const turn of retained) {
      const position = turn.turnPosition
      const index = position === undefined
        ? -1
        : merged.findIndex(settled =>
            settled.turnPosition !== undefined && settled.turnPosition > position)
      if (index < 0) merged.push(turn)
      else merged.splice(index, 0, turn)
    }
    return merged
  }

  function replaceMessages(
    items: UITurn[],
    targetSessionId?: string,
    options?: { preserveLive?: boolean },
  ) {
    const next = normalizeTurns(items, targetSessionId)
    adoptRenderIdentity(deps.messages, next)
    inheritLiveErrorDetails(next)
    if (options?.preserveLive === false) {
      deps.messages.splice(0, deps.messages.length, ...next)
      return
    }
    const settledKeys = new Set(
      next.map(turnIdentityKey).filter(key => key !== ''),
    )
    const retained = deps.messages.filter(turn =>
      isLiveBoundaryTurn(turn) && !settledKeys.has(turnIdentityKey(turn)),
    )
    deps.messages.splice(0, deps.messages.length, ...mergeRetainedByPosition(next, retained))
  }

  function mergeMessages(items: UITurn[], targetSessionId?: string) {
    const incoming = normalizeTurns(items, targetSessionId)
    adoptRenderIdentity(deps.messages, incoming)
    inheritLiveErrorDetails(incoming)
    const merged = new Map<string, ChatMessage>()
    for (const item of deps.messages) merged.set(item.id, item)
    for (const item of incoming) merged.set(item.id, item)
    deps.messages.splice(
      0,
      deps.messages.length,
      ...sortChatMessages([...merged.values()]),
    )
  }

  return {
    normalizeTurn,
    normalizeTurns,
    replaceMessages,
    mergeMessages,
  }
}
