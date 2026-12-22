import { getMessages, type Messages } from '@/infra/i18n'
import {
  BOT_AGENT_RUNTIME_ACP,
  BOT_AGENT_RUNTIME_CLAUDE_CODE,
  BOT_AGENT_RUNTIME_CODEX,
  BOT_AGENT_RUNTIME_GROK_BUILD,
  DIRECT_BOT_AGENT_RUNTIMES,
  botAgentName,
  botAgentProvider,
  externalAgentDisplayName,
  isDirectBotAgentRuntime,
  normalizeAgentID,
  normalizeBotAgentRuntime,
  type BotAgentRuntime,
  type DirectBotAgentRuntime,
} from '@/shared/format'
import type { CronLocale } from './cron-pattern'

export {
  BOT_AGENT_RUNTIME_ACP,
  BOT_AGENT_RUNTIME_CLAUDE_CODE,
  BOT_AGENT_RUNTIME_CODEX,
  BOT_AGENT_RUNTIME_GROK_BUILD,
  DIRECT_BOT_AGENT_RUNTIMES,
  botAgentName,
  botAgentProvider,
  externalAgentDisplayName,
  isDirectBotAgentRuntime,
  normalizeAgentID,
  normalizeBotAgentRuntime,
  type BotAgentRuntime,
  type DirectBotAgentRuntime,
}

export type ScheduleRuntimeType = '' | 'acp_agent' | DirectBotAgentRuntime

export interface BotAgentLike {
  readonly id?: string
  readonly name?: string
  readonly runtime?: string
  readonly enabled?: boolean
  readonly metadata?: Readonly<Record<string, unknown>>
}

export interface SessionLike {
  readonly id?: string
  readonly title?: string
  readonly type?: string
  readonly session_mode?: string
  readonly runtime_type?: string
  readonly bot_agent_id?: string
  readonly workdir_id?: string
  readonly metadata?: Readonly<Record<string, unknown>>
  readonly runtime_metadata?: Readonly<Record<string, unknown>>
  readonly route_metadata?: Readonly<Record<string, unknown>> | null
}

export interface ScheduleRecordLike {
  readonly id?: string
  readonly name?: string
  readonly description?: string
  readonly command?: string
  readonly pattern?: string
  readonly enabled?: boolean
  readonly current_calls?: number
  readonly max_calls?: number
  readonly max_run_seconds?: number
  readonly notify_policy?: 'important' | 'every_run'
  readonly contact_via_channels?: boolean
  readonly run_target?: string
  readonly target_session_id?: string
  readonly runtime_type?: string
  readonly bot_agent_id?: string
  readonly acp_agent_id?: string
  readonly model_id?: string
  readonly acp_model_id?: string
  readonly reasoning_effort?: string
  readonly workdir_id?: string
  readonly created_at?: string
  readonly updated_at?: string
}

export interface ScheduleExecutionForm {
  readonly runTarget: 'new_session' | 'existing_session'
  readonly targetSessionId: string
  readonly runtimeType: ScheduleRuntimeType
  readonly botAgentId: string
  readonly acpAgentId: string
  readonly modelId: string
  readonly acpModelId: string
  readonly reasoningEffort: string
  readonly workdirId: string
}

// The scheduler stops scanning a task once its lifetime count reaches
// the limit. Turning it back on does not reset the count.
export function scheduleLimitReached(limit: number | null | undefined, used = 0): boolean {
  return limit != null && used >= limit
}

export function isAgentRuntimeType(
  runtimeType: string | undefined,
): runtimeType is 'acp_agent' | DirectBotAgentRuntime {
  return runtimeType === 'acp_agent' || isDirectBotAgentRuntime(runtimeType)
}

export function sessionRuntimeForAgent(
  agent: Pick<BotAgentLike, 'runtime'> | undefined,
): 'acp_agent' | DirectBotAgentRuntime {
  const runtime = normalizeBotAgentRuntime(agent?.runtime)
  return isDirectBotAgentRuntime(runtime) ? runtime : 'acp_agent'
}

export function normalizedSessionMode(session: Pick<SessionLike, 'type' | 'session_mode'>): string {
  const mode = (session.session_mode ?? '').trim()
  if (mode) return mode
  const legacyType = (session.type ?? '').trim()
  if (legacyType === 'acp_agent') return 'chat'
  return legacyType || 'chat'
}

