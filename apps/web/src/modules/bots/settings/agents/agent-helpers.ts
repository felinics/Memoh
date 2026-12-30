import type {
  DependencyItem,
  PreflightItem,
  PreflightResponse,
  useAcpProfilesQuery,
  useBotAgentQuotaQuery,
  useBotAgentRuntimeControlsQuery,
  useBotAgentsQuery,
} from '@/data'
import { getMessages, type Messages } from '@/infra/i18n'
import { localizeRuntimeMode } from '@/shared/format/runtime-mode'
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

export type BotAgentItem = NonNullable<
  NonNullable<ReturnType<typeof useBotAgentsQuery>['data']>['items']
>[number]

export type AcpProfile = NonNullable<
  NonNullable<ReturnType<typeof useAcpProfilesQuery>['data']>['items']
>[number]

export type AcpManagedField = NonNullable<AcpProfile['managed_fields']>[number]

export type AgentQuotaWindow = NonNullable<
  NonNullable<ReturnType<typeof useBotAgentQuotaQuery>['data']>['windows']
>[number]

export type RuntimeControls = NonNullable<
  ReturnType<typeof useBotAgentRuntimeControlsQuery>['data']
>

export type RuntimeMode = NonNullable<
  NonNullable<RuntimeControls['modes']>['available_modes']
>[number]

export type AgentAuthMode = 'chatgpt' | 'grok_account' | 'claude_account' | 'api_key'
export type DeviceLoginAuthMode = Exclude<AgentAuthMode, 'api_key'>

export interface BotAgentRuntimeOption {
  readonly value: string
  readonly runtime: BotAgentRuntime
  readonly label: string
  readonly description?: string
  readonly keywords: readonly string[]
}

export const DIRECT_BOT_AGENT_AUTH_MODES: Record<
  DirectBotAgentRuntime,
  readonly [AgentAuthMode, ...AgentAuthMode[]]
> = {
  [BOT_AGENT_RUNTIME_CODEX]: ['chatgpt', 'api_key'],
  [BOT_AGENT_RUNTIME_CLAUDE_CODE]: ['claude_account', 'api_key'],
  [BOT_AGENT_RUNTIME_GROK_BUILD]: ['grok_account', 'api_key'],
}

export const DIRECT_BOT_AGENT_API_KEY_AUTH_KIND: Record<DirectBotAgentRuntime, string> = {
  [BOT_AGENT_RUNTIME_CODEX]: 'openai_api_key',
  [BOT_AGENT_RUNTIME_CLAUDE_CODE]: 'anthropic_api_key',
  [BOT_AGENT_RUNTIME_GROK_BUILD]: 'xai_api_key',
}

export interface DeviceLoginCopy {
  readonly agentDescription: string
  readonly connectedDescription: string
  readonly hint: string
  readonly success: string
  readonly failed: string
}

export interface ACPAgentForm {
  readonly setup_mode: string
  readonly managed: Record<string, string>
}

export interface EnableFlowRequirement {
  readonly dependencyId: string
}

export type EnableFlowStep =
  | { readonly kind: 'satisfied' }
  | { readonly kind: 'workspace'; readonly state: 'not_running' | 'missing' }
  | { readonly kind: 'install'; readonly item: DependencyItem }
  | { readonly kind: 'platform_unsupported'; readonly item: DependencyItem }
  | { readonly kind: 'unknown' }

export interface DeviceLoginAuthorizePayload {
  readonly login_id?: string
  readonly user_code?: string
  readonly verification_url?: string
  readonly code_required?: boolean
}

export interface DeviceLoginPollPayload {
  readonly status?: string
  readonly request_id?: string
  readonly trace_id?: string
}

export function isACPAgent(agentID: unknown): boolean {
  return normalizeAgentID(agentID) === BOT_AGENT_RUNTIME_ACP
}

