export interface UIAttachment {
  id?: string
  type: string
  path?: string
  url?: string
  base64?: string
  name?: string
  content_hash?: string
  bot_id?: string
  mime?: string
  size?: number
  storage_key?: string
  metadata?: Record<string, unknown>
}

export interface UIReplyRef {
  message_id?: string
  sender?: string
  preview?: string
  attachments?: UIAttachment[]
}

export interface UIForwardRef {
  message_id?: string
  from_user_id?: string
  from_conversation_id?: string
  sender?: string
  date?: number
}

export interface UITextMessage {
  id: number
  type: 'text'
  content: string
}

export interface UIReasoningTiming {
  duration_ms: number
}

export interface UIReasoningMessage {
  id: number
  type: 'reasoning'
  content: string
  reasoning_timing?: UIReasoningTiming
}

export interface UIErrorMessage {
  request_id?: string
  trace_id?: string
  id: number
  type: 'error'
  code?: string
  content: string
  args?: Record<string, string>
}

export interface UINoticeMessage {
  id: number
  type: 'notice'
  name?: string
  content: string
  args?: Record<string, string>
}
