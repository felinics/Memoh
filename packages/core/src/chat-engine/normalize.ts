import type {
  UIAttachment,
  UIForwardRef,
  UIReplyRef,
  UISkillActivation,
  UIToolApproval,
  UIUserInput,
  UIUserTurn,
} from './protocol-types'
import type {
  ChatMessage,
  ToolCallBlock,
} from './types'

export const nextId = () => `${Date.now()}-${Math.floor(Math.random() * 1000)}`

export function createInvocationId(): string {
  const randomUuid = (globalThis as { crypto?: { randomUUID?: () => string } }).crypto?.randomUUID
  if (typeof randomUuid === 'function') return randomUuid.call(globalThis.crypto)
  return 'xxxxxxxx-xxxx-4xxx-yxxx-xxxxxxxxxxxx'.replace(/[xy]/g, (char) => {
    const rand = Math.floor(Math.random() * 16)
    const nibble = char === 'x' ? rand : (rand & 0x3) | 0x8
    return nibble.toString(16)
  })
}

export function normalizeTimestamp(value?: string | Date | number | null): string {
  if (value instanceof Date) {
    return Number.isNaN(value.getTime()) ? new Date().toISOString() : value.toISOString()
  }
  if (typeof value === 'number') {
    if (!Number.isFinite(value)) return new Date().toISOString()
    const parsed = new Date(value)
    return Number.isNaN(parsed.getTime()) ? new Date().toISOString() : parsed.toISOString()
  }
  const raw = typeof value === 'string' ? value.trim() : ''
  if (!raw) return new Date().toISOString()
  const parsed = new Date(raw)
  return Number.isNaN(parsed.getTime()) ? new Date().toISOString() : parsed.toISOString()
}

export function resolveIsSelf(turn: UIUserTurn, currentUserId?: string): boolean {
  const platform = (turn.platform ?? '').trim().toLowerCase()
  if (!platform || platform === 'local') return true
  const senderUserId = (turn.sender_user_id ?? '').trim()
  if (!senderUserId) return false
  const resolvedCurrentUserId = (currentUserId ?? '').trim()
  if (!resolvedCurrentUserId) return false
  return senderUserId === resolvedCurrentUserId
}

export function normalizeAttachment(att: UIAttachment): UIAttachment {
  return { ...att }
}

export function normalizeReplyRef(reply?: UIReplyRef): UIReplyRef | undefined {
  if (!reply) return undefined
  const normalized = {
    message_id: (reply.message_id ?? '').trim(),
    sender: (reply.sender ?? '').trim(),
    preview: (reply.preview ?? '').trim(),
    attachments: (reply.attachments ?? []).map(normalizeAttachment),
  }
  return normalized.message_id || normalized.sender || normalized.preview || normalized.attachments.length ? normalized : undefined
}

export function normalizeForwardRef(forward?: UIForwardRef): UIForwardRef | undefined {
  if (!forward) return undefined
  const normalized = {
    message_id: (forward.message_id ?? '').trim(),
    from_user_id: (forward.from_user_id ?? '').trim(),
    from_conversation_id: (forward.from_conversation_id ?? '').trim(),
    sender: (forward.sender ?? '').trim(),
    date: typeof forward.date === 'number' && Number.isFinite(forward.date) ? forward.date : undefined,
  }
  return normalized.message_id || normalized.from_user_id || normalized.from_conversation_id || normalized.sender || normalized.date
    ? normalized
    : undefined
}

/** The string-valued entries of an open record; undefined when there are none. */
export function stringRecord(record?: Record<string, unknown>): Record<string, string> | undefined {
  const out: Record<string, string> = {}
  for (const [key, value] of Object.entries(record ?? {})) {
    if (typeof value === 'string') out[key] = value
  }
  return Object.keys(out).length > 0 ? out : undefined
}

export function asRecord(value: unknown): Record<string, unknown> {
  return value && typeof value === 'object' ? value as Record<string, unknown> : {}
}

