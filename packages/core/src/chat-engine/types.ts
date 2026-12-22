import type {
  ChatAttachment,
  RequestedSkillSelection,
  SessionSummary,
  UIAttachment,
  UIAttachmentsMessage,
  UICommandMessage,
  UIErrorMessage,
  UIForwardRef,
  UINoticeMessage,
  UIReasoningMessage,
  UIReplyRef,
  UISkillActivation,
  UIStatusMessage,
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

/**
 * Prefix of the synthetic turn_id the runtime projection assigns to a live
 * steer that has no durable history turn yet. Shared by projection, merge, and
 * scroll anchoring so the convention is defined once.
 */
export const RUNTIME_STEER_TURN_PREFIX = 'queue-steer:'

export function isRuntimeSteerTurnId(turnId: string | undefined | null): boolean {
  return typeof turnId === 'string' && turnId.startsWith(RUNTIME_STEER_TURN_PREFIX)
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
export type AttachmentBlock = UIAttachmentsMessage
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
  | AttachmentBlock
  | ErrorBlock
  | NoticeBlock
  | UICommandMessage
  | UIStatusMessage

export interface ChatViewTarget {
  botId: string
  sessionId: string | null
  viewId: string
}

export type ActiveChatTarget =
  | {
      kind: 'session'
      sessionId: string
      session: SessionSummary | null
      runtimeType: string
      isExternalAgent: boolean
      isPendingExternalAgent: false
      metadata: Record<string, unknown>
      explicitSelection: boolean
    }
  | {
      kind: 'draft-external-agent'
      sessionId: null
      session: null
      runtimeType: 'acp_agent' | DirectBotAgentRuntime
      isExternalAgent: true
      isPendingExternalAgent: true
      metadata: Record<string, unknown>
      explicitSelection: boolean
    }
  | {
      kind: 'draft-native'
      sessionId: null
      session: null
      runtimeType: 'model'
      isExternalAgent: false
      isPendingExternalAgent: false
      metadata: Record<string, unknown>
      explicitSelection: boolean
    }

export interface ChatUserTurn {
  id: string
  serverId?: string
  role: 'user'
  text: string
  userMessageKind?: string
  skillActivation?: UISkillActivation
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
  invocationId?: string
  turnId?: string
  /**
   * Immutable turn-level sequence. Both settled history and live runtime
   * frames carry one; an uncommitted steer stays unnumbered until its step commits.
   */
  turnPosition?: number
  /**
   * True once the turn has been read back from durable history. Distinct from
   * turnPosition, which a live turn also carries.
   */
  settled?: boolean
  runtimeRunId?: string
  runtimeContinuation?: boolean
  /** Set from the frame's steer turn ids, not read off the turn id's shape. */
  runtimeSteer?: boolean
  /**
   * Set by createOptimisticUserTurn / createOptimisticAssistantTurn and cleared
   * once the server twin replaces the optimistic row.
   */
  __optimistic?: boolean
}

export interface ChatAssistantTurn {
  runtimeForkable?: boolean
  id: string
  serverId?: string
  role: 'assistant'
  messages: ContentBlock[]
  timestamp: string
  platform?: string
  externalMessageId?: string
  streaming: boolean
  invocationId?: string
  turnId?: string
  turnPosition?: number
  settled?: boolean
  runtimeRunId?: string
  runtimeContinuation?: boolean
  runtimeSteer?: boolean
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
  turnPosition?: number
  settled?: boolean
}

export type ChatMessage = ChatUserTurn | ChatAssistantTurn | ChatSystemTurn

/**
 * A user turn the queue steered into a run that was already running.
 */
export function isRuntimeSteerUserTurn(
  message: { role: string, runtimeSteer?: boolean },
): boolean {
  return message.role === 'user' && message.runtimeSteer === true
}

/**
 * A user turn admitted from a durable follow-up continuation run.
 */
export function isRuntimeContinuationUserTurn(
  message: {
    role: string
    turnId?: string
    runtimeRunId?: string
    runtimeContinuation?: boolean
    runtimeSteer?: boolean
  },
): boolean {
  return message.role === 'user'
    && Boolean(message.runtimeRunId?.trim())
    && message.runtimeContinuation === true
    && Boolean(message.turnId?.trim())
    && !isRuntimeSteerUserTurn(message)
}

export type SendMessageStage = 'startup' | 'stream'

export interface SendMessageResult {
  ok: boolean
  messageSent?: boolean
  stage?: SendMessageStage
  error?: string
  errorCode?: string
  requestId?: string
  traceId?: string
  restoreInput?: string
  restoreAttachments?: ChatAttachment[]
  restoreRequestedSkills?: RequestedSkillSelection[]
  composerScope?: string
}

export interface SendMessageOptions {
  target?: ChatViewTarget
  modelId?: string
  reasoningEffort?: string
  workspaceTargetId?: string
  requestedSkills?: RequestedSkillSelection[]
  composerScope?: string
  restoreDraftOnFailure?: boolean
  onBeforeMessageSend?: () => void
  onModelPreferenceSettled?: () => void
  onBeforeTurnAppend?: (target: ChatViewTarget) => void
  onTurnAppendAborted?: () => void
}

export interface ChatWorkspaceTargetSnapshot {
  target_id: string
  kind?: string
  name?: string
}

export type ChatWorkspaceTargetSelectionSource = 'unset' | 'default' | 'session' | 'user'

export interface ExternalAgentSessionInput {
  permissionMode?: string
  planMode?: boolean
  botAgentId?: string
  runtime?: BotAgentRuntime
  agentId: string
  sessionMode?: 'chat' | 'discuss'
  projectPath?: string
  title?: string
  acpModelId?: string
  acpReasoningEffort?: string
}
