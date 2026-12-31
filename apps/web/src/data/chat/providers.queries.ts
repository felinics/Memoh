import type { LlmProvider } from '@memoh/api-sdk'
import { providerClient } from '../v2'
import { useCurrentUserQuery } from '../account/auth.queries'
import { chatCatalogOptions } from './chatCatalog'
import { createProvider, editCatalog, getCatalog, getProvider, modelIdentity, modelRecord, probe, providerRecord, refreshCatalog, updateProvider } from './provider-api'
import { useQuery } from '@tanstack/react-query'
import {
  deleteBotsByBotIdMemory,
  deleteBotsByBotIdMemoryById,
  deleteProvidersByIdOauthToken,
  getBotsByBotIdMemory,
  getBotsByBotIdMemoryGraph,
  getBotsByBotIdMemoryStatus,
  getBotsByBotIdMemoryUsage,
  getMemoryConfig,
  getModelsById,
  getProvidersByIdOauthAuthorize,
  getProvidersByIdOauthStatus,
  getProvidersCatalogModels,
  getProviderTemplates,
  getProviderTemplatesById,
  postBotsByBotIdMemory,
  postBotsByBotIdMemoryCompact,
  postBotsByBotIdMemoryIngest,
  postBotsByBotIdMemoryRebuild,
  postBotsByBotIdMemorySearch,
  postProvidersByIdOauthPoll,
  postProvidersFromTemplate,
  putBotsByBotIdMemoryByMemoryId,
  putMemoryConfig,
  putModelsModelByModelId,
  type GetBotsByBotIdMemoryData,
  type GetProviderTemplatesData,
  type ProvidersGetResponse,
  type ProvidersOAuthStatus,
  type PostBotsByBotIdMemoryCompactData,
  type PostBotsByBotIdMemoryData,
  type PostBotsByBotIdMemoryIngestData,
  type PostBotsByBotIdMemorySearchData,
  type PostModelsData,
  type PostProvidersByIdImportCatalogModelsData,
  type PostProvidersByIdImportModelsData,
  type PostProvidersByIdOauthPollData,
  type PostProvidersData,
  type PostProvidersFromTemplateData,
  type PutBotsByBotIdMemoryByMemoryIdData,
  type PutMemoryConfigData,
  type PutModelsByIdData,
  type PutModelsModelByModelIdData,
  type PutProvidersByIdData,
} from '@memohai/sdk'
import { dataPlaneTeamHeaders, hasWorkspaceScope, useCurrentTeamId } from '../transport/client'
import { QUERY_KEY_HEADS } from '../sync/query-keys'
import { createScopedMutation } from '../sync/scoped-mutation'
import { createProviderMutation } from '../integrations/provider-mutation'
function authorizationSignal(signal: AbortSignal | undefined, timeoutMs: number): AbortSignal {
  const timeout = AbortSignal.timeout(timeoutMs)
  return signal ? AbortSignal.any([signal, timeout]) : timeout
}

export type SecretFieldState =
  | { readonly mode: 'ref'; readonly secret_ref: string; readonly masked_preview?: string }
  | { readonly mode: 'clear' }
  | { readonly mode: 'replace'; readonly value: string }

export interface SerializeSecretFieldOptions {
  readonly clearValue?: '' | null
}

export function serializeSecretField(
  state: SecretFieldState,
  options: SerializeSecretFieldOptions = {},
): string | null | undefined {
  if (state.mode === 'ref') return undefined
  if (state.mode === 'clear') return options.clearValue === null ? null : ''
  return state.value
}

export function serializeSecretFields(
  fields: Record<string, SecretFieldState>,
  options: SerializeSecretFieldOptions = {},
): Record<string, string | null> {
  const result: Record<string, string | null> = {}
  for (const [key, state] of Object.entries(fields)) {
    const serialized = serializeSecretField(state, options)
    if (serialized !== undefined) {
      result[key] = serialized
    }
  }
  return result
}