export function botAgentRuntimeForProvider(provider: unknown): BotAgentRuntime {
  const normalized = normalizeAgentID(provider)
  return isDirectBotAgentRuntime(normalized) ? normalized : BOT_AGENT_RUNTIME_ACP
}

export function externalAgentIconKey(agentID: unknown, color = true): string | undefined {
  const normalized = normalizeAgentID(agentID)
  if (normalized === BOT_AGENT_RUNTIME_ACP) return 'acp'
  if (normalized === BOT_AGENT_RUNTIME_CODEX) return color ? 'codex-color' : 'codex'
  if (normalized === BOT_AGENT_RUNTIME_CLAUDE_CODE) return color ? 'claude-code-color' : 'claude-code'
  if (normalized === BOT_AGENT_RUNTIME_GROK_BUILD) return 'xai'
  return undefined
}

export function isAgentAuthMode(value: string): value is AgentAuthMode {
  return value === 'chatgpt' || value === 'grok_account' || value === 'claude_account' || value === 'api_key'
}

export function isDeviceLoginAuthMode(value: string): value is DeviceLoginAuthMode {
  return value === 'chatgpt' || value === 'grok_account' || value === 'claude_account'
}

export function agentAuthModeLabel(
  mode: AgentAuthMode,
  m: Messages = getMessages(),
): string {
  switch (mode) {
    case 'chatgpt':
      return m.bots_agent_authChatGPT()
    case 'grok_account':
      return m.bots_agent_grokAccount()
    case 'claude_account':
      return m.bots_agent_claudeAccount()
    case 'api_key':
      return m.bots_agent_apiKey()
  }
}

export function agentAuthModeDescription(
  mode: AgentAuthMode,
  m: Messages = getMessages(),
): string {
  switch (mode) {
    case 'chatgpt':
      return m.bots_agent_authChatGPTDescription()
    case 'grok_account':
      return m.bots_agent_authGrokAccountDescription()
    case 'claude_account':
      return m.bots_agent_authClaudeAccountDescription()
    case 'api_key':
      return m.bots_agent_authApiKeyDescription()
  }
}

export function deviceLoginCopy(
  auth: DeviceLoginAuthMode,
  m: Messages = getMessages(),
): DeviceLoginCopy {
  switch (auth) {
    case 'chatgpt':
      return {
        agentDescription: m.bots_agent_chatgptAccountDescription(),
        connectedDescription: m.bots_agent_chatgptAccountConnectedDescription(),
        hint: m.bots_agent_codexDeviceHint(),
        success: m.bots_agent_codexLoginSuccess(),
        failed: m.bots_agent_codexLoginFailed(),
      }
    case 'grok_account':
      return {
        agentDescription: m.bots_agent_grokAccountDescription(),
        connectedDescription: m.bots_agent_grokAccountConnectedDescription(),
        hint: m.bots_agent_grokDeviceHint(),
        success: m.bots_agent_grokLoginSuccess(),
        failed: m.bots_agent_grokLoginFailed(),
      }
    case 'claude_account':
      return {
        agentDescription: m.bots_agent_claudeAccountDescription(),
        connectedDescription: m.bots_agent_claudeAccountConnectedDescription(),
        hint: m.bots_agent_claudeAuthorizationHint(),
        success: m.bots_agent_claudeLoginSuccess(),
        failed: m.bots_agent_claudeLoginFailed(),
      }
  }
}

export function deviceLoginAuthForRuntime(runtime: BotAgentRuntime | ''): DeviceLoginAuthMode | undefined {
  if (!isDirectBotAgentRuntime(runtime)) return undefined
  return DIRECT_BOT_AGENT_AUTH_MODES[runtime].find(isDeviceLoginAuthMode)
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return Boolean(value && typeof value === 'object' && !Array.isArray(value))
}

export function readMetadataString(
  metadata: Record<string, unknown> | null | undefined,
  key: string,
): string {
  const value = metadata?.[key]
  return typeof value === 'string' ? value : ''
}

