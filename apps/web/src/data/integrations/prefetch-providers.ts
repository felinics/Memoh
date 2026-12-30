import type { QueryClient } from '@tanstack/react-query'
import { getModels, getProviders, getProviderTemplates, getSupermarketCategories } from '@memohai/sdk'
import { dataPlaneTeamHeaders, hasWorkspaceScope } from '../transport/client'
import {
  fetchCapabilityQueries,
  searchCapabilityQueries,
  speechCapabilityQueries,
  transcriptionCapabilityQueries,
  videoCapabilityQueries,
} from './capabilities.queries'
import { integrationKeys } from './integrations.queries'
import { providerList } from './provider-list'
import { modelKeys, providerKeys } from './providers.queries'

const PROVIDER_PREFETCH_STALE_MS = 60_000
const TEMPLATE_PREFETCH_STALE_MS = 5 * 60_000

/**
 * Warms React Query caches for all four Providers tabs (Models, Web Search, Voice, Video)
 * so opening Settings or switching provider scopes renders immediately without a blank flash.
 */
export function prefetchProvidersWorkspace(queryClient: QueryClient, teamId: string): void {
  if (!hasWorkspaceScope(teamId)) return
  const headers = dataPlaneTeamHeaders(teamId)

  void queryClient.prefetchQuery({
    queryKey: providerKeys.list(teamId),
    queryFn: async ({ signal }) =>
      providerList((await getProviders({ headers, signal, throwOnError: true })).data),
    staleTime: PROVIDER_PREFETCH_STALE_MS,
  })

  void queryClient.prefetchQuery({
    queryKey: modelKeys.list(teamId),
    queryFn: async ({ signal }) =>
      providerList((await getModels({ headers, signal, throwOnError: true })).data),
    staleTime: PROVIDER_PREFETCH_STALE_MS,
  })

  for (const domain of ['speech', 'transcription', 'video'] as const) {
    void queryClient.prefetchQuery({
      queryKey: providerKeys.templates(teamId, domain),
      queryFn: async ({ signal }) =>
        providerList((await getProviderTemplates({ query: { domain }, headers, signal, throwOnError: true })).data),
      staleTime: TEMPLATE_PREFETCH_STALE_MS,
    })
  }

  searchCapabilityQueries.prefetchList(queryClient, teamId)
  searchCapabilityQueries.prefetchMeta(queryClient, teamId)
  fetchCapabilityQueries.prefetchList(queryClient, teamId)
  fetchCapabilityQueries.prefetchMeta(queryClient, teamId)
  speechCapabilityQueries.prefetchList(queryClient, teamId)
  transcriptionCapabilityQueries.prefetchList(queryClient, teamId)
  videoCapabilityQueries.prefetchList(queryClient, teamId)

  void queryClient.prefetchQuery({
    queryKey: integrationKeys.supermarketCategories(teamId),
    queryFn: async ({ signal }) =>
      (await getSupermarketCategories({ headers, signal, throwOnError: true })).data,
    staleTime: TEMPLATE_PREFETCH_STALE_MS,
  })
}
