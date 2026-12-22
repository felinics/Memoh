import { structuredToolResult, type ContentBlock } from '@memohai/core/chat-engine'

export function isNotifyNotice(block: ContentBlock) {
  if (block.type !== 'tool' || block.toolName !== 'notify_user' || block.running) return false
  const status = structuredToolResult(block.result).status
  return status === 'notified' || status === 'already_notified'
}
