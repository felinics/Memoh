import { queryOptions, useQueries, useQuery } from '@tanstack/react-query'
import {
  deleteBotsByBotIdAclRulesByRuleId,
  deleteBotsByBotIdAppsByInstallationId,
  deleteBotsByBotIdChannelManagersByChannelIdentityId,
  deleteBotsByBotIdMcpById,
  deleteBotsByBotIdMcpByIdOauthToken,
  deleteBotsByBotIdScheduleById,
  deleteBotsByBotIdScheduleLogs,
  deleteBotsByIdChannelByPlatform,
  getBotsByBotIdAclChannelIdentities,
  getBotsByBotIdAclChannelIdentitiesByChannelIdentityIdConversations,
  getBotsByBotIdAclChannelTypesByChannelTypeConversations,
  getBotsByBotIdAclDefaultEffect,
  getBotsByBotIdAclRules,
  getBotsByBotIdApps,
  getBotsByBotIdAppsByInstallationId,
  getBotsByBotIdChannelManagers,
  getBotsByBotIdConnectors,
  getBotsByBotIdConnectorsByConnectionId,
  getBotsByBotIdDependencies,
  getBotsByBotIdDependenciesByDepIdScript,
  getBotsByBotIdHooksEvents,
  getBotsByBotIdMcp,
  getBotsByBotIdMcpById,
  getBotsByBotIdMcpByIdOauthStatus,
  getBotsByBotIdMcpOpsExport,
  getBotsByBotIdSchedule,
  getBotsByBotIdScheduleById,
  getBotsByBotIdScheduleByIdLogs,
  getBotsByBotIdScheduleByIdSessions,
  getBotsByBotIdScheduleLogs,
  getBotsByIdChannelByPlatform,
  getBotsByIdChannels,
  getChannels,
  getChannelsByPlatform,
  getConnectorsCatalog,
  getSupermarketApps,
  getSupermarketCategories,
  getSupermarketRegistries,
  getSupermarketRegistriesByRegistryIdAppsByAppId,
  getSupermarketRegistriesByRegistryIdAppsByAppIdReleasesByRevision,
  getSupermarketSkills,
  getUsersMeAttentionEvents,
  getUsersMeUnread,
  getWebhookTunnelStatus,
  getWorkspaceDependencies,
  patchBotsByIdChannelByPlatformStatus,
  postBotsByBotIdAclRules,
  postBotsByBotIdApps,
  postBotsByBotIdAppsByInstallationIdConnectorsByConnectorTypeApiKey,
  postBotsByBotIdAppsByInstallationIdConnectorsByConnectorTypeOauth,
  postBotsByBotIdAppsByInstallationIdResume,
  postBotsByBotIdAppsCheckUpdates,
  postBotsByBotIdAppsUpdate,
  postBotsByBotIdChannelManagers,
  postBotsByBotIdConnectorsByConnectionIdReauth,
  postBotsByBotIdDependenciesByDepIdInstall,
  postBotsByBotIdDependenciesByDepIdReinstall,
  postBotsByBotIdDependenciesByDepIdRollback,
  postBotsByBotIdDependenciesByDepIdUpdate,
  postBotsByBotIdDependenciesCheckUpdates,
  postBotsByBotIdDependenciesPreflight,
  postBotsByBotIdHooksTest,
  postBotsByBotIdMcp,
  postBotsByBotIdMcpByIdOauthAuthorize,
  postBotsByBotIdMcpByIdOauthDiscover,
  postBotsByBotIdMcpByIdOauthExchange,
  postBotsByBotIdMcpByIdProbe,
  postBotsByBotIdMcpOpsBatchDelete,
  postBotsByBotIdSchedule,
  postBotsByIdChannelByPlatformWebhookEndpoint,
  putBotsByBotIdAclDefaultEffect,
  putBotsByBotIdAclRulesByRuleId,
  putBotsByBotIdMcpById,
  putBotsByBotIdMcpOpsImport,
  putBotsByBotIdScheduleById,
  putBotsByIdChannelByPlatform,
  putUsersMeReadState,
  type GetUsersMeUnreadResponse,
  type DeleteBotsByBotIdAppsByInstallationIdData,
  type GetBotsByBotIdAclChannelIdentitiesData,
  type GetBotsByBotIdDependenciesByDepIdScriptData,
  type GetBotsByBotIdDependenciesData,
  type GetBotsByBotIdScheduleByIdSessionsData,
  type GetSupermarketAppsData,
  type HandlersSupermarketAppSummary,
  type HandlersWorkspaceDependencyOperationResponse,
  type HandlersWorkspaceDependencyPreflightResponse,
  type HandlersWorkspaceDependencyScriptResponse,
  type PatchBotsByIdChannelByPlatformStatusData,
  type PostBotsByBotIdAclRulesData,
  type PostBotsByBotIdAppsByInstallationIdConnectorsByConnectorTypeApiKeyData,
  type PostBotsByBotIdAppsByInstallationIdConnectorsByConnectorTypeOauthData,
  type PostBotsByBotIdAppsData,
  type PostBotsByBotIdAppsUpdateData,
  type PostBotsByBotIdChannelManagersData,
  type PostBotsByBotIdDependenciesByDepIdInstallData,
  type PostBotsByBotIdDependenciesByDepIdReinstallData,
  type PostBotsByBotIdDependenciesByDepIdUpdateData,
  type PostBotsByBotIdDependenciesPreflightData,
  type PostBotsByBotIdHooksTestData,
  type PostBotsByBotIdMcpByIdOauthAuthorizeData,
  type PostBotsByBotIdMcpByIdOauthDiscoverData,
  type PostBotsByBotIdMcpByIdOauthExchangeData,
  type PostBotsByBotIdMcpData,
  type PostBotsByBotIdMcpOpsBatchDeleteData,
  type PostBotsByBotIdScheduleData,
  type PostBotsByIdChannelByPlatformWebhookEndpointData,
  type PutBotsByBotIdAclDefaultEffectData,
  type PutBotsByBotIdAclRulesByRuleIdData,
  type PutBotsByBotIdMcpByIdData,
  type PutBotsByBotIdMcpOpsImportData,
  type PutBotsByBotIdScheduleByIdData,
  type PutBotsByIdChannelByPlatformData,
  type PutUsersMeReadStateData,
} from '@memohai/sdk'
import {
  dataPlaneTeamHeaders,
  hasWorkspaceScope,
  sdkApiUrl,
  sdkClient,
  useCurrentTeamId,
} from '../transport/client'
import { createProviderMutation } from './provider-mutation'
import { disconnectConnector, setConnectorEnabled, type ConnectorChange } from './connector-state'
import { getMessages } from '@/infra/i18n'
import {
  appConnectionFailure,
  authorizationSignal,
  UnconfirmedAppConnection,
  type AppAuthorizationRequest,
} from '../supermarket/app-authorization'
import { connectorCatalogForDisplay } from '../supermarket/app-connectors'
import { fetchAppRemovalPreview } from '../supermarket/app-removal'
import { apiErrorCorrelation, UserFacingError } from '../transport/errors'
import { QUERY_KEY_HEADS } from '../sync/query-keys'
import { createScopedMutation } from '../sync/scoped-mutation'
import {
  fetchSSEProblem,
  isSSEErrorEvent,
  openJsonSseStream,
  streamJsonSse,
  type SSEErrorEvent,
} from '../transport/sse'

export interface IntegrationSseEvent {
  type: string
  [key: string]: unknown
}

function isIntegrationSseEvent(value: unknown): value is IntegrationSseEvent {
  return Boolean(value && typeof value === 'object' && typeof (value as Record<string, unknown>).type === 'string')
}

