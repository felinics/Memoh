import type {
  ChatMessage,
  ToolCallBlock,
  UIToolApproval,
  UIUserInput,
} from '@memohai/core/chat-engine'

export interface PendingApprovalItem {
  approval: UIToolApproval
  block: ToolCallBlock
  turnId: string
  messageId: string
}

export type PendingPrompt =
  | {
      kind: 'tool_approval'
      approval: UIToolApproval
      block: ToolCallBlock
      turnId: string
      messageId: string
    }
  | {
      kind: 'user_input'
      userInput: UIUserInput
      block: ToolCallBlock
      turnId: string
      messageId: string
    }

/**
 * Pure FIFO projection of actionable pending tool approvals.
 * Filters out zombie pending approvals (`status === 'pending' && can_approve === false`),
 * which remain inline read-only in the transcript and must not occupy the approval queue head.
 */
export function selectPendingApprovals(messages: readonly ChatMessage[]): PendingApprovalItem[] {
  const queue: PendingApprovalItem[] = []
  const seen = new Set<string>()

  for (const message of messages) {
    if (message.role !== 'assistant') continue
    for (const block of message.messages) {
      if (block.type !== 'tool') continue
      const approval = block.approval
      if (!approval) continue
      if (approval.status !== 'pending') continue
      if (approval.can_approve === false) continue
      const id = approval.approval_id?.trim() ?? ''
      if (!id || seen.has(id)) continue
      seen.add(id)
      queue.push({
        approval,
        block,
        turnId: message.turnId ?? message.id,
        messageId: message.id,
      })
    }
  }

  return queue
}

/**
 * Reverse-scans the transcript to locate the latest actionable pending decision
 * (`user_input` or `tool_approval`) for the dual-slot decision banner.
 */
export function findLatestPendingPrompt(
  messages: readonly ChatMessage[],
): PendingPrompt | null {
  for (let i = messages.length - 1; i >= 0; i -= 1) {
    const message = messages[i]
    if (!message || message.role !== 'assistant') continue
    for (let j = message.messages.length - 1; j >= 0; j -= 1) {
      const block = message.messages[j]
      if (!block || block.type !== 'tool') continue
      const userInput = block.userInput
      if (userInput && userInput.status === 'pending' && userInput.can_respond !== false) {
        return {
          kind: 'user_input',
          userInput,
          block,
          turnId: message.turnId ?? message.id,
          messageId: message.id,
        }
      }
      const approval = block.approval
      if (approval && approval.status === 'pending' && approval.can_approve !== false) {
        return {
          kind: 'tool_approval',
          approval,
          block,
          turnId: message.turnId ?? message.id,
          messageId: message.id,
        }
      }
    }
  }
  return null
}