export const providerKeys = {
  all: [QUERY_KEY_HEADS.providers] as const,
  list: (teamId: string) => [QUERY_KEY_HEADS.providers, 'list', teamId] as const,
  detail: (teamId: string, id: string) => [QUERY_KEY_HEADS.providers, 'detail', teamId, id] as const,
  providerModelsAll: (teamId: string) => [QUERY_KEY_HEADS.providers, 'models', teamId] as const,
  providerModels: (teamId: string, id: string) =>
    [QUERY_KEY_HEADS.providers, 'models', teamId, id] as const,
  oauthStatus: (teamId: string, id: string) =>
    [QUERY_KEY_HEADS.providers, 'oauth-status', teamId, id] as const,
  templatesAll: (teamId: string) => [QUERY_KEY_HEADS.providerTemplates, teamId] as const,
  templates: (teamId: string, domain?: string) =>
    domain
      ? ([QUERY_KEY_HEADS.providerTemplates, teamId, domain] as const)
      : ([QUERY_KEY_HEADS.providerTemplates, teamId] as const),
  templateDetail: (teamId: string, id: string) =>
    [QUERY_KEY_HEADS.providerTemplates, teamId, 'detail', id] as const,
  modelsDevCatalog: (teamId: string, source: string, clientType: string) =>
    [QUERY_KEY_HEADS.providers, 'models-dev-catalog', teamId, source, clientType] as const,
}

export const modelKeys = {
  all: [QUERY_KEY_HEADS.models] as const,
  list: (teamId: string) => [QUERY_KEY_HEADS.models, 'list', teamId] as const,
  detail: (teamId: string, id: string) => [QUERY_KEY_HEADS.models, 'detail', teamId, id] as const,
}

export const memoryKeys = {
  all: [QUERY_KEY_HEADS.memory] as const,
  config: (teamId: string) => [QUERY_KEY_HEADS.memory, 'config', teamId] as const,
  botList: (teamId: string, botId: string) => [QUERY_KEY_HEADS.memory, 'bot', teamId, botId] as const,
  botGraph: (teamId: string, botId: string) => [QUERY_KEY_HEADS.memory, 'graph', teamId, botId] as const,
  botStatus: (teamId: string, botId: string) => [QUERY_KEY_HEADS.memory, 'status', teamId, botId] as const,
  botUsage: (teamId: string, botId: string) => [QUERY_KEY_HEADS.memory, 'usage', teamId, botId] as const,
}

export function useProvidersQuery(options: { enabled?: boolean; teamId?: string } = {}) {
  return useProviderDirectory(options, providers => providers.map(providerRecord))
}

function useProviderDirectory<T>(options: { enabled?: boolean; teamId?: string; verifyOnOpen?: boolean }, select: (providers: LlmProvider[]) => T) {
  const { teamId } = useCurrentTeamId()
  const userId = useCurrentUserQuery().data?.id ?? ''
  const tenantId = options.teamId ?? teamId
  return useQuery({
    ...chatCatalogOptions({ tenantId, userId }), select,
    enabled: options.enabled !== false && !!userId && !!tenantId && tenantId === teamId,
    ...(options.verifyOnOpen ? { staleTime: 0 } : {}),
  })
}

export function useProviderQuery(id: string, options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: providerKeys.detail(teamId, id),
    queryFn: async ({ signal }) =>
      providerRecord(await getProvider(teamId, id, signal)),
    enabled: (options.enabled ?? true) && Boolean(id) && hasWorkspaceScope(teamId),
  })
}

export function useProviderModelsQuery(id: string, options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: providerKeys.providerModels(teamId, id),
    queryFn: async ({ signal }) => {
      const { models, layered } = await getCatalog(teamId, id, signal)
      return { models: models.map(model => modelRecord(id, model)), layered }
    },
    enabled: (options.enabled ?? true) && Boolean(id) && hasWorkspaceScope(teamId),
  })
}

export function useProviderOAuthStatusQuery(id: string, options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: providerKeys.oauthStatus(teamId, id),
    queryFn: async ({ signal }) =>
      (await getProvidersByIdOauthStatus({
        path: { id }, headers: dataPlaneTeamHeaders(teamId), throwOnError: true,
        signal: authorizationSignal(signal, 30_000),
      })).data,
    enabled: (options.enabled ?? true) && Boolean(id) && hasWorkspaceScope(teamId),
  })
}

export type ProviderTemplateDomain = 'llm' | 'speech' | 'transcription' | 'video'

