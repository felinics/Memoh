export interface ChatReplyEvent {
  readonly userId: string
  readonly teamId: string
  readonly conversationId: string
  readonly messageId: string
  readonly status: 'completed' | 'failed'
}

const replies = new EventTarget()

export function subscribeChatReply(listener: (reply: ChatReplyEvent) => void): () => void {
  const receive = (event: Event) => listener((event as CustomEvent<ChatReplyEvent>).detail)
  replies.addEventListener('reply', receive)
  return () => replies.removeEventListener('reply', receive)
}

export function publishChatReply(reply: ChatReplyEvent) {
  replies.dispatchEvent(new CustomEvent('reply', { detail: reply }))
}
