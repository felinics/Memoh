import { formatCalendarTime, formatRelativeTime } from './datetime'

export const BOT_AGENT_RUNTIME_ACP = 'acp'
export const BOT_AGENT_RUNTIME_CODEX = 'codex'
export const BOT_AGENT_RUNTIME_CLAUDE_CODE = 'claude-code'
export const BOT_AGENT_RUNTIME_GROK_BUILD = 'grok-build'

export const DIRECT_BOT_AGENT_RUNTIMES = [
  BOT_AGENT_RUNTIME_CODEX,
  BOT_AGENT_RUNTIME_CLAUDE_CODE,
  BOT_AGENT_RUNTIME_GROK_BUILD,
] as const

export type DirectBotAgentRuntime = (typeof DIRECT_BOT_AGENT_RUNTIMES)[number]
export type BotAgentRuntime = typeof BOT_AGENT_RUNTIME_ACP | DirectBotAgentRuntime

export interface BotAgentIdentityLike {
  readonly name?: string
  readonly runtime?: string
  readonly metadata?: Readonly<Record<string, unknown>>
}

export function normalizeAgentID(value: unknown): string {
  return typeof value === 'string' ? value.trim().toLowerCase() : ''
}

export function isDirectBotAgentRuntime(value: unknown): value is DirectBotAgentRuntime {
  return (DIRECT_BOT_AGENT_RUNTIMES as readonly unknown[]).includes(value)
}

export function normalizeBotAgentRuntime(value: unknown): BotAgentRuntime | '' {
  const runtime = normalizeAgentID(value)
  return runtime === BOT_AGENT_RUNTIME_ACP || isDirectBotAgentRuntime(runtime) ? runtime : ''
}

export function externalAgentDisplayName(agentID: unknown, fallback = ''): string {
  const normalized = normalizeAgentID(agentID)
  if (!normalized) return fallback
  switch (normalized) {
    case BOT_AGENT_RUNTIME_ACP:
      return 'ACP'
    case BOT_AGENT_RUNTIME_CODEX:
      return 'Codex'
    case BOT_AGENT_RUNTIME_CLAUDE_CODE:
      return 'Claude Code'
    case BOT_AGENT_RUNTIME_GROK_BUILD:
      return 'Grok Build'
    default:
      return (typeof agentID === 'string' ? agentID.trim() : normalized) || fallback
  }
}

export function botAgentProvider(
  agent: Pick<BotAgentIdentityLike, 'runtime' | 'metadata'> | null | undefined,
): string {
  const rawMetadata = agent?.metadata
  const metadata =
    rawMetadata && typeof rawMetadata === 'object' && !Array.isArray(rawMetadata)
      ? rawMetadata
      : undefined
  const provider = normalizeAgentID(metadata?.provider)
  if (provider) return provider
  const runtime = normalizeBotAgentRuntime(agent?.runtime)
  return isDirectBotAgentRuntime(runtime) ? runtime : ''
}

export function botAgentName(
  agent: Pick<BotAgentIdentityLike, 'name' | 'runtime' | 'metadata'> | null | undefined,
): string {
  const name = agent?.name?.trim()
  if (name) return name
  const provider = botAgentProvider(agent)
  return externalAgentDisplayName(provider, provider)
}

export function agentQuotaResetTime(resetsAt: string, locale: string): string {
  const withinDay = new Date(resetsAt).getTime() - Date.now() < 24 * 60 * 60_000
  return withinDay
    ? formatRelativeTime(resetsAt, { locale })
    : formatCalendarTime(resetsAt, { locale })
}
