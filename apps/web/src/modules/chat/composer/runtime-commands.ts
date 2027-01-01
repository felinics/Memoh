import { BOT_AGENT_RUNTIME_CLAUDE_CODE, BOT_AGENT_RUNTIME_CODEX } from '@memohai/core/chat-engine'
import type { Messages } from '@/infra/i18n'

export interface SessionCommand {
  readonly name?: string
  readonly kind?: 'turn' | 'read' | 'operation'
  readonly skill?: boolean
  readonly i18n_key?: string
  readonly description?: string
  readonly input_hint?: string
}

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
