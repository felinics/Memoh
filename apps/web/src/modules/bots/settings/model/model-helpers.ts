import {
  botAgentProvider,
  externalAgentDisplayName,
  isDirectBotAgentRuntime,
  normalizeAgentID,
  normalizeBotAgentRuntime,
  type DirectBotAgentRuntime,
} from '@/shared/format'

const DIRECT_AUTH_MODES: Record<DirectBotAgentRuntime, readonly string[]> = {
  codex: ['chatgpt', 'api_key'],
  'claude-code': ['claude_account', 'api_key'],
  'grok-build': ['grok_account', 'api_key'],
}

const DEVICE_LOGIN_MODES = new Set(['chatgpt', 'claude_account', 'grok_account'])

export const EXTERNAL_AGENT_DEFAULT_PROJECT_PATH = '/data'
export const EXTERNAL_AGENT_DEFAULT_PROJECT_MODE = 'project'

export interface BotAgentLike {
  readonly id?: string
  readonly name?: string
  readonly runtime?: string
  readonly enabled?: boolean
  readonly agent_credential_id?: string
  readonly metadata?: Record<string, unknown>
}

export interface AcpProfileLike {
  readonly id?: string
  readonly setup_modes?: readonly string[]
  readonly managed_fields?: ReadonlyArray<{
    readonly id?: string
    readonly required?: boolean
  }>
}

export const normalizeAgentId = normalizeAgentID
export const isDirectAgentRuntime = isDirectBotAgentRuntime
export { normalizeBotAgentRuntime }

export function getBotAgentProvider(
  agent: Pick<BotAgentLike, 'runtime' | 'metadata'> | null | undefined,
): string {
  return botAgentProvider(agent)
}

export function getBotAgentDisplayName(
  agent: Pick<BotAgentLike, 'name' | 'runtime' | 'metadata'> | null | undefined,
): string {
  const name = agent?.name?.trim()
  if (name) return name
  const provider = botAgentProvider(agent)
  if (!provider) return 'Agent'
  return provider === 'acp' ? provider : externalAgentDisplayName(provider, provider)
}

export function getBotAgentIconKey(
  agent: Pick<BotAgentLike, 'runtime' | 'metadata'> | null | undefined,
): string {
  const provider = getBotAgentProvider(agent)
  switch (provider) {
    case 'codex':
      return 'openai'
    case 'claude-code':
      return 'anthropic'
    case 'grok-build':
      return 'xai'
    default:
      return provider
  }
}

function asRecord(value: unknown): Record<string, unknown> | undefined {
  if (!value || typeof value !== 'object' || Array.isArray(value)) return undefined
  return value as Record<string, unknown>
}

function isDirectAgentConfigured(
  agent: Pick<BotAgentLike, 'runtime' | 'metadata' | 'agent_credential_id'> | null | undefined,
): boolean | null {
  const runtime = normalizeBotAgentRuntime(agent?.runtime)
  if (!isDirectAgentRuntime(runtime)) return null
  const auth = normalizeAgentId(asRecord(agent?.metadata)?.auth)
  if (!auth || !DIRECT_AUTH_MODES[runtime].includes(auth)) return false
  return DEVICE_LOGIN_MODES.has(auth) || Boolean(agent?.agent_credential_id)
}

function isAcpAgentConfigured(
  agent: Pick<BotAgentLike, 'metadata'> | null | undefined,
  profile: AcpProfileLike | undefined,
): boolean {
  if (!profile) return false
  const managed = asRecord(asRecord(agent?.metadata)?.managed) ?? {}
  const modes = (profile.setup_modes ?? []).filter(Boolean)
  const defaultMode = normalizeAgentId(modes[0] ?? 'api_key')
  if (defaultMode === 'self') return true
  for (const field of profile.managed_fields ?? []) {
    const id = normalizeAgentId(field.id)
    if (!id || !field.required) continue
    const raw = managed[id]
    if (typeof raw !== 'string' || !raw.trim()) return false
  }
  return true
}

export function isSelectableBotAgent(
  agent: BotAgentLike,
  profiles: readonly AcpProfileLike[],
): boolean {
  if (agent.enabled === false || !agent.id) return false
  const directConfigured = isDirectAgentConfigured(agent)
  if (directConfigured !== null) return directConfigured
  const provider = getBotAgentProvider(agent)
  const profile = profiles.find((item) => normalizeAgentId(item.id) === provider)
  return isAcpAgentConfigured(agent, profile)
}
