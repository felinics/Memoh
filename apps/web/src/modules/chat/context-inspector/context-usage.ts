import type { Messages } from '@/infra/i18n'
import type { ContextCategoryKey, ContextUsageInput } from './context-metrics'

export function formatCompactTokens(value: number): string {
  if (!Number.isFinite(value) || value <= 0) return '0'
  if (value >= 1_000_000) return `${(value / 1_000_000).toFixed(1).replace(/\.0$/, '')}M`
  if (value >= 1_000) return `${(value / 1_000).toFixed(1).replace(/\.0$/, '')}k`
  return String(Math.round(value))
}

export function resolveCategoryLabel(key: ContextCategoryKey, m: Messages): string {
  switch (key) {
    case 'system':
      return m.chat_contextGroup_instructions()
    case 'tools':
      return m.chat_contextGroup_tools()
    case 'memory':
      return m.bots_memory_title()
    case 'history':
      return m.chat_contextGroup_conversation()
    case 'attachments':
      return m.chat_tools_detail_attachments()
    case 'other':
      return m.chat_contextGroup_other()
  }
}

export function readPositiveNumber(value: unknown): number {
  return typeof value === 'number' && Number.isFinite(value) && value > 0 ? value : 0
}

export function mapContextUsageToInput(
  contextUsage: {
    readonly context_window?: number
    readonly budget_plan?: { readonly window?: number }
    readonly used_tokens?: number
    readonly breakdown?: ReadonlyArray<{
      readonly kind?: string
      readonly token_estimate?: number
    }>
    readonly tool_defs?: ReadonlyArray<{ readonly token_estimate?: number }>
  },
  fallbackContextWindow = 0,
): ContextUsageInput {
  let systemTokens = 0
  let toolsTokens = 0
  let memoryTokens = 0
  let historyTokens = 0
  let attachmentsTokens = 0
  let otherTokens = 0

  for (const entry of contextUsage.breakdown ?? []) {
    const tokens = typeof entry.token_estimate === 'number' && entry.token_estimate > 0
      ? entry.token_estimate
      : 0
    if (tokens <= 0) continue
    switch (entry.kind) {
      case 'system_prompt':
      case 'system_policy':
      case 'bot_identity':
      case 'workspace_instruction':
      case 'platform_identity':
      case 'skills_catalog':
      case 'hook_context':
      case 'runtime_context':
        systemTokens += tokens
        break
      case 'tool_usage':
        toolsTokens += tokens
        break
      case 'memory_recall':
        memoryTokens += tokens
        break
      case 'conversation_event':
      case 'current_user_message':
      case 'conversation_summary':
        historyTokens += tokens
        break
      case 'attachment_ref':
      case 'native_image':
        attachmentsTokens += tokens
        break
      default:
        otherTokens += tokens
        break
    }
  }

  for (const toolBucket of contextUsage.tool_defs ?? []) {
    if (typeof toolBucket.token_estimate === 'number' && toolBucket.token_estimate > 0) {
      toolsTokens += toolBucket.token_estimate
    }
  }

  const mappedTotal =
    systemTokens + toolsTokens + memoryTokens + historyTokens + attachmentsTokens + otherTokens
  const reportedTotal =
    typeof contextUsage.used_tokens === 'number' && contextUsage.used_tokens > 0
      ? contextUsage.used_tokens
      : 0

  if (reportedTotal > mappedTotal) {
    if (mappedTotal === 0) {
      historyTokens += reportedTotal
    } else {
      otherTokens += reportedTotal - mappedTotal
    }
  }

  const resolvedWindow =
    readPositiveNumber(contextUsage.budget_plan?.window)
    || readPositiveNumber(contextUsage.context_window)
    || readPositiveNumber(fallbackContextWindow)

  return {
    contextWindow: resolvedWindow,
    systemTokens,
    toolsTokens,
    memoryTokens,
    historyTokens,
    attachmentsTokens,
    otherTokens,
  }
}
