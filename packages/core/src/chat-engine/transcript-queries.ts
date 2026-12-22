import type { ChatAssistantTurn, ChatMessage, ChatUserTurn } from './types'

export function findTurnByTurnId(messages: readonly ChatMessage[], turnId: string, role: 'user'): ChatUserTurn | null
export function findTurnByTurnId(messages: readonly ChatMessage[], turnId: string, role: 'assistant'): ChatAssistantTurn | null
export function findTurnByTurnId(
  messages: readonly ChatMessage[],
  turnId: string,
  role: 'user' | 'assistant',
): ChatUserTurn | ChatAssistantTurn | null {
  const id = turnId.trim()
  if (!id) return null
  for (const turn of messages) {
    if (turn.role === role && turn.turnId?.trim() === id) return turn
  }
  return null
}
