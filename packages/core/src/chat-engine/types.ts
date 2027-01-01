import type {
  UIAttachment,
  UIErrorMessage,
  UIForwardRef,
  UINoticeMessage,
  UIReasoningMessage,
  UIReplyRef,
  UITextMessage,
  UIToolApproval,
  UIToolMessage,
  UIUserInput,
} from './protocol-types'

export const BOT_AGENT_RUNTIME_ACP = 'acp'
export const BOT_AGENT_RUNTIME_CODEX = 'codex'
export const BOT_AGENT_RUNTIME_CLAUDE_CODE = 'claude-code'
export const BOT_AGENT_RUNTIME_GROK_BUILD = 'grok-build'

export const DIRECT_BOT_AGENT_RUNTIMES = [
  BOT_AGENT_RUNTIME_CODEX,
  BOT_AGENT_RUNTIME_CLAUDE_CODE,
  BOT_AGENT_RUNTIME_GROK_BUILD,
] as const

export type DirectBotAgentRuntime = typeof DIRECT_BOT_AGENT_RUNTIMES[number]

export type BotAgentRuntime =
  | typeof BOT_AGENT_RUNTIME_ACP
  | DirectBotAgentRuntime

export function isDirectBotAgentRuntime(value: unknown): value is DirectBotAgentRuntime {
  return (DIRECT_BOT_AGENT_RUNTIMES as readonly unknown[]).includes(value)
}

export interface BackgroundTask {
  taskId: string
  status: string
  event?: string
  botId?: string
  sessionId?: string
  command?: string
  agentId?: string
  agentSessionId?: string
  outputFile?: string
  outputTail?: string
  stream?: string
  chunk?: string
  exitCode?: number
  duration?: string
  stalled?: boolean
}

export type TextBlock = UITextMessage
export type ThinkingBlock = UIReasoningMessage
export type AttachmentItem = UIAttachment
export type ErrorBlock = UIErrorMessage
export type NoticeBlock = UINoticeMessage

export interface ToolCallBlock extends UIToolMessage {
  toolCallId: string
  toolName: string
  result: unknown | null
  done: boolean
  approval?: UIToolApproval
  userInput?: UIUserInput
  backgroundTask?: BackgroundTask
}

export type ContentBlock =
  | TextBlock
  | ThinkingBlock
  | ToolCallBlock
  | ErrorBlock
  | NoticeBlock

export interface ChatUserTurn {
  id: string
  serverId?: string
  role: 'user'
  text: string
  attachments: AttachmentItem[]
  reply?: UIReplyRef
  forward?: UIForwardRef
  timestamp: string
  platform?: string
  senderDisplayName?: string
  senderAvatarUrl?: string
  senderUserId?: string
  externalMessageId?: string
  streaming: boolean
  isSelf: boolean
  turnId?: string
  __optimistic?: boolean
}

export interface ChatAssistantTurn {
  id: string
  serverId?: string
  role: 'assistant'
  messages: ContentBlock[]
  timestamp: string
  platform?: string
  externalMessageId?: string
  streaming: boolean
  turnId?: string
  settled?: boolean
  __optimistic?: boolean
}

export interface ChatSystemTurn {
  id: string
  serverId?: string
  role: 'system'
  kind: 'background_task'
  backgroundTask: BackgroundTask
  timestamp: string
  platform?: string
  streaming: boolean
  turnId?: string
  settled?: boolean
}

export type ChatMessage = ChatUserTurn | ChatAssistantTurn | ChatSystemTurn
