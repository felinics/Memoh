import { BOT_AGENT_RUNTIME_CLAUDE_CODE, BOT_AGENT_RUNTIME_CODEX } from '@memohai/core/chat-engine'
import type { SessionCommand, SessionCommandResult } from '@/data'
import type { Messages } from '@/infra/i18n'
import { agentQuotaResetTime } from '@/shared/format'

// Native descriptions override the translated host defaults.
export function commandDescription(command: SessionCommand, m: Messages) {
  const descriptions: Record<string, () => string> = {
    'runtime.claudeCode.commands.status': m.runtime_claudeCode_commands_status_description,
    'runtime.claudeCode.commands.skills': m.runtime_claudeCode_commands_skills_description,
    'runtime.claudeCode.commands.mcp': m.runtime_claudeCode_commands_mcp_description,
    'runtime.claudeCode.commands.compact': m.runtime_claudeCode_commands_compact_description,
    'runtime.claudeCode.commands.goal': m.runtime_claudeCode_commands_goal_description,
    'runtime.codex.commands.review': m.runtime_codex_commands_review_description,
    'runtime.codex.commands.status': m.runtime_codex_commands_status_description,
    'runtime.codex.commands.skills': m.runtime_codex_commands_skills_description,
    'runtime.codex.commands.mcp': m.runtime_codex_commands_mcp_description,
    'runtime.codex.commands.compact': m.runtime_codex_commands_compact_description,
    'runtime.codex.commands.goal': m.runtime_codex_commands_goal_description,
    'runtime.grokBuild.commands.status': m.runtime_grokBuild_commands_status_description,
    'runtime.grokBuild.commands.compact': m.runtime_grokBuild_commands_compact_description,
  }
  const hints: Record<string, () => string> = {
    'runtime.claudeCode.commands.goal': m.runtime_claudeCode_commands_goal_input_hint,
    'runtime.codex.commands.review': m.runtime_codex_commands_review_input_hint,
    'runtime.codex.commands.goal': m.runtime_codex_commands_goal_input_hint,
  }
  const key = command.i18n_key ?? ''
  const description = command.description?.trim() || (Object.hasOwn(descriptions, key) ? descriptions[key]?.() : '')
  const hint = command.input_hint?.trim() || (Object.hasOwn(hints, key) ? hints[key]?.() : '')
  return [description, hint && m.chat_slash_agentCommandInputHint({ hint })].filter(Boolean).join(', ')
}

function record(value: unknown): Record<string, unknown> | undefined {
  return value !== null && typeof value === 'object' && !Array.isArray(value)
    ? value as Record<string, unknown>
    : undefined
}

// Summarize only fields whose meaning this command owns. Native dictionaries,
// schemas and future fields remain untouched in the JSON detail.
function commandSummary(command: string, data: unknown, m: Messages, locale: string): string | undefined {
  const labels: Record<string, () => string> = {
    session_id: m.runtime_result_fields_session_id,
    model: m.runtime_result_fields_model,
    permission_mode: m.runtime_result_fields_permission_mode,
    input_tokens: m.runtime_result_fields_input_tokens,
    output_tokens: m.runtime_result_fields_output_tokens,
    cache_read_input_tokens: m.runtime_result_fields_cache_read_input_tokens,
    cache_creation_input_tokens: m.runtime_result_fields_cache_creation_input_tokens,
    thread_id: m.runtime_result_fields_thread_id,
    status: m.runtime_result_fields_status,
    tokens: m.runtime_result_fields_tokens,
    context_window: m.runtime_result_fields_context_window,
    limits: m.runtime_result_fields_limits,
    primary: m.runtime_result_fields_primary,
    secondary: m.runtime_result_fields_secondary,
  }
  const scalar = (value: unknown): string => typeof value === 'number'
    ? value.toLocaleString(locale)
    : value == null ? m.runtime_result_unknown() : String(value)
  if (command === 'status') {
    const status = record(data)
    if (!status) return undefined
    const lines: string[] = []
    const fields = (source: Record<string, unknown>, keys: string[]) => {
      for (const key of keys) {
        if (key in source && (source[key] === null || typeof source[key] !== 'object')) {
          lines.push(`${labels[key]?.() ?? key}: ${scalar(source[key])}`)
        }
      }
    }
    fields(status, ['session_id', 'thread_id', 'model', 'permission_mode', 'status', 'tokens', 'context_window', 'limits'])
    const usage = record(status.usage)
    if (usage) fields(usage, ['input_tokens', 'output_tokens', 'cache_read_input_tokens', 'cache_creation_input_tokens'])
    const limits = record(status.limits)
    for (const key of ['primary', 'secondary']) {
      const window = record(limits?.[key])
      if (typeof window?.usedPercent === 'number') {
        const reset = typeof window.resetsAt === 'number' ? new Date(window.resetsAt * 1000) : null
        const resets = reset && Number.isFinite(reset.getTime())
          ? `, ${m.runtime_result_resets({ time: agentQuotaResetTime(reset.toISOString(), locale) })}`
          : ''
        lines.push(`${labels[key]?.() ?? key}: ${scalar(window.usedPercent)}%${resets}`)
      }
    }
    return lines.length ? lines.join('\n') : undefined
  }
  if ((command === 'skills' || command === 'mcp') && Array.isArray(data)) {
    if (!data.length) return m.runtime_result_empty()
    const lines = data.flatMap((value) => {
      if (typeof value === 'string') return [`- ${value}`]
      const entry = record(value)
      if (typeof entry?.name !== 'string') return []
      const detail = command === 'skills' ? entry.description : entry.status ?? entry.authStatus
      return [`- ${entry.name}${typeof detail === 'string' && detail ? ` — ${detail}` : ''}`]
    })
    return lines.length ? lines.join('\n') : undefined
  }
  return undefined
}

export function commandResult(command: SessionCommand, result: SessionCommandResult, m: Messages, locale: string) {
  const parts: string[] = []
  if (result.notice === 'last_observed') parts.push(m.runtime_result_notices_last_observed())
  else if (result.notice && result.notice !== 'session.compacted') parts.push(result.notice)
  if (result.text) parts.push(result.text)
  if (result.data !== undefined) {
    parts.push(commandSummary(command.name, result.data, m, locale) ?? m.runtime_result_unknown())
  }
  if (!parts.length && command.kind === 'operation') parts.push(command.completed_text || m.chat_compactSuccess())
  return parts.join('\n\n') || m.runtime_result_empty()
}

export function composerLocalQuickActionID(
  text: string,
  usesExternalAgentComposer: boolean,
  planModeSupported = false,
  goalShortcutSupported = false,
): '' | 'model' | 'plan' | 'goal' {
  if (goalShortcutSupported && text.trim().toLowerCase() === '/goal') return 'goal'
  if (planModeSupported && text.trim().toLowerCase() === '/plan') return 'plan'
  if (usesExternalAgentComposer) return ''
  switch (text.trim().toLowerCase()) {
    case '/model':
    case '/models':
      return 'model'
    default:
      return ''
  }
}

// Native Goal grammars differ; control commands are not objective messages.
export function runtimeGoalObjective(text: string, runtime?: string): string | null {
  const objective = /^\/goal\s+(.+)$/s.exec(text.trim())?.[1]?.trim()
  if (!objective) return null
  if (runtime === BOT_AGENT_RUNTIME_CODEX) return objective === 'resume' ? null : objective
  if (runtime === BOT_AGENT_RUNTIME_CLAUDE_CODE) {
    return ['clear', 'stop', 'off', 'reset', 'none', 'cancel'].includes(objective.toLowerCase()) ? null : objective
  }
  return null
}