export function botAgentRuntimeOptions(profiles: readonly AcpProfile[]): BotAgentRuntimeOption[] {
  const direct: BotAgentRuntimeOption[] = DIRECT_BOT_AGENT_RUNTIMES.map((provider) => {
    const label = externalAgentDisplayName(provider, provider)
    return {
      value: provider,
      runtime: provider,
      label,
      keywords: [provider, label],
    }
  })

  const acp: BotAgentRuntimeOption[] = profiles.flatMap((profile) => {
    const provider = normalizeAgentID(profile.id)
    if (!provider || botAgentRuntimeForProvider(provider) !== BOT_AGENT_RUNTIME_ACP) return []
    const label = profile.display_name?.trim() || externalAgentDisplayName(provider, provider)
    return [
      {
        value: provider,
        runtime: BOT_AGENT_RUNTIME_ACP,
        label,
        description: profile.description?.trim() || undefined,
        keywords: [provider, label, profile.description ?? ''],
      },
    ]
  })

  return [...direct, ...acp]
}

export function directBotAgentMetadata(runtime: BotAgentRuntime): Record<string, unknown> | undefined {
  if (!isDirectBotAgentRuntime(runtime)) return undefined
  return {
    provider: runtime,
    auth: DIRECT_BOT_AGENT_AUTH_MODES[runtime][0],
  }
}

export function isDirectBotAgentConfigured(
  agent: Pick<BotAgentItem, 'runtime' | 'metadata' | 'agent_credential_id'> | null | undefined,
): boolean | null {
  const runtime = normalizeBotAgentRuntime(agent?.runtime)
  if (!isDirectBotAgentRuntime(runtime)) return null
  const auth = normalizeAgentID(isRecord(agent?.metadata) ? agent.metadata.auth : undefined)
  if (!isAgentAuthMode(auth) || !DIRECT_BOT_AGENT_AUTH_MODES[runtime].includes(auth)) return false
  return isDeviceLoginAuthMode(auth) || Boolean(agent?.agent_credential_id)
}

export function suggestBotAgentName(
  provider: string,
  agents: ReadonlyArray<Pick<BotAgentItem, 'name'>>,
  fallback = '',
): string {
  const base = fallback.trim() || externalAgentDisplayName(provider, provider) || provider
  const names = new Set(
    agents
      .map((agent) => agent.name?.trim().toLocaleLowerCase())
      .filter((name): name is string => Boolean(name)),
  )
  if (!names.has(base.toLocaleLowerCase())) return base
  let suffix = 2
  while (names.has(`${base} ${suffix}`.toLocaleLowerCase())) suffix += 1
  return `${base} ${suffix}`
}

// --- ACP metadata & managed fields ---

function normalizeSetupMode(mode: string, managed: Record<string, unknown> = {}): string {
  const value = normalizeAgentID(mode)
  if (value === 'oauth' || value === 'self') return value
  if (value === 'managed') {
    const legacyAuthType = normalizeAgentID(managed.auth_type)
    return legacyAuthType === 'provider_oauth' || legacyAuthType === 'oauth' ? 'oauth' : 'api_key'
  }
  if (value === 'api_key') return value
  return value || 'api_key'
}

export function defaultSetupMode(profile: AcpProfile): string {
  const modes = (profile.setup_modes ?? []).filter(Boolean)
  return normalizeSetupMode(modes[0] ?? 'api_key')
}

export function fieldsFromProfile(
  profile: AcpProfile,
  source: Record<string, unknown>,
): Record<string, string> {
  const values: Record<string, string> = {}
  for (const field of profile.managed_fields ?? []) {
    const id = normalizeAgentID(field.id)
    if (!id) continue
    const value = source[id]
    values[id] = typeof value === 'string' ? value : ''
  }
  return values
}

