export interface UIAttachment {
  type: string
  name?: string
  mime?: string
  size?: number
  storage_key?: string
  url?: string
}

export interface UITextMessage {
  id: number
  type: 'text'
  content: string
}

export interface UIReasoningMessage {
  id: number
  type: 'reasoning'
  content: string
}

export interface UIErrorMessage {
  id: number
  type: 'error'
  content: string
}

export interface UINoticeMessage {
  id: number
  type: 'notice'
  content: string
}