export const integrationKeys = {
  channelsCatalog: (teamId: string) => [QUERY_KEY_HEADS.channels, 'catalog', teamId] as const,
  channelPlatform: (teamId: string, platform: string) =>
    [QUERY_KEY_HEADS.channels, 'platform', teamId, platform] as const,
  botChannels: (teamId: string, botId: string) =>
    [QUERY_KEY_HEADS.botChannels, teamId, botId] as const,
  botChannelDetail: (teamId: string, botId: string, platform: string) =>
    [QUERY_KEY_HEADS.botChannels, teamId, botId, platform] as const,
  channelManagers: (teamId: string, botId: string) =>
    [QUERY_KEY_HEADS.channels, 'managers', teamId, botId] as const,
  webhookTunnel: (teamId: string) => [QUERY_KEY_HEADS.channels, 'webhook-tunnel', teamId] as const,
  aclRules: (teamId: string, botId: string) => [QUERY_KEY_HEADS.acl, 'rules', teamId, botId] as const,
  aclDefaultEffect: (teamId: string, botId: string) =>
    [QUERY_KEY_HEADS.acl, 'default-effect', teamId, botId] as const,
  aclIdentities: (
    teamId: string,
    botId: string,
    query?: GetBotsByBotIdAclChannelIdentitiesData['query'],
  ) => [QUERY_KEY_HEADS.acl, 'identities', teamId, botId, query ?? null] as const,
  aclChannelTypeConversations: (teamId: string, botId: string, channelType: string) =>
    [QUERY_KEY_HEADS.acl, 'channel-type-conversations', teamId, botId, channelType] as const,
  aclChannelIdentityConversations: (teamId: string, botId: string, channelIdentityId: string) =>
    [QUERY_KEY_HEADS.acl, 'channel-identity-conversations', teamId, botId, channelIdentityId] as const,
  mcpList: (teamId: string, botId: string) => [QUERY_KEY_HEADS.mcp, 'list', teamId, botId] as const,
  mcpDetail: (teamId: string, botId: string, id: string) =>
    [QUERY_KEY_HEADS.mcp, 'detail', teamId, botId, id] as const,
  mcpOAuthStatus: (teamId: string, botId: string, id: string) =>
    [QUERY_KEY_HEADS.mcp, 'oauth-status', teamId, botId, id] as const,
  appsList: (teamId: string, botId: string) => [QUERY_KEY_HEADS.apps, 'list', teamId, botId] as const,
  appDetail: (teamId: string, botId: string, installationId: string) =>
    [QUERY_KEY_HEADS.apps, 'detail', teamId, botId, installationId] as const,
  appRemovalPreview: (teamId: string, botId: string, installationId: string) =>
    [QUERY_KEY_HEADS.apps, 'removal-preview', teamId, botId, installationId] as const,
  connectors: (teamId: string, botId: string) =>
    [QUERY_KEY_HEADS.apps, 'connectors', teamId, botId] as const,
  connectorDetail: (teamId: string, botId: string, connectionId: string) =>
    [QUERY_KEY_HEADS.apps, 'connector-detail', teamId, botId, connectionId] as const,
  connectorsCatalog: (teamId: string) =>
    [QUERY_KEY_HEADS.apps, 'connectors-catalog', teamId] as const,
  supermarketApps: (teamId: string, query?: GetSupermarketAppsData['query']) =>
    [QUERY_KEY_HEADS.supermarket, 'apps', teamId, query ?? null] as const,
  supermarketAppDetail: (teamId: string, registryId: string, appId: string, revision?: string) =>
    [QUERY_KEY_HEADS.supermarket, 'app-detail', teamId, registryId, appId, revision ?? null] as const,
  supermarketSkills: (teamId: string) => [QUERY_KEY_HEADS.supermarket, 'skills', teamId] as const,
  supermarketCategories: (teamId: string) =>
    [QUERY_KEY_HEADS.supermarket, 'categories', teamId] as const,
  supermarketRegistries: (teamId: string) =>
    [QUERY_KEY_HEADS.supermarket, 'registries', teamId] as const,
  workspaceDependencies: (teamId: string) =>
    [QUERY_KEY_HEADS.workspaceDependencies, 'catalog', teamId] as const,
  botDependencies: (teamId: string, botId: string) =>
    [QUERY_KEY_HEADS.workspaceDependencies, 'bot', teamId, botId] as const,
  dependencyScript: (
    teamId: string,
    botId: string,
    depId: string,
    query?: GetBotsByBotIdDependenciesByDepIdScriptData['query'],
  ) => [QUERY_KEY_HEADS.workspaceDependencies, 'script', teamId, botId, depId, query ?? null] as const,
  hooksEvents: (teamId: string, botId: string) =>
    [QUERY_KEY_HEADS.hooks, 'events', teamId, botId] as const,
  schedules: (teamId: string, botId: string) =>
    [QUERY_KEY_HEADS.schedules, 'list', teamId, botId] as const,
  scheduleDetail: (teamId: string, botId: string, id: string) =>
    [QUERY_KEY_HEADS.schedules, 'detail', teamId, botId, id] as const,
  scheduleLogs: (teamId: string, botId: string, id?: string) =>
    [QUERY_KEY_HEADS.schedules, 'logs', teamId, botId, id ?? 'all'] as const,
  scheduleSessions: (
    teamId: string,
    botId: string,
    scheduleId: string,
    query?: GetBotsByBotIdScheduleByIdSessionsData['query'],
  ) => [QUERY_KEY_HEADS.schedules, 'sessions', teamId, botId, scheduleId, query ?? null] as const,
  unread: (teamId: string) => [QUERY_KEY_HEADS.attention, 'unread', teamId] as const,
}

export function workspaceDependencyIconUrl(digest: string): string {
  return sdkApiUrl({
    subresource: true,
    url: '/workspace-dependencies/icons/{digest}',
    path: { digest },
  })
}

export function supermarketArtifactIconUrl(digest: string): string {
  return sdkApiUrl({
    subresource: true,
    url: '/supermarket/artifacts/icon/{digest}',
    path: { digest },
  })
}

// ---------------------------------------------------------------------------
// 4 App SSE streams + Attention Events SSE stream
// ---------------------------------------------------------------------------

function withResponseObserver(onResponse?: (response: Response) => void): typeof fetchSSEProblem {
  if (!onResponse) return fetchSSEProblem
  return async (input, init) => {
    const response = await fetchSSEProblem(input, init)
    onResponse(response)
    return response
  }
}

export function openAppInstallStream(
  botId: string,
  body: PostBotsByBotIdAppsData['body'],
  options: { signal?: AbortSignal; teamId?: string; onResponse?: (response: Response) => void } = {},
) {
  return openJsonSseStream<IntegrationSseEvent>({
    signal: options.signal,
    invalidEventMessage: 'Invalid app install stream event',
    failureMessage: 'App installation stream failed',
    isEvent: isIntegrationSseEvent,
    open: (request) =>
      postBotsByBotIdApps({
        path: { bot_id: botId },
        body,
        headers: { ...dataPlaneTeamHeaders(options.teamId), ...request.headers },
        signal: request.signal,
        fetch: withResponseObserver(options.onResponse),
        onSseError: request.onSseError,
        responseValidator: request.responseValidator,
        sseMaxRetryAttempts: request.sseMaxRetryAttempts,
      }) as Promise<{ stream: unknown }>,
  })
}

export function openAppUpdateStream(
  botId: string,
  body: PostBotsByBotIdAppsUpdateData['body'],
  options: { signal?: AbortSignal; teamId?: string; onResponse?: (response: Response) => void } = {},
) {
  return openJsonSseStream<IntegrationSseEvent>({
    signal: options.signal,
    invalidEventMessage: 'Invalid app update stream event',
    failureMessage: 'App update stream failed',
    isEvent: isIntegrationSseEvent,
    open: (request) =>
      postBotsByBotIdAppsUpdate({
        path: { bot_id: botId },
        body,
        headers: { ...dataPlaneTeamHeaders(options.teamId), ...request.headers },
        signal: request.signal,
        fetch: withResponseObserver(options.onResponse),
        onSseError: request.onSseError,
        responseValidator: request.responseValidator,
        sseMaxRetryAttempts: request.sseMaxRetryAttempts,
      }) as Promise<{ stream: unknown }>,
  })
}

