import { editionRuntime } from '@/infra/edition-runtime'

export const QUERY_KEY_HEADS = {
  auth: 'auth',
  capabilities: 'capabilities',
  teams: 'teams',
  announcementInbox: 'announcement-inbox',
  support: 'support',
  bots: 'bots',
  sessions: 'sessions',
  messages: 'messages',
  siteIcon: 'site-icon',
  container: 'container',
  agents: 'agents',
  providers: 'providers',
  providerTemplates: 'provider-templates',
  models: 'models',
  memory: 'memory',
  remoteRuntimes: 'remote-runtimes',
  computerAccessGrants: 'computer-access-grants',
  channels: 'channels',
  acl: 'acl',
  mcp: 'mcp',
  apps: 'apps',
  supermarket: 'supermarket',
  workspaceDependencies: 'workspace-dependencies',
  hooks: 'hooks',
  schedules: 'schedules',
  attention: 'attention',
  sessionStatus: 'session-status',
  botWorkspaceTargets: 'bot-workspace-targets',
  botHooksConfig: 'bot-hooks-config',
  containerFsText: 'container-fs-text',
  containerFsBlob: 'container-fs-blob',
  contextLifecycle: 'context-lifecycle',
  botSettings: 'bot-settings',
  botChannels: 'bot-channels',
  searchProviders: 'search-providers',
  searchProvidersMeta: 'search-providers-meta',
  fetchProviders: 'fetch-providers',
  fetchProvidersMeta: 'fetch-providers-meta',
  speechProviders: 'speech-providers',
  speechProvidersMeta: 'speech-providers-meta',
  transcriptionProviders: 'transcription-providers',
  transcriptionProvidersMeta: 'transcription-providers-meta',
  videoProviders: 'video-providers',
  videoProvidersMeta: 'video-providers-meta',
} as const

export const CURRENT_USER_QUERY_KEY = [QUERY_KEY_HEADS.auth, 'me'] as const

export type QueryKeyHead = (typeof QUERY_KEY_HEADS)[keyof typeof QUERY_KEY_HEADS]

export const EXCLUDED_QUERY_KEY_HEADS: ReadonlySet<string> = new Set<string>([
  // Protobuf chat records contain bigint cursors and cannot round-trip through the JSON cache.
  'v2',
  // A persisted completion flag or identity may belong to a different login.
  QUERY_KEY_HEADS.auth,
  QUERY_KEY_HEADS.messages,
  QUERY_KEY_HEADS.siteIcon,
  QUERY_KEY_HEADS.supermarket,
  QUERY_KEY_HEADS.apps,
  QUERY_KEY_HEADS.models,
  QUERY_KEY_HEADS.container,
  QUERY_KEY_HEADS.workspaceDependencies,
  QUERY_KEY_HEADS.capabilities,
  QUERY_KEY_HEADS.announcementInbox,
  QUERY_KEY_HEADS.support,
  QUERY_KEY_HEADS.agents,
  QUERY_KEY_HEADS.providers,
  QUERY_KEY_HEADS.providerTemplates,
  QUERY_KEY_HEADS.memory,
  QUERY_KEY_HEADS.remoteRuntimes,
  QUERY_KEY_HEADS.computerAccessGrants,
  QUERY_KEY_HEADS.channels,
  QUERY_KEY_HEADS.acl,
  QUERY_KEY_HEADS.mcp,
  QUERY_KEY_HEADS.hooks,
  QUERY_KEY_HEADS.attention,
  QUERY_KEY_HEADS.sessionStatus,
  QUERY_KEY_HEADS.botWorkspaceTargets,
  QUERY_KEY_HEADS.botHooksConfig,
  QUERY_KEY_HEADS.containerFsText,
  QUERY_KEY_HEADS.containerFsBlob,
  QUERY_KEY_HEADS.contextLifecycle,
  QUERY_KEY_HEADS.botSettings,
  QUERY_KEY_HEADS.botChannels,
  QUERY_KEY_HEADS.searchProviders,
  QUERY_KEY_HEADS.searchProvidersMeta,
  QUERY_KEY_HEADS.fetchProviders,
  QUERY_KEY_HEADS.fetchProvidersMeta,
  QUERY_KEY_HEADS.speechProviders,
  QUERY_KEY_HEADS.speechProvidersMeta,
  QUERY_KEY_HEADS.transcriptionProviders,
  QUERY_KEY_HEADS.transcriptionProvidersMeta,
  QUERY_KEY_HEADS.videoProviders,
  QUERY_KEY_HEADS.videoProvidersMeta,
])

const EXCLUDED_QUERY_KEY_SCOPES: ReadonlySet<string> = new Set<string>([
  // The sidebar can restore labels from the list. Bot details also grant
  // access to settings and workspace controls, so recheck them on startup.
  `${QUERY_KEY_HEADS.bots}:detail`,
  `${QUERY_KEY_HEADS.bots}:settings`,
  `${QUERY_KEY_HEADS.bots}:backup-summary`,
  `${QUERY_KEY_HEADS.bots}:hooks`,
  `${QUERY_KEY_HEADS.bots}:channels`,
  `${QUERY_KEY_HEADS.bots}:workspace-targets`,
  `${QUERY_KEY_HEADS.bots}:container-fs-text`,
  `${QUERY_KEY_HEADS.bots}:user-access`,
  // Both are metered records available only to managers of this bot.
  `${QUERY_KEY_HEADS.bots}:token-usage`,
  `${QUERY_KEY_HEADS.bots}:token-usage-records`,
  `${QUERY_KEY_HEADS.container}:fs-read`,
  `${QUERY_KEY_HEADS.sessions}:status`,
  `${QUERY_KEY_HEADS.teams}:members`,
  `${QUERY_KEY_HEADS.teams}:invite-link`,
  `${QUERY_KEY_HEADS.teams}:invitations`,
  `${QUERY_KEY_HEADS.teams}:invitation-resolve`,
])

export function isPersistableQueryKey(queryKey: readonly unknown[]): boolean {
  const head = queryKey[0]
  if (typeof head !== 'string') return true
  if (EXCLUDED_QUERY_KEY_HEADS.has(head) || editionRuntime.privateQueryHeads?.has(head)) return false
  const scope = queryKey[1]
  if (typeof scope === 'string' && EXCLUDED_QUERY_KEY_SCOPES.has(`${head}:${scope}`)) {
    return false
  }
  return true
}
