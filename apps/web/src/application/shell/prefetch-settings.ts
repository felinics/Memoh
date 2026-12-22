import type { QueryClient } from '@tanstack/react-query'
import {
  botKeys,
  canUseBotList,
  dataPlaneTeamHeaders,
  hasWorkspaceScope,
  integrationKeys,
  prefetchProvidersWorkspace,
  sdkClient,
  type AppCategory,
  type BotsBot,
  type BotsListResult,
} from '@/data'
import { activeEdition } from '@/editions'
import { canManageBotPermissions } from '@/modules/bots/shared/permissions'
import {
  browsableCategories,
  SECTION_PREVIEW_LIMIT,
} from '@/pages/settings/supermarket/category-sections'
import { afterUsageDay, recentUsageDays } from '@/shared/format/usage-dates'

const SETTINGS_PREFETCH_STALE_MS = 30_000
const CATALOG_PREFETCH_STALE_MS = 5 * 60_000
const DEFAULT_USAGE_RECORDS_LIMIT = 20
const MAX_PREFETCHED_SUPERMARKET_CATEGORIES = 6

export interface PrefetchSettingsOptions {
  readonly supportsPlatformAccount?: boolean
}

function resolveTargetBotId(
  queryClient: QueryClient,
  teamId: string,
  activeBotId?: string | null,
): string {
  const bots = queryClient.getQueryState<BotsListResult>(botKeys.list(teamId))
  if (bots?.status !== 'success' || !canUseBotList(bots)) return ''
  const items =
    bots.data?.items?.filter((bot) => {
      const botId = bot.id?.trim() ?? ''
      const detail = botId
        ? queryClient.getQueryData<BotsBot>(botKeys.detail(teamId, botId))
        : undefined
      return canManageBotPermissions(detail?.current_user_permissions ?? bot.current_user_permissions)
    }) ?? []
  const trimmed = activeBotId?.trim() ?? ''
  if (trimmed && items.some((bot) => bot.id === trimmed)) {
    return trimmed
  }
  return items[0]?.id ?? ''
}

async function prefetchSupermarketCatalog(queryClient: QueryClient, teamId: string): Promise<void> {
  if (!hasWorkspaceScope(teamId)) return
  const headers = dataPlaneTeamHeaders(teamId)

  void queryClient.prefetchQuery({
    queryKey: integrationKeys.supermarketRegistries(teamId),
    queryFn: async ({ signal }) =>
      (
        await sdkClient.get({
          url: '/supermarket/registries',
          headers,
          signal,
          throwOnError: true,
        })
      ).data,
    staleTime: CATALOG_PREFETCH_STALE_MS,
  })

  try {
    const categoriesResult = await queryClient.ensureQueryData<{ data?: AppCategory[] }>({
      queryKey: integrationKeys.supermarketCategories(teamId),
      queryFn: async ({ signal }) =>
        (
          await sdkClient.get({
            url: '/supermarket/categories',
            headers,
            signal,
            throwOnError: true,
          })
        ).data as { data?: AppCategory[] },
      staleTime: CATALOG_PREFETCH_STALE_MS,
    })

    const categories = browsableCategories(categoriesResult?.data ?? []).slice(
      0,
      MAX_PREFETCHED_SUPERMARKET_CATEGORIES,
    )
    for (const category of categories) {
      const query = {
        category: category.id,
        page: 1,
        limit: SECTION_PREVIEW_LIMIT,
        sort: 'relevance' as const,
      }
      void queryClient.prefetchQuery({
        queryKey: integrationKeys.supermarketApps(teamId, query),
        queryFn: async ({ signal }) =>
          (
            await sdkClient.get({
              url: '/supermarket/apps',
              query,
              headers,
              signal,
              throwOnError: true,
            })
          ).data,
        staleTime: CATALOG_PREFETCH_STALE_MS,
      })
    }
  } catch {
    // Non-blocking warm-up; Supermarket page handles error UI when opened.
  }
}

function prefetchBotTokenUsage(
  queryClient: QueryClient,
  teamId: string,
  activeBotId?: string | null,
): void {
  if (!hasWorkspaceScope(teamId)) return
  const botId = resolveTargetBotId(queryClient, teamId, activeBotId)
  if (!botId) return

  const headers = dataPlaneTeamHeaders(teamId)
  const { start: from, end } = recentUsageDays(7)
  const to = afterUsageDay(end)

  const summaryQuery = {
    from,
    to,
    model_id: undefined,
    session_type: undefined,
  }
  void queryClient.prefetchQuery({
    queryKey: botKeys.tokenUsage(teamId, botId, summaryQuery),
    queryFn: async ({ signal }) =>
      (
        await sdkClient.get({
          url: '/bots/{bot_id}/token-usage',
          path: { bot_id: botId },
          query: { from, to },
          headers,
          signal,
          throwOnError: true,
        })
      ).data,
    staleTime: SETTINGS_PREFETCH_STALE_MS,
  })

  const recordsQuery = {
    from,
    to,
    model_id: undefined,
    session_type: undefined,
    limit: DEFAULT_USAGE_RECORDS_LIMIT,
    offset: 0,
  }
  void queryClient.prefetchQuery({
    queryKey: botKeys.tokenUsageRecords(teamId, botId, recordsQuery),
    queryFn: async ({ signal }) =>
      (
        await sdkClient.get({
          url: '/bots/{bot_id}/token-usage/records',
          path: { bot_id: botId },
          query: { from, to, limit: DEFAULT_USAGE_RECORDS_LIMIT, offset: 0 },
          headers,
          signal,
          throwOnError: true,
        })
      ).data,
    staleTime: SETTINGS_PREFETCH_STALE_MS,
  })
}

/**
 * Warms React Query caches across Token Usage, Providers, and Supermarket
 * so opening the User Menu or Settings overlay renders with zero loading spinner.
 */
export function prefetchSettingsWorkspace(
  queryClient: QueryClient,
  teamId: string,
  activeBotId?: string | null,
  options: PrefetchSettingsOptions = {},
): void {
  activeEdition.preloadSettingsChunks?.()
  prefetchProvidersWorkspace(queryClient, teamId)
  void prefetchSupermarketCatalog(queryClient, teamId)
  prefetchBotTokenUsage(queryClient, teamId, activeBotId)

  if (options.supportsPlatformAccount !== false && teamId) {
    activeEdition.prefetchSettings?.(queryClient, teamId, SETTINGS_PREFETCH_STALE_MS)
  }
}

/**
 * Refreshes stale User Menu account/quota/subscription/team queries in the background when the
 * menu opens without clearing existing cached values.
 */
export function refreshUserMenuWorkspace(
  queryClient: QueryClient,
  teamId: string,
  options: PrefetchSettingsOptions = {},
): void {
  activeEdition.preloadSettingsChunks?.()
  if (options.supportsPlatformAccount === false) return
  activeEdition.refreshMenu?.(queryClient, teamId)
}