export function pickString(obj: Record<string, unknown>, ...keys: string[]): string {
  for (const key of keys) {
    const value = obj[key]
    if (typeof value === 'string' && value.trim()) return value.trim()
  }
  return ''
}

export function pickRawString(obj: Record<string, unknown>, ...keys: string[]): string {
  for (const key of keys) {
    const value = obj[key]
    if (typeof value === 'string' && value.length > 0) return value
  }
  return ''
}

export function structuredToolResult(result: unknown): Record<string, unknown> {
  const record = asRecord(result)
  const camel = asRecord(record.structuredContent)
  if (Object.keys(camel).length > 0) return camel
  const snake = asRecord(record.structured_content)
  return Object.keys(snake).length > 0 ? snake : record
}

export function taskIdFromToolBlock(block: ToolCallBlock): string {
  if (block.backgroundTask?.taskId) return block.backgroundTask.taskId
  const structured = structuredToolResult(block.result)
  const result = asRecord(block.result)
  return pickString(structured, 'task_id', 'taskId') || pickString(result, 'task_id', 'taskId')
}

export function skillActivationTextFromRaw(text: string, activation: UISkillActivation | undefined): string {
  const value = text.trim()
  if (!value || !activation) return value
  if (value.startsWith('The user activated the following skill for this turn without an additional prompt:')) {
    return ''
  }
  if (!value.startsWith('/')) return value
  const [head = '', ...rest] = value.split(/\s+/)
  const selector = head.replace(/^\//, '').split('@')[0]?.trim() ?? ''
  const matchesSkill = (activation.skills ?? []).some(skill => selector === skill.name?.trim())
  return matchesSkill ? rest.join(' ').trim() : ''
}

const turnRoleRank: Record<ChatMessage['role'], number> = { user: 0, assistant: 1, system: 2 }

export function sortChatMessages(items: ChatMessage[]): ChatMessage[] {
  return [...items].sort((a, b) => {
    // Turn positions are the authoritative order. A turn the database has not
    // numbered yet will be numbered after every turn that already is, so "no
    // position" sorts after every numbered turn.
    const ap = a.turnPosition
    const bp = b.turnPosition
    if (ap !== bp) {
      if (ap === undefined) return 1
      if (bp === undefined) return -1
      return ap - bp
    }
    // Inside one turn the request precedes the reply.
    const aTurn = a.turnId?.trim() ?? ''
    if (aTurn && aTurn === (b.turnId?.trim() ?? '') && a.role !== b.role) {
      return turnRoleRank[a.role] - turnRoleRank[b.role]
    }
    const at = Date.parse(a.timestamp)
    const bt = Date.parse(b.timestamp)
    if (!Number.isNaN(at) && !Number.isNaN(bt) && at !== bt) return at - bt
    return a.id.localeCompare(b.id)
  })
}

export function cloneToolApprovalState(approval: UIToolApproval): UIToolApproval {
  return { ...approval }
}

export function cloneUserInputState(userInput: UIUserInput): UIUserInput {
  return {
    ...userInput,
    questions: userInput.questions?.map(question => ({
      ...question,
      options: question.options?.map(option => ({ ...option })),
    })),
    answers: userInput.answers?.map(answer => ({
      ...answer,
      selected: answer.selected?.map(option => ({ ...option })),
    })),
  }
}

export function messageIdentityId(turn: ChatMessage): string {
  return (turn.serverId ?? turn.id).trim()
}

export interface SessionDescriptorShape {
  type?: string
  session_mode?: string
  runtime_type?: string
}

export function normalizedRuntimeType(session: SessionDescriptorShape): string {
  const runtimeType = (session.runtime_type ?? '').trim()
  if (runtimeType) return runtimeType
  return (session.type ?? '').trim() === 'acp_agent' ? 'acp_agent' : 'model'
}
