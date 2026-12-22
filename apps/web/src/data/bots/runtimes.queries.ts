import { useQuery } from '@tanstack/react-query'
import {
  deleteBotsByBotIdUserAccessByGrantId,
  deleteBotsByBotIdWorkspaceTargetsByTargetId,
  deleteUsersMeRuntimesById,
  getBotsByBotIdUserAccess,
  getBotsByBotIdUserAccessCandidates,
  getBotsUserAccessCandidates,
  getUsersMeComputerAccess,
  getUsersMeRuntimes,
  postBotsByBotIdUserAccess,
  postUsersMeRuntimes,
  putBotsByBotIdUserAccessByGrantId,
  putBotsByBotIdWorkspaceTargetsRemotesByRuntimeId,
  type GetBotsByBotIdUserAccessCandidatesData,
  type GetBotsUserAccessCandidatesData,
  type PostBotsByBotIdUserAccessData,
  type PostUsersMeRuntimesData,
  type UserruntimeRuntime,
  type PutBotsByBotIdUserAccessByGrantIdData,
} from '@memohai/sdk'
import { dataPlaneTeamHeaders, hasWorkspaceScope, useCurrentTeamId } from '../transport/client'
import { QUERY_KEY_HEADS } from '../sync/query-keys'
import { createScopedMutation } from '../sync/scoped-mutation'
import { integrationKeys } from '../integrations/integrations.queries'

export type RemoteRuntimeRecord = UserruntimeRuntime

export const runtimeKeys = {
  all: [QUERY_KEY_HEADS.remoteRuntimes] as const,
  list: (teamId: string) => [QUERY_KEY_HEADS.remoteRuntimes, teamId] as const,
  computerAccess: (teamId: string) => [QUERY_KEY_HEADS.computerAccessGrants, teamId] as const,
  botUserAccess: (teamId: string, botId: string) =>
    [QUERY_KEY_HEADS.bots, 'user-access', teamId, botId] as const,
  botUserAccessCandidates: (
    teamId: string,
    botId: string,
    query?: GetBotsByBotIdUserAccessCandidatesData['query'],
  ) => [QUERY_KEY_HEADS.bots, 'user-access', 'candidates', teamId, botId, query ?? null] as const,
  allUserAccessCandidates: (
    teamId: string,
    query?: GetBotsUserAccessCandidatesData['query'],
  ) => [QUERY_KEY_HEADS.bots, 'user-access', 'candidates-all', teamId, query ?? null] as const,
}

export function useRemoteRuntimesQuery(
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
    queryKey: runtimeKeys.list(teamId),
    queryFn: async ({ signal }) => {
      const { data } = await getUsersMeRuntimes({ headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })
      if (!Array.isArray(data) || data.some(item => typeof item?.id !== 'string' || !item.id.trim()
        || (item.name != null && typeof item.name !== 'string')
        || (item.hostname != null && typeof item.hostname !== 'string'))) {
        throw new Error('Invalid computer list')
      }
      return data
    },
    enabled: (options.enabled ?? true) && hasWorkspaceScope(teamId),
    refetchInterval: options.refetchInterval,
    refetchIntervalInBackground: options.refetchIntervalInBackground,
  })
}

export function useComputerAccessQuery(options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: runtimeKeys.computerAccess(teamId),
    queryFn: async ({ signal }) => {
      const { data } = await getUsersMeComputerAccess({ headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })
      if (!Array.isArray(data?.grants) || data.grants.some(grant =>
        [grant?.target_id, grant?.runtime_id, grant?.bot_id].some(id => typeof id !== 'string' || !id.trim()))) {
        throw new Error('Invalid computer access list')
      }
      return data
    },
    enabled: (options.enabled ?? true) && hasWorkspaceScope(teamId),
  })
}

