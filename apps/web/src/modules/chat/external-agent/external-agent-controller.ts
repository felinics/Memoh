import {
  BOT_AGENT_RUNTIME_ACP,
  isDirectBotAgentRuntime,
  type BotAgentRuntime,
  type ExternalAgentSessionInput,
} from '@memohai/core/chat-engine'

export interface ExternalAgentDraftStage extends ExternalAgentSessionInput {
  runtime: BotAgentRuntime
  planMode: boolean
}

export interface CreatedExternalAgentSession {
  id: string
  bot_id: string
  runtime_type: string
  agent_id?: string
  [key: string]: unknown
}

export function externalAgentDraft(input: ExternalAgentSessionInput): ExternalAgentDraftStage {
  return {
    ...input,
    runtime: input.runtime ?? BOT_AGENT_RUNTIME_ACP,
    // Missing means inherit the agent preset. Claude Code's explicit
    // 'default' instead requests manual approval, even on a permissive agent.
    permissionMode: input.permissionMode?.trim() || undefined,
    planMode: input.planMode === true,
  }
}

export function isExternalAgentRuntimeType(runtimeType: string | null | undefined): boolean {
  const normalized = (runtimeType ?? '').trim().toLowerCase()
  if (!normalized || normalized === 'model' || normalized === 'native') return false
  return normalized === 'acp_agent'
    || normalized === BOT_AGENT_RUNTIME_ACP
    || isDirectBotAgentRuntime(normalized)
}