export function openAppResumeStream(
  botId: string,
  installationId: string,
  options: { signal?: AbortSignal; teamId?: string; onResponse?: (response: Response) => void } = {},
) {
  return openJsonSseStream<IntegrationSseEvent>({
    signal: options.signal,
    invalidEventMessage: 'Invalid app resume stream event',
    failureMessage: 'App resume stream failed',
    isEvent: isIntegrationSseEvent,
    open: (request) =>
      postBotsByBotIdAppsByInstallationIdResume({
        path: { bot_id: botId, installation_id: installationId },
        headers: { ...dataPlaneTeamHeaders(options.teamId), ...request.headers },
        signal: request.signal,
        fetch: withResponseObserver(options.onResponse),
        onSseError: request.onSseError,
        responseValidator: request.responseValidator,
        sseMaxRetryAttempts: request.sseMaxRetryAttempts,
      }) as Promise<{ stream: unknown }>,
  })
}

export function openAppRemoveStream(
  botId: string,
  installationId: string,
  query?: DeleteBotsByBotIdAppsByInstallationIdData['query'],
  options: { signal?: AbortSignal; teamId?: string; onResponse?: (response: Response) => void } = {},
) {
  return openJsonSseStream<IntegrationSseEvent>({
    signal: options.signal,
    invalidEventMessage: 'Invalid app remove stream event',
    failureMessage: 'App removal stream failed',
    isEvent: isIntegrationSseEvent,
    open: (request) =>
      deleteBotsByBotIdAppsByInstallationId({
        path: { bot_id: botId, installation_id: installationId },
        query,
        headers: { ...dataPlaneTeamHeaders(options.teamId), ...request.headers },
        signal: request.signal,
        fetch: withResponseObserver(options.onResponse),
        onSseError: request.onSseError,
        responseValidator: request.responseValidator,
        sseMaxRetryAttempts: request.sseMaxRetryAttempts,
      }) as Promise<{ stream: unknown }>,
  })
}

export type DependencyOperationAction = 'install' | 'update' | 'reinstall'

export type WorkspaceDependencyStreamEvent =
  | { type: 'started'; dependency_id: string; version?: string; definition_revision?: string }
  | { type: 'log'; stream: 'stdout' | 'stderr'; data: string }
  | { type: 'done'; version?: string; entrypoints?: Record<string, string>; definition_revision?: string }
  | SSEErrorEvent

function isStringRecord(value: unknown): value is Record<string, string> {
  return (
    Boolean(value)
    && typeof value === 'object'
    && !Array.isArray(value)
    && Object.values(value as Record<string, unknown>).every((entry) => typeof entry === 'string')
  )
}

export function isWorkspaceDependencyStreamEvent(value: unknown): value is WorkspaceDependencyStreamEvent {
  if (!value || typeof value !== 'object') return false
  const event = value as Record<string, unknown>
  if (event.definition_revision !== undefined && typeof event.definition_revision !== 'string') return false
  switch (event.type) {
    case 'started':
      return typeof event.dependency_id === 'string'
        && (event.version === undefined || typeof event.version === 'string')
    case 'log':
      return (event.stream === 'stdout' || event.stream === 'stderr')
        && typeof event.data === 'string'
    case 'done':
      return (event.version === undefined || typeof event.version === 'string')
        && (event.entrypoints === undefined || isStringRecord(event.entrypoints))
    case 'error':
      return isSSEErrorEvent(event)
    default:
      return false
  }
}

export function openDependencyInstallStream(
  botId: string,
  depId: string,
  body?: PostBotsByBotIdDependenciesByDepIdInstallData['body'],
  options: { signal?: AbortSignal; teamId?: string } = {},
) {
  return openJsonSseStream<WorkspaceDependencyStreamEvent>({
    signal: options.signal,
    invalidEventMessage: 'Invalid workspace dependency stream event',
    failureMessage: 'Workspace dependency stream failed',
    isEvent: isWorkspaceDependencyStreamEvent,
    open: (request) =>
      postBotsByBotIdDependenciesByDepIdInstall({
        path: { bot_id: botId, dep_id: depId },
        body,
        headers: { ...dataPlaneTeamHeaders(options.teamId), ...request.headers },
        signal: request.signal,
        fetch: request.fetch,
        onSseError: request.onSseError,
        responseValidator: request.responseValidator,
        sseMaxRetryAttempts: request.sseMaxRetryAttempts,
      }) as Promise<{ stream: unknown }>,
  })
}

export function openDependencyUpdateStream(
  botId: string,
  depId: string,
  body?: PostBotsByBotIdDependenciesByDepIdUpdateData['body'],
  options: { signal?: AbortSignal; teamId?: string } = {},
) {
  return openJsonSseStream<WorkspaceDependencyStreamEvent>({
    signal: options.signal,
    invalidEventMessage: 'Invalid workspace dependency stream event',
    failureMessage: 'Workspace dependency stream failed',
    isEvent: isWorkspaceDependencyStreamEvent,
    open: (request) =>
      postBotsByBotIdDependenciesByDepIdUpdate({
        path: { bot_id: botId, dep_id: depId },
        body,
        headers: { ...dataPlaneTeamHeaders(options.teamId), ...request.headers },
        signal: request.signal,
        fetch: request.fetch,
        onSseError: request.onSseError,
        responseValidator: request.responseValidator,
        sseMaxRetryAttempts: request.sseMaxRetryAttempts,
      }) as Promise<{ stream: unknown }>,
  })
}

export function openDependencyReinstallStream(
  botId: string,
  depId: string,
  body?: PostBotsByBotIdDependenciesByDepIdReinstallData['body'],
  options: { signal?: AbortSignal; teamId?: string } = {},
) {
  return openJsonSseStream<WorkspaceDependencyStreamEvent>({
    signal: options.signal,
    invalidEventMessage: 'Invalid workspace dependency stream event',
    failureMessage: 'Workspace dependency stream failed',
    isEvent: isWorkspaceDependencyStreamEvent,
    open: (request) =>
      postBotsByBotIdDependenciesByDepIdReinstall({
        path: { bot_id: botId, dep_id: depId },
        body,
        headers: { ...dataPlaneTeamHeaders(options.teamId), ...request.headers },
        signal: request.signal,
        fetch: request.fetch,
        onSseError: request.onSseError,
        responseValidator: request.responseValidator,
        sseMaxRetryAttempts: request.sseMaxRetryAttempts,
      }) as Promise<{ stream: unknown }>,
  })
}

export interface WorkspaceDependencyStreamRequestOptions {
  sessionId?: string
  definitionRevision?: string
  prerequisiteRevisions?: Record<string, string>
  version?: string
  signal?: AbortSignal
  teamId?: string
}

export async function* streamDependencyOperation(
  botId: string,
  depId: string,
  action: DependencyOperationAction,
  options: WorkspaceDependencyStreamRequestOptions = {},
): AsyncGenerator<WorkspaceDependencyStreamEvent, void, unknown> {
  const version = options.version?.trim() ?? ''
  const definitionRevision = options.definitionRevision?.trim() ?? ''
  const sessionId = options.sessionId?.trim() ?? ''
  const body = version || definitionRevision || sessionId || options.prerequisiteRevisions
    ? {
        version: version || undefined,
        definition_revision: definitionRevision || undefined,
        session_id: sessionId || undefined,
        prerequisite_revisions: options.prerequisiteRevisions,
      }
    : undefined

  yield* streamJsonSse<WorkspaceDependencyStreamEvent>({
    signal: options.signal,
    invalidEventMessage: 'Invalid workspace dependency stream event',
    failureMessage: 'Workspace dependency stream failed',
    isEvent: isWorkspaceDependencyStreamEvent,
    open: (request) => {
      const common = {
        path: { bot_id: botId, dep_id: depId },
        body,
        headers: { ...dataPlaneTeamHeaders(options.teamId), ...request.headers },
        signal: request.signal,
        fetch: request.fetch,
        onSseError: request.onSseError,
        responseValidator: request.responseValidator,
        sseMaxRetryAttempts: request.sseMaxRetryAttempts,
      }
      if (action === 'update') return postBotsByBotIdDependenciesByDepIdUpdate(common) as Promise<{ stream: unknown }>
      if (action === 'reinstall') return postBotsByBotIdDependenciesByDepIdReinstall(common) as Promise<{ stream: unknown }>
      return postBotsByBotIdDependenciesByDepIdInstall(common) as Promise<{ stream: unknown }>
    },
  })
}