export function useProviderTemplatesQuery(
  options: { domain?: ProviderTemplateDomain | string; enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  const query: GetProviderTemplatesData['query'] = options.domain
    ? { domain: options.domain }
    : undefined
  return useQuery({
    queryKey: providerKeys.templates(teamId, options.domain),
    queryFn: async ({ signal }) =>
      (await getProviderTemplates({ query, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && hasWorkspaceScope(teamId),
    staleTime: 5 * 60_000,
  })
}

export function useModelsDevCatalog(
  source: string | undefined,
  clientType: string,
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  const resolvedSource = source?.trim() ?? ''
  const resolvedClientType = clientType.trim()
  return useQuery({
    queryKey: providerKeys.modelsDevCatalog(teamId, resolvedSource, resolvedClientType),
    queryFn: async ({ signal }) =>
      (await getProvidersCatalogModels({
        query: { source: resolvedSource, client_type: resolvedClientType },
        headers: dataPlaneTeamHeaders(teamId),
        signal,
        throwOnError: true,
      })).data,
    enabled: (options.enabled ?? true) && Boolean(resolvedSource) && Boolean(resolvedClientType) && hasWorkspaceScope(teamId),
    staleTime: 30_000,
  })
}

export function useProviderTemplateQuery(id: string, options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: providerKeys.templateDetail(teamId, id),
    queryFn: async ({ signal }) =>
      (await getProviderTemplatesById({ path: { id }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(id) && hasWorkspaceScope(teamId),
  })
}

export function useModelsQuery(options: { enabled?: boolean; teamId?: string; verifyOnOpen?: boolean } = {}) {
  return useProviderDirectory(options, providers => providers.flatMap(provider => provider.models.map(model => modelRecord(provider.id, model))))
}

export function useModelQuery(id: string, options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: modelKeys.detail(teamId, id),
    queryFn: async ({ signal }) =>
      (await getModelsById({ path: { id }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(id) && hasWorkspaceScope(teamId),
  })
}

export function useMemoryConfigQuery(options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: memoryKeys.config(teamId),
    queryFn: async ({ signal }) =>
      (await getMemoryConfig({ headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && hasWorkspaceScope(teamId),
  })
}

export function useBotMemoryQuery(
  botId: string,
  query?: GetBotsByBotIdMemoryData['query'],
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: memoryKeys.botList(teamId, botId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdMemory({ path: { bot_id: botId }, query, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export function useBotMemoryGraphQuery(botId: string, options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: memoryKeys.botGraph(teamId, botId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdMemoryGraph({ path: { bot_id: botId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export function useBotMemoryStatusQuery(botId: string, options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: memoryKeys.botStatus(teamId, botId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdMemoryStatus({ path: { bot_id: botId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export function useBotMemoryUsageQuery(botId: string, options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: memoryKeys.botUsage(teamId, botId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdMemoryUsage({ path: { bot_id: botId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export const useCreateProviderMutation = createProviderMutation<
  ProvidersGetResponse,
  { body: PostProvidersData['body'] & { enable?: boolean }; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ body }, ctx) =>
    createProvider(ctx.capturedTeamId, body),
  invalidateKeys: (teamId) => [providerKeys.list(teamId), ['v2', teamId, 'chatProviders']],
})

function capabilityProviderListKeys(teamId: string) {
  return [
    [QUERY_KEY_HEADS.speechProviders, teamId] as const,
    [QUERY_KEY_HEADS.transcriptionProviders, teamId] as const,
    [QUERY_KEY_HEADS.videoProviders, teamId] as const,
  ]
}

export const useCreateProviderFromTemplateMutation = createProviderMutation<
  ProvidersGetResponse,
  { body: PostProvidersFromTemplateData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ body }, ctx) =>
    (await postProvidersFromTemplate({ body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId) => [
    ['v2', teamId, 'chatProviders'],
    providerKeys.list(teamId),
    providerKeys.templatesAll(teamId),
    ...capabilityProviderListKeys(teamId),
  ],
})

export const useUpdateProviderMutation = createProviderMutation<
  ProvidersGetResponse,
  { id: string; body: PutProvidersByIdData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ id, body }, ctx) =>
    updateProvider(ctx.capturedTeamId, id, body),
  invalidateKeys: (teamId, _data, { id }) => [
    ['v2', teamId, 'chatProviders'],
    providerKeys.list(teamId),
    providerKeys.detail(teamId, id),
    providerKeys.templatesAll(teamId),
    ...capabilityProviderListKeys(teamId),
  ],
})

export const useDeleteProviderMutation = createProviderMutation<unknown, { id: string; teamId?: string }>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ id }, ctx) =>
    providerClient.deleteProvider({ providerId: id }, { headers: { 'X-Memoh-Tenant-ID': ctx.capturedTeamId } }),
  invalidateKeys: (teamId, _data, { id }) => [
    ['v2', teamId, 'chatProviders'],
    providerKeys.list(teamId),
    providerKeys.detail(teamId, id),
    providerKeys.providerModels(teamId, id),
    providerKeys.templatesAll(teamId),
    modelKeys.list(teamId),
    ...capabilityProviderListKeys(teamId),
  ],
})

export const useTestProviderMutation = createProviderMutation<unknown, { id: string; teamId?: string }>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ id }, ctx) =>
    probe(ctx.capturedTeamId, id),
})

export { CatalogRefreshStatus } from '@memoh/api-sdk'
export type CatalogRefreshResult = Awaited<ReturnType<typeof refreshCatalog>>

export const useImportProviderModelsMutation = createProviderMutation<
  CatalogRefreshResult,
  { id: string; body: PostProvidersByIdImportModelsData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ id }, ctx) =>
    refreshCatalog(ctx.capturedTeamId, id),
  invalidateKeys: (teamId, _data, { id }) => [
    ['v2', teamId, 'chatProviders'],
    providerKeys.providerModels(teamId, id),
    modelKeys.list(teamId),
  ],
})

export const useImportProviderCatalogModelsMutation = createProviderMutation<
  CatalogRefreshResult,
  { id: string; body: PostProvidersByIdImportCatalogModelsData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ id }, ctx) =>
    refreshCatalog(ctx.capturedTeamId, id),
  invalidateKeys: (teamId, _data, { id }) => [
    ['v2', teamId, 'chatProviders'],
    providerKeys.providerModels(teamId, id),
    modelKeys.list(teamId),
  ],
})

export const useSyncProviderMutation = createProviderMutation<CatalogRefreshResult, { id: string; teamId?: string }>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ id }, ctx) =>
    refreshCatalog(ctx.capturedTeamId, id),
  invalidateKeys: (teamId, _data, { id }) => [
    ['v2', teamId, 'chatProviders'],
    providerKeys.providerModels(teamId, id),
    modelKeys.list(teamId),
  ],
})

export const useAuthorizeProviderOAuthMutation = createProviderMutation<ProvidersOAuthStatus, { id: string; teamId?: string }>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ id }, ctx) => {
    const { data } = await getProvidersByIdOauthAuthorize({
      path: { id }, headers: ctx.dataPlaneHeaders, signal: AbortSignal.timeout(30_000), throwOnError: true,
    })
    return { configured: true, mode: data.mode ?? 'device', has_token: false, expired: false, device: data.device }
  },
})