export function readACPAgentForm(
  agent: Pick<BotAgentItem, 'metadata'> | null | undefined,
  profile: AcpProfile,
): ACPAgentForm {
  const managed = isRecord(agent?.metadata?.managed) ? agent.metadata.managed : {}
  return {
    setup_mode: defaultSetupMode(profile),
    managed: fieldsFromProfile(profile, managed),
  }
}

export function withACPAgentForm(
  agent: Pick<BotAgentItem, 'metadata'> | null | undefined,
  form: ACPAgentForm,
): Record<string, unknown> {
  return {
    ...(isRecord(agent?.metadata) ? agent.metadata : {}),
    managed: { ...form.managed },
  }
}

function profileSupportsSetupMode(profile: AcpProfile, mode: string): boolean {
  const modes = profile.setup_modes?.filter(Boolean)
  if (!modes || modes.length === 0) return true
  return modes.some((supported) => normalizeAgentID(supported) === mode)
}

export function findMissingRequiredManagedField(
  profile: AcpProfile | null | undefined,
  managed: Record<string, unknown>,
  setupMode: string,
): AcpManagedField | null {
  const mode = normalizeSetupMode(setupMode, managed)
  if (!profile) return null
  if (!profileSupportsSetupMode(profile, mode)) {
    return { id: 'setup_mode', label: 'Setup', type: 'text', required: true }
  }
  if (mode === 'self') return null
  for (const field of profile.managed_fields ?? []) {
    const id = normalizeAgentID(field.id)
    if (!id || !field.required) continue
    if (!String(managed[id] ?? '').trim()) return field
  }
  return null
}

export function acpInputType(type: string | undefined): 'password' | 'url' | 'text' {
  if (type === 'password') return 'password'
  if (type === 'url') return 'url'
  return 'text'
}

export function acpManagedFieldLabel(
  profile: AcpProfile,
  field: AcpManagedField,
  m: Messages = getMessages(),
): string {
  if (isACPAgent(profile.id)) {
    const id = normalizeAgentID(field.id)
    if (id === 'command') return m.bots_settings_acpCommand()
    if (id === 'arguments') return m.bots_settings_acpArguments()
  }
  return field.label || field.id || ''
}

export function acpManagedFieldHelp(profile: AcpProfile, field: AcpManagedField): string {
  if (isACPAgent(profile.id)) {
    const id = normalizeAgentID(field.id)
    if (id === 'command' || id === 'arguments') return ''
  }
  return field.help || ''
}

export function acpManagedPlaceholder(field: AcpManagedField): string | undefined {
  return field.placeholder
}

export function acpManagedFieldName(profile: AcpProfile, field: AcpManagedField): string {
  return `acp-${normalizeAgentID(profile.id) || 'agent'}-${normalizeAgentID(field.id) || 'field'}`
}

export function acpManagedFieldAutocomplete(field: AcpManagedField): string {
  return field.type === 'password' ? 'new-password' : 'off'
}

// --- Quota formatting ---

const WEEK_MINUTES = 7 * 24 * 60
const DAY_MINUTES = 24 * 60

function windowLengthLabel(minutes: number, m: Messages): string {
  if (minutes === WEEK_MINUTES) return m.bots_agent_usage_window_weekly()
  if (minutes > 0 && minutes % DAY_MINUTES === 0) {
    return m.bots_agent_usage_window_days({ count: minutes / DAY_MINUTES })
  }
  if (minutes > 0 && minutes % 60 === 0) {
    return m.bots_agent_usage_window_hours({ count: minutes / 60 })
  }
  if (minutes > 0) {
    return m.bots_agent_usage_window_minutes({ count: minutes })
  }
  return m.bots_agent_usage_window_unknown()
}

export function agentQuotaWindowLabel(
  window: Pick<AgentQuotaWindow, 'window_minutes' | 'model'>,
  m: Messages = getMessages(),
): string {
  const label = windowLengthLabel(window.window_minutes, m)
  return window.model ? m.bots_agent_usage_window_model({ window: label, model: window.model }) : label
}