export function openAttentionEventsStream(
  options: { signal?: AbortSignal; teamId?: string } = {},
) {
  return openJsonSseStream<IntegrationSseEvent>({
    signal: options.signal,
    invalidEventMessage: 'Invalid attention event',
    failureMessage: 'Attention stream failed',
    isEvent: isIntegrationSseEvent,
    open: (request) =>
      getUsersMeAttentionEvents({
        headers: { ...dataPlaneTeamHeaders(options.teamId), ...request.headers },
        signal: request.signal,
        fetch: request.fetch,
        onSseError: request.onSseError,
        responseValidator: request.responseValidator,
        sseMaxRetryAttempts: request.sseMaxRetryAttempts,
      }) as Promise<{ stream: unknown }>,
  })
}

// ---------------------------------------------------------------------------
// Channels & ACL & Webhook Tunnel
// ---------------------------------------------------------------------------

export function useChannelsCatalogQuery(options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.channelsCatalog(teamId),
    queryFn: async ({ signal }) =>
      (await getChannels({ headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && hasWorkspaceScope(teamId),
  })
}

export function useChannelPlatformQuery(
  platform: string,
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.channelPlatform(teamId, platform),
    queryFn: async ({ signal }) =>
      (await getChannelsByPlatform({ path: { platform }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(platform) && hasWorkspaceScope(teamId),
  })
}

function botChannelsQuery(teamId: string, botId: string) {
  return queryOptions({
    queryKey: integrationKeys.botChannels(teamId, botId),
    queryFn: async ({ signal }) =>
      (await getBotsByIdChannels({
        path: { id: botId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true,
      })).data,
  })
}

export function useBotChannelsQuery(botId: string, options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    ...botChannelsQuery(teamId, botId),
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export function useBotChannelQuery(
  botId: string,
  platform: string,
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.botChannelDetail(teamId, botId, platform),
    queryFn: async ({ signal }) =>
      (await getBotsByIdChannelByPlatform({ path: { id: botId, platform }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && Boolean(platform) && hasWorkspaceScope(teamId),
  })
}

export function useChannelManagersQuery(botId: string, options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.channelManagers(teamId, botId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdChannelManagers({ path: { bot_id: botId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export function useWebhookTunnelStatusQuery(
  options: {
    enabled?: boolean
    teamId?: string
    refetchInterval?: number | false
    refetchIntervalInBackground?: boolean
  } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.webhookTunnel(teamId),
    queryFn: async ({ signal }) =>
      (await getWebhookTunnelStatus({ headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && hasWorkspaceScope(teamId),
    refetchInterval: options.refetchInterval,
    refetchIntervalInBackground: options.refetchIntervalInBackground,
  })
}

export interface WeixinQrStartResponse {
  qr_code?: string
  qr_code_url?: string
}

export interface WeixinQrPollBody {
  qr_code: string
  poll_host?: string
  verify_code?: string
}

export type WeixinQrPollStatus =
  | 'wait'
  | 'scanned'
  | 'need_verify_code'
  | 'verify_code_blocked'
  | 'expired'
  | 'confirmed'
  | 'already_bound'
  | string

export interface WeixinQrPollResponse {
  status?: WeixinQrPollStatus
  poll_host?: string
}

export async function startWeixinQrLogin(
  botId: string,
  options: { signal?: AbortSignal; teamId?: string } = {},
): Promise<WeixinQrStartResponse> {
  const { data } = await sdkClient.post<{ 200: WeixinQrStartResponse }, unknown, true>({
    url: '/bots/{bot_id}/channel/weixin/qr/start',
    path: { bot_id: botId },
    body: {},
    headers: {
      ...dataPlaneTeamHeaders(options.teamId),
      'Content-Type': 'application/json',
    },
    signal: options.signal,
    throwOnError: true,
  })
  return data
}

export async function pollWeixinQrLogin(
  botId: string,
  body: WeixinQrPollBody,
  options: { signal?: AbortSignal; teamId?: string } = {},
): Promise<WeixinQrPollResponse> {
  const { data } = await sdkClient.post<{ 200: WeixinQrPollResponse }, unknown, true>({
    url: '/bots/{bot_id}/channel/weixin/qr/poll',
    path: { bot_id: botId },
    body,
    headers: {
      ...dataPlaneTeamHeaders(options.teamId),
      'Content-Type': 'application/json',
    },
    signal: options.signal,
    throwOnError: true,
  })
  return data
}

export const useStartWeixinQrLoginMutation = createScopedMutation<
  WeixinQrStartResponse,
  { botId: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId }, ctx) => startWeixinQrLogin(botId, { teamId: ctx.capturedTeamId }),
})

export const usePollWeixinQrLoginMutation = createScopedMutation<
  WeixinQrPollResponse,
  { botId: string; body: WeixinQrPollBody; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    pollWeixinQrLogin(botId, body, { teamId: ctx.capturedTeamId }),
})

export function useAclRulesQuery(botId: string, options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.aclRules(teamId, botId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdAclRules({ path: { bot_id: botId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export function useAclDefaultEffectQuery(botId: string, options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.aclDefaultEffect(teamId, botId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdAclDefaultEffect({ path: { bot_id: botId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export function useAclChannelIdentitiesQuery(
  botId: string,
  query?: GetBotsByBotIdAclChannelIdentitiesData['query'],
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.aclIdentities(teamId, botId, query),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdAclChannelIdentities({
        path: { bot_id: botId },
        query,
        headers: dataPlaneTeamHeaders(teamId),
        signal,
        throwOnError: true,
      })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export function useAclChannelTypeConversationsQuery(
  botId: string,
  channelType: string,
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.aclChannelTypeConversations(teamId, botId, channelType),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdAclChannelTypesByChannelTypeConversations({
        path: { bot_id: botId, channel_type: channelType },
        headers: dataPlaneTeamHeaders(teamId),
        signal,
        throwOnError: true,
      })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && Boolean(channelType) && hasWorkspaceScope(teamId),
  })
}

export function useAclChannelIdentityConversationsQuery(
  botId: string,
  channelIdentityId: string,
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.aclChannelIdentityConversations(teamId, botId, channelIdentityId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdAclChannelIdentitiesByChannelIdentityIdConversations({
        path: { bot_id: botId, channel_identity_id: channelIdentityId },
        headers: dataPlaneTeamHeaders(teamId),
        signal,
        throwOnError: true,
      })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && Boolean(channelIdentityId) && hasWorkspaceScope(teamId),
  })
}

export const useUpsertBotChannelMutation = createScopedMutation<
  unknown,
  { botId: string; platform: string; body: PutBotsByIdChannelByPlatformData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, platform, body }, ctx) =>
    (await putBotsByIdChannelByPlatform({ path: { id: botId, platform }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId, platform }) => [
    integrationKeys.botChannels(teamId, botId),
    integrationKeys.botChannelDetail(teamId, botId, platform),
  ],
})

export const useDeleteBotChannelMutation = createScopedMutation<
  unknown,
  { botId: string; platform: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, platform }, ctx) =>
    (await deleteBotsByIdChannelByPlatform({ path: { id: botId, platform }, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId, platform }) => [
    integrationKeys.botChannels(teamId, botId),
    integrationKeys.botChannelDetail(teamId, botId, platform),
  ],
})

export const useUpdateBotChannelStatusMutation = createScopedMutation<
  unknown,
  { botId: string; platform: string; body: PatchBotsByIdChannelByPlatformStatusData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, platform, body }, ctx) =>
    (await patchBotsByIdChannelByPlatformStatus({ path: { id: botId, platform }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId, platform }) => [
    integrationKeys.botChannels(teamId, botId),
    integrationKeys.botChannelDetail(teamId, botId, platform),
  ],
})

export const useCreateChannelWebhookEndpointMutation = createScopedMutation<
  unknown,
  { botId: string; platform: string; body: PostBotsByIdChannelByPlatformWebhookEndpointData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, platform, body }, ctx) =>
    (await postBotsByIdChannelByPlatformWebhookEndpoint({ path: { id: botId, platform }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
})

export const useAddChannelManagerMutation = createScopedMutation<
  unknown,
  { botId: string; body: PostBotsByBotIdChannelManagersData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    (await postBotsByBotIdChannelManagers({ path: { bot_id: botId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [integrationKeys.channelManagers(teamId, botId)],
})

export const useRemoveChannelManagerMutation = createScopedMutation<
  unknown,
  { botId: string; channelIdentityId: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, channelIdentityId }, ctx) =>
    (await deleteBotsByBotIdChannelManagersByChannelIdentityId({
      path: { bot_id: botId, channel_identity_id: channelIdentityId },
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
  invalidateKeys: (teamId, _data, { botId }) => [integrationKeys.channelManagers(teamId, botId)],
})

export const useCreateAclRuleMutation = createScopedMutation<
  unknown,
  { botId: string; body: PostBotsByBotIdAclRulesData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    (await postBotsByBotIdAclRules({ path: { bot_id: botId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [integrationKeys.aclRules(teamId, botId)],
})

export const useUpdateAclRuleMutation = createScopedMutation<
  unknown,
  { botId: string; ruleId: string; body: PutBotsByBotIdAclRulesByRuleIdData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, ruleId, body }, ctx) =>
    (await putBotsByBotIdAclRulesByRuleId({ path: { bot_id: botId, rule_id: ruleId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [integrationKeys.aclRules(teamId, botId)],
})

export const useDeleteAclRuleMutation = createScopedMutation<
  unknown,
  { botId: string; ruleId: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, ruleId }, ctx) =>
    (await deleteBotsByBotIdAclRulesByRuleId({ path: { bot_id: botId, rule_id: ruleId }, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [integrationKeys.aclRules(teamId, botId)],
})

export const useUpdateAclDefaultEffectMutation = createScopedMutation<
  unknown,
  { botId: string; body: PutBotsByBotIdAclDefaultEffectData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    (await putBotsByBotIdAclDefaultEffect({ path: { bot_id: botId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [integrationKeys.aclDefaultEffect(teamId, botId)],
})

// ---------------------------------------------------------------------------
// MCP
// ---------------------------------------------------------------------------

export function useBotMcpListQuery(botId: string, options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.mcpList(teamId, botId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdMcp({ path: { bot_id: botId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export function useBotMcpDetailQuery(
  botId: string,
  id: string,
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.mcpDetail(teamId, botId, id),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdMcpById({ path: { bot_id: botId, id }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && Boolean(id) && hasWorkspaceScope(teamId),
  })
}

export function useBotMcpOAuthStatusQuery(
  botId: string,
  id: string,
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.mcpOAuthStatus(teamId, botId, id),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdMcpByIdOauthStatus({
        path: { bot_id: botId, id }, headers: dataPlaneTeamHeaders(teamId),
        signal: authorizationSignal(signal), throwOnError: true,
      })).data,
    retry: false,
    enabled: (options.enabled ?? true) && Boolean(botId) && Boolean(id) && hasWorkspaceScope(teamId),
  })
}

export const useCreateBotMcpMutation = createScopedMutation<
  unknown,
  { botId: string; body: PostBotsByBotIdMcpData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    (await postBotsByBotIdMcp({ path: { bot_id: botId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [integrationKeys.mcpList(teamId, botId)],
})

export const useUpdateBotMcpMutation = createScopedMutation<
  unknown,
  { botId: string; id: string; body: PutBotsByBotIdMcpByIdData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, id, body }, ctx) =>
    (await putBotsByBotIdMcpById({ path: { bot_id: botId, id }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId, id }) => [
    integrationKeys.mcpList(teamId, botId),
    integrationKeys.mcpDetail(teamId, botId, id),
  ],
})

export const useDeleteBotMcpMutation = createScopedMutation<
  unknown,
  { botId: string; id: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, id }, ctx) =>
    (await deleteBotsByBotIdMcpById({ path: { bot_id: botId, id }, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId, id }) => [
    integrationKeys.mcpList(teamId, botId),
    integrationKeys.mcpDetail(teamId, botId, id),
  ],
})

export const useProbeBotMcpMutation = createScopedMutation<
  unknown,
  { botId: string; id: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, id }, ctx) =>
    (await postBotsByBotIdMcpByIdProbe({ path: { bot_id: botId, id }, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
})

export const useExportBotMcpMutation = createScopedMutation<unknown, { botId: string; teamId?: string }>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId }, ctx) =>
    (await getBotsByBotIdMcpOpsExport({ path: { bot_id: botId }, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
})

export const useImportBotMcpMutation = createScopedMutation<
  unknown,
  { botId: string; body: PutBotsByBotIdMcpOpsImportData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    (await putBotsByBotIdMcpOpsImport({ path: { bot_id: botId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [integrationKeys.mcpList(teamId, botId)],
})

export const useBatchDeleteBotMcpMutation = createScopedMutation<
  unknown,
  { botId: string; body: PostBotsByBotIdMcpOpsBatchDeleteData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    (await postBotsByBotIdMcpOpsBatchDelete({ path: { bot_id: botId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [integrationKeys.mcpList(teamId, botId)],
})

export const useDiscoverMcpOAuthMutation = createProviderMutation<
  unknown,
  { botId: string; id: string; body?: PostBotsByBotIdMcpByIdOauthDiscoverData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, id, body }, ctx) =>
    (await postBotsByBotIdMcpByIdOauthDiscover({
      path: { bot_id: botId, id }, body, headers: ctx.dataPlaneHeaders,
      signal: AbortSignal.timeout(45_000), throwOnError: true,
    })).data,
})

export const useAuthorizeMcpOAuthMutation = createProviderMutation<
  unknown,
  { botId: string; id: string; body: PostBotsByBotIdMcpByIdOauthAuthorizeData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, id, body }, ctx) =>
    (await postBotsByBotIdMcpByIdOauthAuthorize({
      path: { bot_id: botId, id }, body, headers: ctx.dataPlaneHeaders,
      signal: AbortSignal.timeout(30_000), throwOnError: true,
    })).data,
})

export const useExchangeMcpOAuthMutation = createScopedMutation<
  unknown,
  { botId: string; id: string; body: PostBotsByBotIdMcpByIdOauthExchangeData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  networkMode: 'always',
  gcTime: 0,
  mutationFn: async ({ botId, id, body }, ctx) =>
    (await postBotsByBotIdMcpByIdOauthExchange({
      path: { bot_id: botId, id }, body, headers: ctx.dataPlaneHeaders,
      signal: AbortSignal.timeout(35_000), throwOnError: true,
    })).data,
  invalidateKeys: (teamId, _data, { botId, id }) => [integrationKeys.mcpOAuthStatus(teamId, botId, id)],
})

export const useRevokeMcpOAuthTokenMutation = createProviderMutation<
  unknown,
  { botId: string; id: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, id }, ctx) => {
    await deleteBotsByBotIdMcpByIdOauthToken({
      path: { bot_id: botId, id }, headers: ctx.dataPlaneHeaders,
      signal: AbortSignal.timeout(15_000), throwOnError: true,
    })
  },
  invalidateKeys: (teamId, _data, { botId, id }) => [integrationKeys.mcpOAuthStatus(teamId, botId, id)],
})

// ---------------------------------------------------------------------------
// Apps, Connectors, Supermarket, Dependencies, Hooks, Schedules, Attention
// ---------------------------------------------------------------------------

export function useBotAppsQuery(
  botId: string,
  options: {
    enabled?: boolean
    verifyOnOpen?: boolean
    teamId?: string
    refetchInterval?: number | false
    refetchIntervalInBackground?: boolean
  } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.appsList(teamId, botId),
    ...(options.verifyOnOpen ? { staleTime: 0, retry: false } : {}),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdApps({ path: { bot_id: botId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
    refetchInterval: options.refetchInterval,
    refetchIntervalInBackground: options.refetchIntervalInBackground,
  })
}

export function useBotAppDetailQuery(
  botId: string,
  installationId: string,
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.appDetail(teamId, botId, installationId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdAppsByInstallationId({
        path: { bot_id: botId, installation_id: installationId },
        headers: dataPlaneTeamHeaders(teamId),
        signal,
        throwOnError: true,
      })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && Boolean(installationId) && hasWorkspaceScope(teamId),
  })
}

export function useBotAppRemovalPreviewQuery(
  botId: string,
  installationId: string,
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.appRemovalPreview(teamId, botId, installationId),
    staleTime: 0,
    retry: false,
    queryFn: ({ signal }) => fetchAppRemovalPreview(botId, teamId, installationId, signal),
    enabled: (options.enabled ?? true) && Boolean(botId) && Boolean(installationId) && hasWorkspaceScope(teamId),
  })
}

export const useCheckBotAppUpdatesMutation = createScopedMutation<
  unknown,
  { botId: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId }, ctx) =>
    (await postBotsByBotIdAppsCheckUpdates({ path: { bot_id: botId }, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [integrationKeys.appsList(teamId, botId)],
})

export function useBotConnectorsQuery(botId: string, options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.connectors(teamId, botId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdConnectors({ path: { bot_id: botId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export function useBotConnectorDetailQuery(
  botId: string,
  connectionId: string,
  options: {
    enabled?: boolean
    teamId?: string
    refetchInterval?: number | false
    refetchIntervalInBackground?: boolean
  } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.connectorDetail(teamId, botId, connectionId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdConnectorsByConnectionId({
        path: { bot_id: botId, connection_id: connectionId },
        headers: dataPlaneTeamHeaders(teamId),
        signal,
        throwOnError: true,
      })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && Boolean(connectionId) && hasWorkspaceScope(teamId),
    refetchInterval: options.refetchInterval,
    refetchIntervalInBackground: options.refetchIntervalInBackground,
  })
}

export async function fetchBotConnectorDetail(
  botId: string,
  connectionId: string,
  options: { signal?: AbortSignal; teamId?: string } = {},
) {
  const { data } = await getBotsByBotIdConnectorsByConnectionId({
    path: { bot_id: botId, connection_id: connectionId },
    headers: dataPlaneTeamHeaders(options.teamId),
    signal: options.signal,
    throwOnError: true,
  })
  return data
}

export interface ConnectorAuthorizationWindow {
  readonly open: (url: string) => Promise<void>
  readonly closed?: () => boolean
  readonly close?: () => void
}

export async function requestConnectorReauth(
  botId: string,
  connectionId: string,
  options: {
    signal: AbortSignal
    teamId: string
    scope?: string
    connectorType?: string
    window: ConnectorAuthorizationWindow
  },
): Promise<void> {
  const { teamId, signal, window: authWindow } = options
  const original = await fetchBotConnectorDetail(botId, connectionId, {
    signal: authorizationSignal(signal), teamId,
  })
  signal.throwIfAborted()
  if (authWindow.closed?.()) throw new Error('oauth_popup_blocked')
  const { data } = await postBotsByBotIdConnectorsByConnectionIdReauth({
    path: { bot_id: botId, connection_id: connectionId },
    headers: dataPlaneTeamHeaders(teamId),
    signal: authorizationSignal(signal),
    throwOnError: true,
  })
  const url = data?.authorization_url?.trim()
  if (!url) throw new UnconfirmedAppConnection()
  signal.throwIfAborted()
  await authWindow.open(url)
  await waitForConnectorOAuth({
    botId,
    connectionId,
    teamId,
    signal,
    previouslyActive: original?.status === 'active',
    isPopupClosed: authWindow.closed,
    closePopup: authWindow.close,
  })
}

export const CONNECTOR_OAUTH_TIMEOUT_MS = 120_000
export const CONNECTOR_OAUTH_CANCELLED_CODE = 'oauth_cancelled'

export function isConnectorOAuthCancelled(error: unknown): boolean {
  return error instanceof Error && error.message === CONNECTOR_OAUTH_CANCELLED_CODE
}

export function waitForConnectorOAuth(options: {
  botId: string
  connectionId: string
  connectorType?: string
  method?: string
  previouslyActive?: boolean
  isPopupClosed?: () => boolean
  closePopup?: () => void
  signal?: AbortSignal
  teamId?: string
  timeoutMs?: number
  intervalMs?: number
}): Promise<void> {
  const timeoutMs = options.timeoutMs ?? CONNECTOR_OAUTH_TIMEOUT_MS
  const intervalMs = options.intervalMs ?? 2_000
  return new Promise((resolve, reject) => {
    let completed = false
    let wasPending = !options.previouslyActive
    let pollTimer: ReturnType<typeof setTimeout> | undefined
    const controller = new AbortController()
    let pollError: unknown

    const finish = (error?: Error) => {
      if (completed) return
      completed = true
      if (pollTimer) clearTimeout(pollTimer)
      clearTimeout(deadline)
      controller.abort()
      options.signal?.removeEventListener('abort', onAbort)
      options.closePopup?.()
      if (error) reject(error)
      else resolve()
    }
    const deadline = setTimeout(() => finish(new UnconfirmedAppConnection(pollError)), timeoutMs)

    function onAbort() {
      finish(new Error(CONNECTOR_OAUTH_CANCELLED_CODE))
    }

    const poll = async () => {
      if (completed) return
      try {
        const connector = await fetchBotConnectorDetail(options.botId, options.connectionId, {
          signal: authorizationSignal(controller.signal),
          teamId: options.teamId,
        })
        if (completed) return
        pollError = undefined
        if (connector?.status === 'pending') wasPending = true
        if (connector?.status === 'active' && wasPending) {
          finish()
          return
        }
        if (connector?.status === 'reauth_required' || connector?.status === 'authorization_failed') {
          finish(Object.assign(new UserFacingError(getMessages().connectors_oauthFailed()), apiErrorCorrelation(connector)))
          return
        }
      } catch (error) {
        if (completed) return
        pollError = error
      }
      if (options.isPopupClosed?.()) {
        finish(new UnconfirmedAppConnection(pollError))
        return
      }
      pollTimer = setTimeout(() => void poll(), intervalMs)
    }

    if (options.signal?.aborted) {
      finish(new Error(CONNECTOR_OAUTH_CANCELLED_CODE))
      return
    }
    options.signal?.addEventListener('abort', onAbort)
    void poll()
  })
}

export function useConnectorsCatalogQuery(options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.connectorsCatalog(teamId),
    select: connectorCatalogForDisplay,
    queryFn: async ({ signal }) =>
      (await getConnectorsCatalog({ headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && hasWorkspaceScope(teamId),
    staleTime: 5 * 60_000,
  })
}

export const useConnectAppApiKeyMutation = createScopedMutation<
  void,
  AppAuthorizationRequest & {
    body: PostBotsByBotIdAppsByInstallationIdConnectorsByConnectorTypeApiKeyData['body']
  }
>({
  networkMode: 'always',
  gcTime: 0,
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, installationId, connectorType, body, signal }, ctx) => {
    await postBotsByBotIdAppsByInstallationIdConnectorsByConnectorTypeApiKey({
      path: { bot_id: botId, installation_id: installationId, connector_type: connectorType },
      body,
      headers: ctx.dataPlaneHeaders,
      signal: authorizationSignal(signal, 30_000),
      throwOnError: true,
    }).catch(error => { throw appConnectionFailure(error, 'api_key') })
  },
  invalidateKeys: (teamId, _data, { botId }) => [
    integrationKeys.connectors(teamId, botId),
    integrationKeys.appsList(teamId, botId),
  ],
})

export const useConnectAppOAuthMutation = createScopedMutation<
  void,
  AppAuthorizationRequest & {
    body: PostBotsByBotIdAppsByInstallationIdConnectorsByConnectorTypeOauthData['body']
    window: ConnectorAuthorizationWindow
  }
>({
  networkMode: 'always',
  gcTime: 0,
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, installationId, connectorType, body, signal, window: authWindow }, ctx) => {
    const teamId = ctx.capturedTeamId
    if (authWindow.closed?.()) throw new Error('oauth_popup_blocked')
    const { data } = await postBotsByBotIdAppsByInstallationIdConnectorsByConnectorTypeOauth({
      path: { bot_id: botId, installation_id: installationId, connector_type: connectorType },
      body,
      headers: ctx.dataPlaneHeaders,
      signal: authorizationSignal(signal),
      throwOnError: true,
    }).catch(error => { throw appConnectionFailure(error, 'oauth2') })
    const connectionId = data?.connection_id?.trim()
    const url = data?.authorization_url?.trim()
    if (!connectionId || !url) throw new UnconfirmedAppConnection()
    try {
      signal.throwIfAborted()
      await authWindow.open(url)
    } catch (error) {
      throw new UnconfirmedAppConnection(error)
    }
    await waitForConnectorOAuth({
      botId,
      connectionId,
      teamId,
      signal,
      isPopupClosed: authWindow.closed,
      closePopup: authWindow.close,
    })
  },
  invalidateKeys: (teamId, _data, { botId }) => [
    integrationKeys.connectors(teamId, botId),
    integrationKeys.appsList(teamId, botId),
  ],
})

function connectorChangeKeys(teamId: string, input: ConnectorChange) {
  const { botId, connectionId } = input
  return [
    integrationKeys.connectors(teamId, botId),
    integrationKeys.appsList(teamId, botId),
    integrationKeys.connectorDetail(teamId, botId, connectionId),
    [QUERY_KEY_HEADS.apps, 'detail', teamId, botId] as const,
  ]
}

export const useUpdateConnectorMutation = createScopedMutation<void, ConnectorChange & { enabled: boolean }>({
  networkMode: 'always',
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: setConnectorEnabled,
  invalidateKeys: (teamId, _data, input) => connectorChangeKeys(teamId, input),
})

export const useReauthConnectorMutation = createScopedMutation<
  unknown,
  { botId: string; connectionId: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, connectionId }, ctx) =>
    (await postBotsByBotIdConnectorsByConnectionIdReauth({
      path: { bot_id: botId, connection_id: connectionId },
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
})

export const useDeleteConnectorMutation = createScopedMutation<void, ConnectorChange>({
  networkMode: 'always',
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: disconnectConnector,
  invalidateKeys: (teamId, _data, input) => connectorChangeKeys(teamId, input),
})

async function fetchConnectorApps(teamId: string, signal: AbortSignal): Promise<HandlersSupermarketAppSummary[]> {
  const apps: HandlersSupermarketAppSummary[] = []
  for (let page = 1; ; page++) {
    const { data } = await getSupermarketApps({
      query: { component: 'connectors', page, limit: 100 },
      headers: dataPlaneTeamHeaders(teamId),
      signal,
      throwOnError: true,
    })
    const batch = data.data ?? []
    apps.push(...batch)
    if (!batch.length || apps.length >= (data.total ?? 0)) return apps
  }
}

export function useConnectorAppsQuery(options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: [QUERY_KEY_HEADS.supermarket, 'connector-apps', teamId],
    queryFn: ({ signal }) => fetchConnectorApps(teamId, signal),
    enabled: options.enabled !== false && hasWorkspaceScope(teamId),
    staleTime: 5 * 60_000,
  })
}

export function useSupermarketAppsQuery(
  query?: GetSupermarketAppsData['query'],
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId } = useCurrentTeamId()
  return useQuery(supermarketAppsOptions(options.teamId ?? teamId, query, options.enabled))
}

export function useSupermarketPreviews(categories: readonly { id: string }[], limit: number) {
  const { teamId } = useCurrentTeamId()
  return useQueries({
    queries: categories.map(({ id }) =>
      supermarketAppsOptions(teamId, { category: id, page: 1, limit, sort: 'relevance' })),
  })
}

function supermarketAppsOptions(teamId: string, query?: GetSupermarketAppsData['query'], enabled = true) {
  return queryOptions({
    queryKey: integrationKeys.supermarketApps(teamId, query),
    queryFn: async ({ signal }) =>
      (await getSupermarketApps({
        query,
        headers: dataPlaneTeamHeaders(teamId),
        signal,
        throwOnError: true,
      })).data,
    enabled: enabled && hasWorkspaceScope(teamId),
  })
}

export async function fetchSupermarketAppDetail(
  registryId: string,
  appId: string,
  options: { revision?: string; signal?: AbortSignal; teamId?: string } = {},
) {
  const revision = options.revision?.trim()
  const { data } = revision
    ? await getSupermarketRegistriesByRegistryIdAppsByAppIdReleasesByRevision({
        path: { registry_id: registryId, app_id: appId, revision },
        headers: dataPlaneTeamHeaders(options.teamId),
        signal: options.signal,
        throwOnError: true,
      })
    : await getSupermarketRegistriesByRegistryIdAppsByAppId({
        path: { registry_id: registryId, app_id: appId },
        headers: dataPlaneTeamHeaders(options.teamId),
        signal: options.signal,
        throwOnError: true,
      })
  return {
    ...data,
    tags: data.tags ?? [],
    skills: data.skills ?? [],
    dependencies: data.dependencies ?? [],
    connectors: data.connectors ?? [],
  }
}

export function useSupermarketAppDetailQuery(
  registryId: string,
  appId: string,
  options: { revision?: string; enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  const revision = options.revision?.trim() || undefined
  return useQuery({
    queryKey: integrationKeys.supermarketAppDetail(teamId, registryId, appId, revision),
    queryFn: ({ signal }) =>
      fetchSupermarketAppDetail(registryId, appId, { revision, signal, teamId }),
    enabled: (options.enabled ?? true) && Boolean(registryId) && Boolean(appId) && hasWorkspaceScope(teamId),
  })
}

export function useSupermarketSkillsQuery(options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.supermarketSkills(teamId),
    queryFn: async ({ signal }) =>
      (await getSupermarketSkills({ headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && hasWorkspaceScope(teamId),
  })
}

export function useSupermarketCategoriesQuery(options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.supermarketCategories(teamId),
    queryFn: async ({ signal }) =>
      (await getSupermarketCategories({ headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && hasWorkspaceScope(teamId),
  })
}

export function useSupermarketRegistriesQuery(options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.supermarketRegistries(teamId),
    queryFn: async ({ signal }) =>
      (await getSupermarketRegistries({ headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && hasWorkspaceScope(teamId),
  })
}

export function useWorkspaceDependenciesQuery(options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.workspaceDependencies(teamId),
    queryFn: async ({ signal }) =>
      (await getWorkspaceDependencies({ headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && hasWorkspaceScope(teamId),
  })
}

export function useBotDependenciesQuery(
  botId: string,
  query?: GetBotsByBotIdDependenciesData['query'],
  options: {
    enabled?: boolean
    teamId?: string
    refetchInterval?: number | false
    refetchIntervalInBackground?: boolean
  } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.botDependencies(teamId, botId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdDependencies({
        path: { bot_id: botId },
        query,
        headers: dataPlaneTeamHeaders(teamId),
        signal,
        throwOnError: true,
      })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
    refetchInterval: options.refetchInterval,
    refetchIntervalInBackground: options.refetchIntervalInBackground,
  })
}

export async function preflightDependencies(
  botId: string,
  dependencyIds: string[],
  options: { signal?: AbortSignal; teamId?: string } = {},
): Promise<HandlersWorkspaceDependencyPreflightResponse> {
  const { data, response } = await postBotsByBotIdDependenciesPreflight({
    path: { bot_id: botId },
    body: { dependency_ids: dependencyIds },
    headers: dataPlaneTeamHeaders(options.teamId),
    signal: options.signal,
    throwOnError: true,
  })
  return { ...data, ...apiErrorCorrelation({ data, response }) }
}

export const usePreflightDependenciesMutation = createScopedMutation<
  HandlersWorkspaceDependencyPreflightResponse,
  { botId: string; body: PostBotsByBotIdDependenciesPreflightData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    preflightDependencies(botId, body.dependency_ids ?? [], { teamId: ctx.capturedTeamId }),
})

export const useCheckBotDependenciesUpdatesMutation = createScopedMutation<
  unknown,
  { botId: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId }, ctx) =>
    (await postBotsByBotIdDependenciesCheckUpdates({
      path: { bot_id: botId },
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
  invalidateKeys: (teamId, _data, { botId }) => [integrationKeys.botDependencies(teamId, botId)],
})

export async function fetchDependencyScript(
  botId: string,
  depId: string,
  query: GetBotsByBotIdDependenciesByDepIdScriptData['query'],
  options: { signal?: AbortSignal; teamId?: string } = {},
): Promise<HandlersWorkspaceDependencyScriptResponse> {
  const { data } = await getBotsByBotIdDependenciesByDepIdScript({
    path: { bot_id: botId, dep_id: depId },
    query,
    headers: dataPlaneTeamHeaders(options.teamId),
    signal: options.signal,
    throwOnError: true,
  })
  return data
}

export function useDependencyScriptQuery(
  botId: string,
  depId: string,
  query?: GetBotsByBotIdDependenciesByDepIdScriptData['query'],
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.dependencyScript(teamId, botId, depId, query),
    queryFn: ({ signal }) => fetchDependencyScript(botId, depId, query, { signal, teamId }),
    enabled: (options.enabled ?? true) && Boolean(botId) && Boolean(depId) && hasWorkspaceScope(teamId),
  })
}

export async function rollbackDependency(
  botId: string,
  depId: string,
  options: { signal?: AbortSignal; teamId?: string } = {},
): Promise<HandlersWorkspaceDependencyOperationResponse> {
  const { data } = await postBotsByBotIdDependenciesByDepIdRollback({
    path: { bot_id: botId, dep_id: depId },
    headers: dataPlaneTeamHeaders(options.teamId),
    signal: options.signal,
    throwOnError: true,
  })
  return data
}

export const useRollbackDependencyMutation = createScopedMutation<
  HandlersWorkspaceDependencyOperationResponse,
  { botId: string; depId: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, depId }, ctx) =>
    rollbackDependency(botId, depId, { teamId: ctx.capturedTeamId }),
  invalidateKeys: (teamId, _data, { botId }) => [
    integrationKeys.botDependencies(teamId, botId),
    integrationKeys.appsList(teamId, botId),
  ],
})

export function useBotHooksEventsQuery(botId: string, options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.hooksEvents(teamId, botId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdHooksEvents({
        path: { bot_id: botId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true,
      })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export const useTestBotHookMutation = createScopedMutation<
  unknown,
  {
    botId: string
    teamId?: string
    body: PostBotsByBotIdHooksTestData['body']
    file?: { scope: string; path: string; computerId: string; revision?: string }
    signal?: AbortSignal
  }
>({
  networkMode: 'always',
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body, signal }, ctx) =>
    (await postBotsByBotIdHooksTest({
      path: { bot_id: botId },
      body,
      headers: ctx.dataPlaneHeaders,
      signal,
      throwOnError: true,
    })).data,
})

export function useBotSchedulesQuery(botId: string, options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.schedules(teamId, botId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdSchedule({ path: { bot_id: botId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export function useBotScheduleDetailQuery(
  botId: string,
  id: string,
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.scheduleDetail(teamId, botId, id),
    staleTime: 0,
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdScheduleById({ path: { bot_id: botId, id }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && Boolean(id) && hasWorkspaceScope(teamId),
  })
}

export function useBotScheduleLogsQuery(
  botId: string,
  scheduleId?: string,
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.scheduleLogs(teamId, botId, scheduleId),
    queryFn: async ({ signal }) =>
      scheduleId
        ? (await getBotsByBotIdScheduleByIdLogs({ path: { bot_id: botId, id: scheduleId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data
        : (await getBotsByBotIdScheduleLogs({ path: { bot_id: botId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export function useScheduleSessionsQuery(
  botId: string,
  scheduleId: string,
  query?: GetBotsByBotIdScheduleByIdSessionsData['query'],
  options: { enabled?: boolean; teamId?: string; verifyOnOpen?: boolean } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.scheduleSessions(teamId, botId, scheduleId, query),
    ...(options.verifyOnOpen ? { staleTime: 0 } : {}),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdScheduleByIdSessions({
        path: { bot_id: botId, id: scheduleId },
        query,
        headers: dataPlaneTeamHeaders(teamId),
        signal,
        throwOnError: true,
      })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && Boolean(scheduleId) && hasWorkspaceScope(teamId),
  })
}

export const useCreateBotScheduleMutation = createScopedMutation<
  unknown,
  { botId: string; body: PostBotsByBotIdScheduleData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    (await postBotsByBotIdSchedule({ path: { bot_id: botId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [integrationKeys.schedules(teamId, botId)],
})

export const useUpdateBotScheduleMutation = createScopedMutation<
  unknown,
  { botId: string; id: string; body: PutBotsByBotIdScheduleByIdData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, id, body }, ctx) =>
    (await putBotsByBotIdScheduleById({ path: { bot_id: botId, id }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId, id }) => [
    integrationKeys.schedules(teamId, botId),
    integrationKeys.scheduleDetail(teamId, botId, id),
  ],
})

export const useDeleteBotScheduleMutation = createScopedMutation<
  unknown,
  { botId: string; id: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, id }, ctx) =>
    (await deleteBotsByBotIdScheduleById({ path: { bot_id: botId, id }, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId, id }) => [
    integrationKeys.schedules(teamId, botId),
    integrationKeys.scheduleDetail(teamId, botId, id),
  ],
})

export const useClearBotScheduleLogsMutation = createScopedMutation<
  unknown,
  { botId: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  networkMode: 'always',
  mutationFn: async ({ botId }, ctx) => {
    await deleteBotsByBotIdScheduleLogs({
      path: { bot_id: botId }, headers: ctx.dataPlaneHeaders, throwOnError: true,
    })
  },
  // Clearing is Bot-wide. Both the per-task log and run lists come from schedule_logs.
  invalidateKeys: (teamId, _data, { botId }) => [
    [QUERY_KEY_HEADS.schedules, 'logs', teamId, botId],
    [QUERY_KEY_HEADS.schedules, 'sessions', teamId, botId],
  ],
})

export type UnreadAttentionList = GetUsersMeUnreadResponse

export function useUnreadAttentionQuery(options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: integrationKeys.unread(teamId),
    queryFn: async ({ signal }) =>
      (await getUsersMeUnread({ headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && hasWorkspaceScope(teamId),
  })
}

export const useUpdateReadStateMutation = createScopedMutation<
  unknown,
  { body: PutUsersMeReadStateData['body']; teamId: string; scope?: string; signal?: AbortSignal }
>({
  networkMode: 'always',
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ body, signal }, ctx) =>
    (await putUsersMeReadState({ body, headers: ctx.dataPlaneHeaders, signal, throwOnError: true })).data,
  invalidateKeys: (teamId) => [integrationKeys.unread(teamId)],
})