export const usePollProviderOAuthMutation = createProviderMutation<
  ProvidersOAuthStatus,
  { id: string; body: PostProvidersByIdOauthPollData['body']; signal: AbortSignal; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ id, body, signal }, ctx) => {
    signal.throwIfAborted()
    const { data } = await postProvidersByIdOauthPoll({
      path: { id }, body, headers: ctx.dataPlaneHeaders, throwOnError: true,
      signal: authorizationSignal(signal, 30_000),
    })
    signal.throwIfAborted()
    return data
  },
  onCacheWrite: (client, data, { id }, ctx) => {
    const queryKey = providerKeys.oauthStatus(ctx.capturedTeamId, id)
    void client.cancelQueries({ queryKey })
    client.setQueryData(queryKey, data)
  },
  invalidateKeys: (teamId, _data, { id, signal }, error) =>
    error && !signal.aborted ? [providerKeys.oauthStatus(teamId, id)] : [],
})

export const useRevokeProviderOAuthTokenMutation = createProviderMutation<void, { id: string; teamId?: string }>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ id }, ctx) => {
    await deleteProvidersByIdOauthToken({
      path: { id }, headers: ctx.dataPlaneHeaders, signal: AbortSignal.timeout(30_000), throwOnError: true,
    })
  },
  invalidateKeys: (teamId, _data, { id }) => [providerKeys.oauthStatus(teamId, id)],
})

export const useCreateModelMutation = createProviderMutation<
  unknown,
  { body: PostModelsData['body']; providerId?: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ body }, ctx) =>
    editCatalog(ctx.capturedTeamId, body.provider_id, undefined, body),
  invalidateKeys: (teamId, _data, { body, providerId }) => {
    const resolvedProviderId = providerId ?? body.provider_id
    return [
      ['v2', teamId, 'chatProviders'],
      modelKeys.list(teamId),
      resolvedProviderId
        ? providerKeys.providerModels(teamId, resolvedProviderId)
        : providerKeys.providerModelsAll(teamId),
      ...capabilityProviderListKeys(teamId),
    ]
  },
})