export function normalizedRuntimeType(session: Pick<SessionLike, 'type' | 'runtime_type'>): string {
  const runtimeType = (session.runtime_type ?? '').trim()
  if (runtimeType) return runtimeType
  return (session.type ?? '').trim() === 'acp_agent' ? 'acp_agent' : 'model'
}

export function sessionAgentProvider(
  runtimeType: unknown,
  session: Pick<SessionLike, 'bot_agent_id' | 'metadata' | 'runtime_metadata'>,
  agents: readonly Pick<BotAgentLike, 'id' | 'runtime' | 'metadata'>[] | undefined,
): string {
  const runtime = normalizeBotAgentRuntime(runtimeType)
  if (isDirectBotAgentRuntime(runtime)) return runtime
  const botAgentId = session.bot_agent_id?.trim()
  if (botAgentId) {
    return botAgentProvider(agents?.find((agent) => agent.id === botAgentId))
  }
  return normalizeAgentID(session.runtime_metadata?.acp_agent_id ?? session.metadata?.acp_agent_id)
}

export function routeConversationLabel(
  session: Pick<SessionLike, 'route_metadata'> | null | undefined,
): string {
  const meta = session?.route_metadata ?? {}
  return (
    (typeof meta.conversation_name === 'string' ? meta.conversation_name.trim() : '')
    || (typeof meta.sender_display_name === 'string' ? meta.sender_display_name.trim() : '')
    || (typeof meta.sender_username === 'string' ? meta.sender_username.trim() : '')
    || ''
  )
}

export function resolveSessionDisplayTitle(
  session: SessionLike,
  m: Messages = getMessages(),
): string {
  return (session.title ?? '').trim() || routeConversationLabel(session) || m.chat_untitledSession()
}

export function defaultExecutionForm(): ScheduleExecutionForm {
  return {
    runTarget: 'new_session',
    targetSessionId: '',
    runtimeType: '',
    botAgentId: '',
    acpAgentId: '',
    modelId: '',
    acpModelId: '',
    reasoningEffort: '',
    workdirId: '',
  }
}

export function hydrateExecutionForm(schedule: ScheduleRecordLike): ScheduleExecutionForm {
  return {
    runTarget: schedule.run_target === 'existing_session' ? 'existing_session' : 'new_session',
    targetSessionId: schedule.target_session_id ?? '',
    runtimeType: isAgentRuntimeType(schedule.runtime_type) ? schedule.runtime_type : '',
    botAgentId: schedule.bot_agent_id ?? '',
    acpAgentId: schedule.acp_agent_id ?? '',
    modelId: schedule.model_id ?? '',
    acpModelId: schedule.acp_model_id ?? '',
    reasoningEffort: schedule.reasoning_effort ?? '',
    workdirId: schedule.workdir_id ?? '',
  }
}

export function buildExecutionRequestBlock(
  execution: ScheduleExecutionForm,
  maxRunMinutes: number,
) {
  return {
    max_run_seconds: maxRunMinutes * 60,
    run_target: execution.runTarget,
    target_session_id: execution.targetSessionId || undefined,
    runtime_type:
      execution.runTarget === 'new_session' && execution.runtimeType
        ? execution.runtimeType
        : undefined,
    bot_agent_id:
      execution.runTarget === 'new_session' && execution.botAgentId
        ? execution.botAgentId
        : undefined,
    acp_agent_id:
      execution.runTarget === 'new_session' && execution.acpAgentId
        ? execution.acpAgentId
        : undefined,
    model_id: execution.modelId || undefined,
    acp_model_id: execution.acpModelId || undefined,
    reasoning_effort: execution.reasoningEffort || undefined,
    workdir_id:
      execution.runTarget === 'new_session' && execution.workdirId
        ? execution.workdirId
        : undefined,
  }
}

export function resolveCronLocale(locale: string): CronLocale {
  const normalized = locale.toLowerCase()
  if (normalized.startsWith('zh')) return 'zh'
  if (normalized.startsWith('ja')) return 'ja'
  return 'en'
}

export function resolveSystemTimezone(): string {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || 'UTC'
  } catch {
    return 'UTC'
  }
}

export function scheduleDeleteConfirmMessage(
  schedule: Pick<ScheduleRecordLike, 'name' | 'run_target'> | null | undefined,
  m: Messages = getMessages(),
): string {
  const name = schedule?.name?.trim() || m.bots_schedule_title()
  if (schedule?.run_target === 'existing_session') {
    return m.bots_schedule_deleteConfirm({ name })
  }
  return m.bots_schedule_deleteConfirmRunSessions({ name })
}
