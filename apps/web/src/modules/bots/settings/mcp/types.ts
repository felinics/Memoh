import { joinShellWords, splitShellWords } from './shell-words'

export interface McpToolDescriptor {
  readonly name?: string
  readonly description?: string
  readonly inputSchema?: Readonly<Record<string, unknown>>
}

export interface McpItem {
  readonly id: string
  readonly name: string
  readonly type: string
  readonly config: Record<string, unknown>
  readonly is_active: boolean
  readonly status: string
  readonly tools_cache: McpToolDescriptor[]
  readonly last_probed_at: string | null
  readonly status_message: string
  readonly auth_type: string
}

export interface McpOAuthStatus {
  readonly auth_server?: string
  readonly callback_url?: string
  readonly configured?: boolean
  readonly expired?: boolean
  readonly expires_at?: string
  readonly has_token?: boolean
  readonly scopes?: string
}

export interface McpProbeResult {
  readonly status?: string
  readonly tools?: McpToolDescriptor[]
  readonly error?: string
  readonly auth_required?: boolean
}

export interface McpDiscoveryResult {
  readonly registration_endpoint?: string
  readonly authorization_endpoint?: string
  readonly authorization_server_url?: string
  readonly token_endpoint?: string
}

export interface McpAuthorizeResult {
  readonly authorization_url?: string
}

export interface McpUpsertBody {
  name?: string
  is_active?: boolean
  command?: string
  args?: string[]
  env?: Record<string, string>
  cwd?: string
  url?: string
  headers?: Record<string, string>
  transport?: string
}

export interface McpImportServerEntry {
  command?: string
  args?: string[]
  cwd?: string
  env?: Record<string, string>
  url?: string
  headers?: Record<string, string>
  transport?: string
}

export interface McpDraftState {
  readonly connectionType: 'stdio' | 'remote'
  readonly name: string
  readonly command: string
  readonly url: string
  readonly cwd: string
  readonly transport: 'http' | 'sse'
  readonly args: string[]
  readonly env: Record<string, string>
  readonly headers: Record<string, string>
}

export function configValue(config: Record<string, unknown>, key: string): string {
  const val = config[key]
  return typeof val === 'string' ? val : ''
}

export function configArray(config: Record<string, unknown>, key: string): string[] {
  const val = config[key]
  return Array.isArray(val) ? val.map(String) : []
}

export function configMap(config: Record<string, unknown>, key: string): Record<string, string> {
  const val = config[key]
  if (val && typeof val === 'object' && !Array.isArray(val)) {
    const out: Record<string, string> = {}
    for (const [k, v] of Object.entries(val)) {
      out[k] = String(v)
    }
    return out
  }
  return {}
}

export function normalizeMcpItem(raw: {
  readonly id?: string
  readonly name?: string
  readonly type?: string
  readonly config?: Record<string, unknown>
  readonly is_active?: boolean
  readonly status?: string
  readonly tools_cache?: McpToolDescriptor[]
  readonly last_probed_at?: string
  readonly status_message?: string
  readonly auth_type?: string
}): McpItem {
  return {
    id: raw.id ?? '',
    name: raw.name ?? '',
    type: raw.type ?? 'stdio',
    config: raw.config ?? {},
    is_active: Boolean(raw.is_active),
    status: raw.status ?? 'unknown',
    tools_cache: Array.isArray(raw.tools_cache) ? raw.tools_cache : [],
    last_probed_at: raw.last_probed_at ?? null,
    status_message: raw.status_message ?? '',
    auth_type: raw.auth_type ?? 'none',
  }
}

export function mcpCardSubtitle(item: McpItem): string {
  const cfg = item.config ?? {}
  if (item.type === 'stdio') {
    return joinShellWords(configValue(cfg, 'command'), configArray(cfg, 'args'))
  }
  const url = configValue(cfg, 'url')
  try {
    return url ? new URL(url).host : ''
  } catch {
    return url
  }
}

export function recordEqual(a: Record<string, string>, b: Record<string, string>): boolean {
  const aKeys = Object.keys(a)
  if (aKeys.length !== Object.keys(b).length) return false
  return aKeys.every((key) => a[key] === b[key])
}

