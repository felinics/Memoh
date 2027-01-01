import { useQuery } from '@tanstack/react-query'
import {
  type BotsBot,
  type GetBotsByBotIdCompactionLogsData,
  type GetBotsByBotIdTokenUsageData,
  type GetBotsByBotIdTokenUsageRecordsData,
  type GetBotsResponse,
} from '@memohai/sdk'
import { hasWorkspaceScope, useCurrentTeamId } from '../transport/client'
import { apiErrorStatus } from '../transport/errors'
import { QUERY_KEY_HEADS } from '../sync/query-keys'

export type BotsListResult = GetBotsResponse

export const botKeys = {
  all: [QUERY_KEY_HEADS.bots] as const,
  list: (teamId: string) => [...botKeys.all, 'list', teamId] as const,
  detail: (teamId: string, botId: string) => [...botKeys.all, 'detail', teamId, botId] as const,
  nameAvailability: (teamId: string, name: string, excludeBotId = '') =>
    [...botKeys.all, 'name-availability', teamId, name, excludeBotId] as const,
  checks: (teamId: string, botId: string) => [...botKeys.all, 'checks', teamId, botId] as const,
  settings: (teamId: string, botId: string) =>
    [...botKeys.all, 'settings', teamId, botId] as const,
  tokenUsage: (teamId: string, botId: string, query?: GetBotsByBotIdTokenUsageData['query']) =>
    [...botKeys.all, 'token-usage', teamId, botId, query ?? null] as const,
  tokenUsageRecords: (
    teamId: string,
    botId: string,
    query?: GetBotsByBotIdTokenUsageRecordsData['query'],
  ) => [...botKeys.all, 'token-usage-records', teamId, botId, query ?? null] as const,
  compactionLogs: (
    teamId: string,
    botId: string,
    query?: GetBotsByBotIdCompactionLogsData['query'],
  ) => [...botKeys.all, 'compaction-logs', teamId, botId, query ?? null] as const,
  backupSummary: (teamId: string, botId: string) =>
    [...botKeys.all, 'backup-summary', teamId, botId] as const,
}

const defaultAssistant: BotsBot = {
  id: 'default', name: 'default', display_name: 'Memoh', is_active: true, current_user_permissions: [],
}

export async function fetchBots(signal?: AbortSignal, _teamId?: string): Promise<BotsListResult> {
  signal?.throwIfAborted()
  return { items: [defaultAssistant] }
}

// Disk snapshots restore with updatedAt=0. They can label navigation, but
// cannot establish access for a new connection or a privileged request.
export function canUseBotList(query: { dataUpdatedAt: number; error: unknown }): boolean {
  const status = apiErrorStatus(query.error)
  return query.dataUpdatedAt > 0 && status !== 401 && status !== 403 && status !== 404
}

export function useBotsQuery(
  options: { enabled?: boolean; teamId?: string; verifyOnOpen?: boolean; verifyOnFocus?: boolean; trackLifecycle?: boolean } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: botKeys.list(teamId),
    queryFn: ({ signal }) => fetchBots(signal, teamId),
    // The server finishes both transitions asynchronously. Only the shell
    // needs a timer. All other consumers observe the same team list.
    refetchInterval: (query) => {
      if (!options.trackLifecycle || !canUseBotList(query.state)) return false
      if (!query.state.data?.items?.some((bot) => bot.status === 'deleting' || bot.status === 'creating')) return false
      return query.state.error ? 15_000 : 2_000
    },
    ...(options.verifyOnFocus ? { refetchOnWindowFocus: 'always' as const } : {}),
    // When a runtime check enables an already mounted observer, only a
    // stale list triggers a new read. A mount-only refetch misses this case.
    ...(options.verifyOnOpen ? { staleTime: 0 } : {}),
    enabled: (options.enabled ?? true) && hasWorkspaceScope(teamId),
  })
}