export async function fetchBotGrants(botId: string, teamId: string, signal: AbortSignal) {
  return (await getBotsByBotIdUserAccess({ path: { bot_id: botId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data
}

export function useBotUserAccessQuery(botId: string, options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: runtimeKeys.botUserAccess(teamId, botId),
    queryFn: ({ signal }) => fetchBotGrants(botId, teamId, signal),
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export function useBotUserAccessCandidatesQuery(
  botId: string,
  query?: GetBotsByBotIdUserAccessCandidatesData['query'],
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: runtimeKeys.botUserAccessCandidates(teamId, botId, query),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdUserAccessCandidates({
        path: { bot_id: botId },
        query,
        headers: dataPlaneTeamHeaders(teamId),
        signal,
        throwOnError: true,
      })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export function useAllBotUserAccessCandidatesQuery(
  query?: GetBotsUserAccessCandidatesData['query'],
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: runtimeKeys.allUserAccessCandidates(teamId, query),
    queryFn: async ({ signal }) =>
      (await getBotsUserAccessCandidates({
        query,
        headers: dataPlaneTeamHeaders(teamId),
        signal,
        throwOnError: true,
      })).data,
    enabled: (options.enabled ?? true) && hasWorkspaceScope(teamId),
  })
}

export const useGrantComputerAccessMutation = createScopedMutation<
  unknown,
  { botId: string; runtimeId: string; teamId?: string }
>({
  networkMode: 'always',
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, runtimeId }, ctx) =>
    (await putBotsByBotIdWorkspaceTargetsRemotesByRuntimeId({
      path: { bot_id: botId, runtime_id: runtimeId },
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
  invalidateKeys: (teamId, _data, { botId }) => [
    runtimeKeys.computerAccess(teamId),
    [QUERY_KEY_HEADS.botWorkspaceTargets, teamId, botId] as const,
  ],
})

export const useRevokeComputerAccessMutation = createScopedMutation<
  unknown,
  { botId: string; targetId: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  networkMode: 'always',
  mutationFn: async ({ botId, targetId }, ctx) =>
    (await deleteBotsByBotIdWorkspaceTargetsByTargetId({
      path: { bot_id: botId, target_id: targetId },
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
  invalidateKeys: (teamId, _data, { botId }) => [
    runtimeKeys.computerAccess(teamId),
    [QUERY_KEY_HEADS.botWorkspaceTargets, teamId, botId] as const,
  ],
})

export const useCreateRemoteRuntimeMutation = createScopedMutation<
  RemoteRuntimeRecord,
  { body: PostUsersMeRuntimesData['body']; teamId?: string }
>({
  networkMode: 'always',
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ body }, ctx) =>
    (await postUsersMeRuntimes({ body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId) => [runtimeKeys.list(teamId)],
})

export const useDeleteRemoteRuntimeMutation = createScopedMutation<
  unknown,
  { id: string; teamId?: string; onlyIfOffline?: boolean }
>({
  networkMode: 'always',
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ id, onlyIfOffline }, ctx) => {
    const headers = ctx.dataPlaneHeaders
    if (onlyIfOffline) {
      // Cleanup of a provisional credential requires a fresh, explicit offline
      // result. A cache hit, a missing row or a failed poll is not confirmation.
      const { data } = await getUsersMeRuntimes({ headers, throwOnError: true })
      if (data.find((runtime) => runtime.id === id)?.online !== false) return
    }
    return (await deleteUsersMeRuntimesById({ path: { id }, headers, throwOnError: true })).data
  },
  invalidateKeys: (teamId) => [
    runtimeKeys.list(teamId),
    runtimeKeys.computerAccess(teamId),
    [QUERY_KEY_HEADS.botWorkspaceTargets, teamId] as const,
  ],
})

export const useGrantBotUserAccessMutation = createScopedMutation<
  unknown,
  { botId: string; body: PostBotsByBotIdUserAccessData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    (await postBotsByBotIdUserAccess({ path: { bot_id: botId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [
    runtimeKeys.botUserAccess(teamId, botId),
    integrationKeys.channelManagers(teamId, botId),
    runtimeKeys.computerAccess(teamId),
  ],
})

export const useUpdateBotUserAccessMutation = createScopedMutation<
  unknown,
  { botId: string; grantId: string; body: PutBotsByBotIdUserAccessByGrantIdData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, grantId, body }, ctx) =>
    (await putBotsByBotIdUserAccessByGrantId({
      path: { bot_id: botId, grant_id: grantId },
      body,
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
  invalidateKeys: (teamId, _data, { botId }) => [
    runtimeKeys.botUserAccess(teamId, botId),
    integrationKeys.channelManagers(teamId, botId),
    runtimeKeys.computerAccess(teamId),
  ],
})

export const useRevokeBotUserAccessMutation = createScopedMutation<
  unknown,
  { botId: string; grantId: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, grantId }, ctx) =>
    (await deleteBotsByBotIdUserAccessByGrantId({
      path: { bot_id: botId, grant_id: grantId },
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
  invalidateKeys: (teamId, _data, { botId }) => [
    runtimeKeys.botUserAccess(teamId, botId),
    integrationKeys.channelManagers(teamId, botId),
    runtimeKeys.computerAccess(teamId),
  ],
})