export function draftEqual(a: McpDraftState, b: McpDraftState): boolean {
  return (
    a.connectionType === b.connectionType
    && a.name === b.name
    && a.command === b.command
    && a.url === b.url
    && a.cwd === b.cwd
    && a.transport === b.transport
    && JSON.stringify(a.args) === JSON.stringify(b.args)
    && recordEqual(a.env, b.env)
    && recordEqual(a.headers, b.headers)
  )
}

export function newDraftHasContent(draft: McpDraftState): boolean {
  return (
    draft.name.trim() !== ''
    || draft.command.trim() !== ''
    || draft.url.trim() !== ''
    || draft.cwd.trim() !== ''
    || draft.args.length > 0
    || Object.keys(draft.env).length > 0
    || Object.keys(draft.headers).length > 0
  )
}

export function connectionFieldsChanged(a: McpDraftState, b: McpDraftState): boolean {
  return (
    a.connectionType !== b.connectionType
    || a.command !== b.command
    || a.url !== b.url
    || a.cwd !== b.cwd
    || a.transport !== b.transport
    || JSON.stringify(a.args) !== JSON.stringify(b.args)
    || !recordEqual(a.env, b.env)
    || !recordEqual(a.headers, b.headers)
  )
}

export function snapshotFromServer(
  server: McpItem,
  connectionType: 'stdio' | 'remote',
): McpDraftState {
  const cfg = server.config ?? {}
  const normalizedWords =
    connectionType === 'stdio'
      ? splitShellWords(joinShellWords(configValue(cfg, 'command'), configArray(cfg, 'args')))
      : []
  const [normalizedCommand, ...normalizedArgs] = normalizedWords
  return {
    connectionType,
    name: server.name,
    command: connectionType === 'stdio' ? (normalizedCommand ?? '') : configValue(cfg, 'command').trim(),
    url: configValue(cfg, 'url'),
    cwd: configValue(cfg, 'cwd'),
    transport: server.type === 'sse' ? 'sse' : 'http',
    args: connectionType === 'stdio' ? normalizedArgs : configArray(cfg, 'args'),
    env: configMap(cfg, 'env'),
    headers: configMap(cfg, 'headers'),
  }
}

export function extractCreatedMcpId(raw: unknown): string {
  if (raw && typeof raw === 'object' && 'id' in raw) {
    const id = (raw as { id?: unknown }).id
    if (typeof id === 'string') return id.trim()
  }
  return ''
}

export function parseMcpProbeResult(raw: unknown): McpProbeResult | null {
  if (!raw || typeof raw !== 'object') return null
  const record = raw as Record<string, unknown>
  return {
    status: typeof record.status === 'string' ? record.status : undefined,
    tools: Array.isArray(record.tools) ? (record.tools as McpToolDescriptor[]) : undefined,
    error: typeof record.error === 'string' ? record.error : undefined,
    auth_required: typeof record.auth_required === 'boolean' ? record.auth_required : undefined,
  }
}

export function parseMcpDiscoveryResult(raw: unknown): McpDiscoveryResult | null {
  if (!raw || typeof raw !== 'object') return null
  const record = raw as Record<string, unknown>
  return {
    registration_endpoint:
      typeof record.registration_endpoint === 'string' ? record.registration_endpoint : undefined,
    authorization_endpoint:
      typeof record.authorization_endpoint === 'string' ? record.authorization_endpoint : undefined,
    authorization_server_url:
      typeof record.authorization_server_url === 'string'
        ? record.authorization_server_url
        : undefined,
    token_endpoint: typeof record.token_endpoint === 'string' ? record.token_endpoint : undefined,
  }
}

export function parseMcpAuthorizeResult(raw: unknown): McpAuthorizeResult | null {
  if (!raw || typeof raw !== 'object') return null
  const record = raw as Record<string, unknown>
  return {
    authorization_url:
      typeof record.authorization_url === 'string' ? record.authorization_url : undefined,
  }
}
