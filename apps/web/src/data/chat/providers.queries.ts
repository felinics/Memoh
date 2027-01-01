import type { LlmProvider } from '@memoh/api-sdk'
import { providerClient } from '../v2'
import { useCurrentUserQuery } from '../account/auth.queries'
import { chatCatalogOptions } from './chatCatalog'
import { createProvider, editCatalog, getCatalog, modelIdentity, modelRecord, probe, providerRecord, refreshCatalog, updateProvider } from './provider-api'
import { useQuery } from '@tanstack/react-query'
import type { ModelInput, ProviderInput, ProviderUpdate } from './provider-api'
import { hasWorkspaceScope, useCurrentTeamId } from '../transport/client'
import { QUERY_KEY_HEADS } from '../sync/query-keys'
import { createProviderMutation } from '../integrations/provider-mutation'

const providerModelsKey = (teamId: string, id: string) =>
  [QUERY_KEY_HEADS.providers, 'models', teamId, id] as const

function catalogKeys(teamId: string, providerId?: string) {
  return [
    ['v2', teamId, 'chatProviders'],
    providerId ? providerModelsKey(teamId, providerId) : [QUERY_KEY_HEADS.providers, 'models', teamId],
  ]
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

export function useProviderModelsQuery(id: string, options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: providerModelsKey(teamId, id),
    queryFn: async ({ signal }) => {
      const { models, layered } = await getCatalog(teamId, id, signal)
      return { models: models.map(model => modelRecord(id, model)), layered }
    },
    enabled: (options.enabled ?? true) && Boolean(id) && hasWorkspaceScope(teamId),
  })
}

export function useModelsQuery(options: { enabled?: boolean; teamId?: string; verifyOnOpen?: boolean } = {}) {
  return useProviderDirectory(options, providers => providers.flatMap(provider => provider.models.map(model => modelRecord(provider.id, model))))
}

export const useCreateProviderMutation = createProviderMutation<
  ReturnType<typeof providerRecord>,
  { body: ProviderInput; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ body }, ctx) =>
    createProvider(ctx.capturedTeamId, body),
  invalidateKeys: teamId => [['v2', teamId, 'chatProviders']],
})

export const useUpdateProviderMutation = createProviderMutation<
  ReturnType<typeof providerRecord>,
  { id: string; body: ProviderUpdate; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ id, body }, ctx) =>
    updateProvider(ctx.capturedTeamId, id, body),
  invalidateKeys: teamId => [['v2', teamId, 'chatProviders']],
})

export const useDeleteProviderMutation = createProviderMutation<unknown, { id: string; teamId?: string }>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ id }, ctx) =>
    providerClient.deleteProvider({ providerId: id }, { headers: { 'X-Memoh-Tenant-ID': ctx.capturedTeamId } }),
  invalidateKeys: (teamId, _data, { id }) => catalogKeys(teamId, id),
})

type ProviderProbeResult = Awaited<ReturnType<typeof probe>>

export const useTestProviderMutation = createProviderMutation<ProviderProbeResult, { id: string; teamId?: string }>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ id }, ctx) =>
    probe(ctx.capturedTeamId, id),
})

export { CatalogRefreshStatus } from '@memoh/api-sdk'
export type CatalogRefreshResult = Awaited<ReturnType<typeof refreshCatalog>>

export const useSyncProviderMutation = createProviderMutation<CatalogRefreshResult, { id: string; teamId?: string }>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ id }, ctx) =>
    refreshCatalog(ctx.capturedTeamId, id),
  invalidateKeys: (teamId, _data, { id }) => catalogKeys(teamId, id),
})

export const useCreateModelMutation = createProviderMutation<
  unknown,
  { body: ModelInput; providerId: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: ({ body, providerId }, ctx) =>
    editCatalog(ctx.capturedTeamId, providerId, undefined, body),
  invalidateKeys: (teamId, _data, { providerId }) => catalogKeys(teamId, providerId),
})

export const useUpdateModelMutation = createProviderMutation<unknown, { id: string; body: ModelInput; providerId?: string; teamId?: string }>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: ({ id, body }, ctx) =>
    editCatalog(ctx.capturedTeamId, ...modelIdentity(id), body),
  invalidateKeys: (teamId, _data, { providerId }) => catalogKeys(teamId, providerId),
})

export const useDeleteModelMutation = createProviderMutation<unknown, { id: string; providerId?: string; teamId?: string }>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: ({ id }, ctx) =>
    editCatalog(ctx.capturedTeamId, ...modelIdentity(id)),
  invalidateKeys: (teamId, _data, { providerId }) => catalogKeys(teamId, providerId),
})

export const useTestModelMutation = createProviderMutation<ProviderProbeResult, { id: string; teamId?: string }>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ id }, ctx) =>
    probe(ctx.capturedTeamId, ...modelIdentity(id)),
})
