import type {
  UIAttachment,
  UIErrorMessage,
  UINoticeMessage,
  UIReasoningMessage,
  UITextMessage,
} from './protocol-types'

export type TextBlock = UITextMessage
export type ThinkingBlock = UIReasoningMessage
export type AttachmentItem = UIAttachment
export type ErrorBlock = UIErrorMessage
export type NoticeBlock = UINoticeMessage

export interface ToolCallBlock {
  type: 'tool'
  id: number
  toolCallId: string
  name: string
  title: string
  input: unknown
  result: unknown
  done: boolean
}

export type ContentBlock =
  | TextBlock
  | ThinkingBlock
  | ToolCallBlock
  | ErrorBlock
  | NoticeBlock

export interface ChatUserTurn {
  id: string
  role: 'user'
  text: string
  attachments: AttachmentItem[]
  timestamp: string
  streaming: boolean
  turnId?: string
  __optimistic?: boolean
}

export interface ChatAssistantTurn {
  id: string
  role: 'assistant'
  messages: ContentBlock[]
  timestamp: string
  streaming: boolean
  turnId?: string
  settled?: boolean
  __optimistic?: boolean
}

export type ChatMessage = ChatUserTurn | ChatAssistantTurn