export { agentQuotaResetTime } from '@/shared/format'

export function localizeRuntimeControls(
  controls: RuntimeControls | undefined,
  m: Messages = getMessages(),
): RuntimeControls | undefined {
  if (!controls) return controls
  return {
    ...controls,
    modes: controls.modes && {
      ...controls.modes,
      available_modes: controls.modes.available_modes?.map((mode) => localizeRuntimeMode(mode, m)),
    },
    plan_mode: controls.plan_mode && {
      ...controls.plan_mode,
      available_modes: controls.plan_mode.available_modes?.map((mode) =>
        localizeRuntimeMode(mode, m),
      ),
    },
  }
}

// --- Dependency preflight enable flow ---

export function agentDependencyRequirement(
  agent: Pick<BotAgentItem, 'dependency'> | null | undefined,
): EnableFlowRequirement | null {
  const dependencyId = agent?.dependency?.dependency_id?.trim() ?? ''
  if (!dependencyId) return null
  return { dependencyId }
}

export function dependencyItemFromPreflight(
  requirement: EnableFlowRequirement,
  preflight?: PreflightItem,
): DependencyItem {
  const state = preflight?.state
  return {
    id: requirement.dependencyId,
    name: preflight?.name?.trim() || externalAgentDisplayName(requirement.dependencyId, requirement.dependencyId),
    category: 'agent',
    source: 'managed',
    installed_version: preflight?.installed_version?.trim() || undefined,
    status: state === 'satisfied' ? 'installed' : undefined,
    platform_supported: state !== 'platform_unsupported',
  }
}

export function resolveEnableFlowStep(
  requirement: EnableFlowRequirement,
  response: PreflightResponse | null | undefined,
): EnableFlowStep {
  switch (response?.workspace_state) {
    case 'not_running':
    case 'missing':
      return { kind: 'workspace', state: response.workspace_state }
  }
  // This flow asks about exactly one dependency. A mixed or duplicate
  // response cannot confirm that it is ready in the selected workspace.
  if (response?.workspace_state !== 'running' || !Array.isArray(response.items) || response.items.length !== 1) {
    return { kind: 'unknown' }
  }
  const [preflight] = response.items
  if (preflight?.dependency_id !== requirement.dependencyId) return { kind: 'unknown' }
  const item = dependencyItemFromPreflight(requirement, preflight)
  switch (preflight.state) {
    case 'satisfied':
      return { kind: 'satisfied' }
    case 'missing':
      return { kind: 'install', item }
    case 'platform_unsupported':
      return { kind: 'platform_unsupported', item }
    default:
      return { kind: 'unknown' }
  }
}

// --- Mutation payload narrowers ---

export function asBotAgentItem(data: unknown): BotAgentItem | null {
  if (!isRecord(data)) return null
  if (typeof data.id !== 'string' || !data.id.trim()) return null
  return data as BotAgentItem
}

export function asDeviceLoginAuthorizePayload(data: unknown): DeviceLoginAuthorizePayload | null {
  if (!isRecord(data)) return null
  return {
    login_id: typeof data.login_id === 'string' ? data.login_id : undefined,
    user_code: typeof data.user_code === 'string' ? data.user_code : undefined,
    verification_url: typeof data.verification_url === 'string' ? data.verification_url : undefined,
    code_required: typeof data.code_required === 'boolean' ? data.code_required : undefined,
  }
}

export function asDeviceLoginPollPayload(data: unknown): DeviceLoginPollPayload | null {
  if (!isRecord(data)) return null
  return {
    status: typeof data.status === 'string' ? data.status : undefined,
    request_id: typeof data.request_id === 'string' ? data.request_id : undefined,
    trace_id: typeof data.trace_id === 'string' ? data.trace_id : undefined,
  }
}