export const useUpdateModelMutation = createProviderMutation<
  unknown,
  { id: string; body: PutModelsByIdData['body']; providerId?: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ id, body }, ctx) =>
    editCatalog(ctx.capturedTeamId, ...modelIdentity(id), body),
  invalidateKeys: (teamId, _data, { id, providerId }) => [
    ['v2', teamId, 'chatProviders'],
    modelKeys.list(teamId),
    modelKeys.detail(teamId, id),
    providerId ? providerKeys.providerModels(teamId, providerId) : providerKeys.providerModelsAll(teamId),
    ...capabilityProviderListKeys(teamId),
  ],
})

export const useUpdateModelByModelIdMutation = createProviderMutation<
  unknown,
  { modelId: string; body: PutModelsModelByModelIdData['body']; providerId?: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ modelId, body }, ctx) =>
    (await putModelsModelByModelId({ path: { modelId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { providerId }) => [
    ['v2', teamId, 'chatProviders'],
    modelKeys.list(teamId),
    providerId ? providerKeys.providerModels(teamId, providerId) : providerKeys.providerModelsAll(teamId),
    ...capabilityProviderListKeys(teamId),
  ],
})

export const useDeleteModelMutation = createProviderMutation<
  unknown,
  { id: string; providerId?: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ id }, ctx) =>
    editCatalog(ctx.capturedTeamId, ...modelIdentity(id)),
  invalidateKeys: (teamId, _data, { id, providerId }) => [
    ['v2', teamId, 'chatProviders'],
    modelKeys.list(teamId),
    modelKeys.detail(teamId, id),
    providerId ? providerKeys.providerModels(teamId, providerId) : providerKeys.providerModelsAll(teamId),
    ...capabilityProviderListKeys(teamId),
  ],
})

export const useTestModelMutation = createProviderMutation<unknown, { id: string; teamId?: string }>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ id }, ctx) =>
    probe(ctx.capturedTeamId, ...modelIdentity(id)),
})

export const useUpdateMemoryConfigMutation = createScopedMutation<
  unknown,
  { body: PutMemoryConfigData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ body }, ctx) =>
    (await putMemoryConfig({ body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId) => [memoryKeys.config(teamId)],
})

export const useCreateBotMemoryMutation = createScopedMutation<
  unknown,
  { botId: string; body: PostBotsByBotIdMemoryData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    (await postBotsByBotIdMemory({ path: { bot_id: botId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [memoryKeys.botList(teamId, botId)],
})

export const useUpdateBotMemoryMutation = createScopedMutation<
  unknown,
  { botId: string; memoryId: string; body: PutBotsByBotIdMemoryByMemoryIdData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, memoryId, body }, ctx) =>
    (await putBotsByBotIdMemoryByMemoryId({
      path: { bot_id: botId, memory_id: memoryId },
      body,
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
  invalidateKeys: (teamId, _data, { botId }) => [memoryKeys.botList(teamId, botId)],
})

export const useDeleteBotMemoryItemMutation = createScopedMutation<
  unknown,
  { botId: string; memoryId: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, memoryId }, ctx) =>
    (await deleteBotsByBotIdMemoryById({ path: { bot_id: botId, id: memoryId }, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [memoryKeys.botList(teamId, botId)],
})

export const useClearBotMemoryMutation = createScopedMutation<unknown, { botId: string; teamId?: string }>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId }, ctx) =>
    (await deleteBotsByBotIdMemory({ path: { bot_id: botId }, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [
    memoryKeys.botList(teamId, botId),
    memoryKeys.botGraph(teamId, botId),
    memoryKeys.botStatus(teamId, botId),
  ],
})

export const useSearchBotMemoryMutation = createScopedMutation<
  unknown,
  { botId: string; body: PostBotsByBotIdMemorySearchData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    (await postBotsByBotIdMemorySearch({ path: { bot_id: botId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
})

export const useCompactBotMemoryMutation = createScopedMutation<
  unknown,
  { botId: string; body: PostBotsByBotIdMemoryCompactData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    (await postBotsByBotIdMemoryCompact({ path: { bot_id: botId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [memoryKeys.botStatus(teamId, botId)],
})

export const useIngestBotMemoryMutation = createScopedMutation<
  unknown,
  { botId: string; body: PostBotsByBotIdMemoryIngestData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    (await postBotsByBotIdMemoryIngest({ path: { bot_id: botId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [memoryKeys.botList(teamId, botId), memoryKeys.botStatus(teamId, botId)],
})

export const useRebuildBotMemoryMutation = createScopedMutation<unknown, { botId: string; teamId?: string }>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId }, ctx) =>
    (await postBotsByBotIdMemoryRebuild({ path: { bot_id: botId }, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [memoryKeys.botStatus(teamId, botId)],
})
