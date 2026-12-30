import { useQuery } from '@tanstack/react-query'
import {
  deleteAgentAuthorizationsById,
  deleteBotsByBotIdAgentsById,
  deleteBotsByBotIdAgentsByIdCredential,
  getAcpProfiles,
  getAgentAuthorizationsById,
  getBotsByBotIdAcpOptions,
  getBotsByBotIdAgents,
  getBotsByBotIdAgentsById,
  getBotsByBotIdAgentsByIdAccount,
  getBotsByBotIdAgentsByIdCredential,
  getBotsByBotIdAgentsByIdModels,
  getBotsByBotIdAgentsByIdQuota,
  getBotsByBotIdAgentsByIdRuntimeControls,
  patchBotsByBotIdAgentsById,
  postAgentAuthorizations,
  postBotsByBotIdAgents,
  postBotsByBotIdAgentsByIdCredentialClaim,
  postBotsByBotIdAgentsByIdLoginDeviceAuthorize,
  postBotsByBotIdAgentsByIdLoginDeviceCancel,
  postBotsByBotIdAgentsByIdLoginDeviceCode,
  postBotsByBotIdAgentsByIdLoginDevicePoll,
  putBotsByBotIdAgentsByIdCredential,
  type GetBotsByBotIdAcpOptionsData,
  type BotagentsBotAgent,
  type BotagentsListResponse,
  type PatchBotsByBotIdAgentsByIdData,
  type PostAgentAuthorizationsData,
  type PostBotsByBotIdAgentsByIdCredentialClaimData,
  type PostBotsByBotIdAgentsByIdLoginDeviceAuthorizeData,
  type PostBotsByBotIdAgentsByIdLoginDeviceCancelData,
  type PostBotsByBotIdAgentsByIdLoginDeviceCodeData,
  type PostBotsByBotIdAgentsByIdLoginDevicePollData,
  type PostBotsByBotIdAgentsData,
  type PutBotsByBotIdAgentsByIdCredentialData,
} from '@memohai/sdk'
import { dataPlaneTeamHeaders, hasWorkspaceScope, useCurrentTeamId } from '../transport/client'
import { getMessages } from '@/infra/i18n'
import { currentWorkspaceSessionKey, useWorkspaceSessionKey, verifyWorkspaceActor } from '../account/workspace-session'
import { UserFacingError } from '../transport/errors'
import { QUERY_KEY_HEADS } from '../sync/query-keys'
import { withBrowserWriteLock } from '../sync/browser-write-lock'
import { createScopedMutation } from '../sync/scoped-mutation'

export const agentKeys = {
  all: [QUERY_KEY_HEADS.agents] as const,
  list: (teamId: string, botId: string) => [QUERY_KEY_HEADS.agents, 'list', teamId, botId] as const,
  detail: (teamId: string, botId: string, agentId: string) =>
    [QUERY_KEY_HEADS.agents, 'detail', teamId, botId, agentId] as const,
  credential: (teamId: string, botId: string, agentId: string) =>
    [QUERY_KEY_HEADS.agents, 'credential', teamId, botId, agentId] as const,
  account: (teamId: string, botId: string, agentId: string) =>
    [QUERY_KEY_HEADS.agents, 'account', teamId, botId, agentId] as const,
  models: (teamId: string, botId: string, agentId: string) =>
    [QUERY_KEY_HEADS.agents, 'models', teamId, botId, agentId] as const,
  quota: (teamId: string, botId: string, agentId: string) =>
    [QUERY_KEY_HEADS.agents, 'quota', teamId, botId, agentId] as const,
  runtimeControls: (teamId: string, botId: string, agentId: string) =>
    [QUERY_KEY_HEADS.agents, 'runtime-controls', teamId, botId, agentId] as const,
  authorization: (teamId: string, authId: string) =>
    [QUERY_KEY_HEADS.agents, 'authorization', teamId, authId] as const,
  acpProfiles: (teamId: string) => [QUERY_KEY_HEADS.agents, 'acp-profiles', teamId] as const,
  acpOptions: (teamId: string, botId: string) =>
    [QUERY_KEY_HEADS.agents, 'acp-options', teamId, botId] as const,
}

export function useBotAgentsQuery(botId: string, options: { enabled?: boolean; teamId?: string; verifyOnOpen?: boolean } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    ...(options.verifyOnOpen ? { staleTime: 0 } : {}),
    queryKey: agentKeys.list(teamId, botId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdAgents({ path: { bot_id: botId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export function useBotAgentQuery(
  botId: string,
  agentId: string,
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: agentKeys.detail(teamId, botId, agentId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdAgentsById({ path: { bot_id: botId, id: agentId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && Boolean(agentId) && hasWorkspaceScope(teamId),
  })
}

export function useBotAgentCredentialQuery(
  botId: string,
  agentId: string,
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: agentKeys.credential(teamId, botId, agentId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdAgentsByIdCredential({ path: { bot_id: botId, id: agentId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && Boolean(agentId) && hasWorkspaceScope(teamId),
  })
}

export function useBotAgentAccountQuery(
  botId: string,
  agentId: string,
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: agentKeys.account(teamId, botId, agentId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdAgentsByIdAccount({ path: { bot_id: botId, id: agentId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && Boolean(agentId) && hasWorkspaceScope(teamId),
  })
}

export function useBotAgentModelsQuery(
  botId: string,
  agentId: string,
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: agentKeys.models(teamId, botId, agentId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdAgentsByIdModels({ path: { bot_id: botId, id: agentId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && Boolean(agentId) && hasWorkspaceScope(teamId),
  })
}

export function useBotAgentQuotaQuery(
  botId: string,
  agentId: string,
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: agentKeys.quota(teamId, botId, agentId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdAgentsByIdQuota({ path: { bot_id: botId, id: agentId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && Boolean(agentId) && hasWorkspaceScope(teamId),
  })
}

export function useBotAgentRuntimeControlsQuery(
  botId: string,
  agentId: string,
  options: { enabled?: boolean; teamId?: string; workdirId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: [...agentKeys.runtimeControls(teamId, botId, agentId), options.workdirId] as const,
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdAgentsByIdRuntimeControls({
        path: { bot_id: botId, id: agentId },
        query: { workdir_id: options.workdirId },
        headers: dataPlaneTeamHeaders(teamId),
        signal,
        throwOnError: true,
      })).data,
    // Command discovery can start a process and read a project configuration.
    retry: false,
    enabled: (options.enabled ?? true) && Boolean(botId) && Boolean(agentId) && hasWorkspaceScope(teamId),
  })
}

export function useAgentAuthorizationQuery(
  authId: string,
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: agentKeys.authorization(teamId, authId),
    queryFn: async ({ signal }) =>
      (await getAgentAuthorizationsById({ path: { id: authId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(authId) && hasWorkspaceScope(teamId),
  })
}

export function useAcpProfilesQuery(options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: agentKeys.acpProfiles(teamId),
    queryFn: async ({ signal }) =>
      (await getAcpProfiles({ headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && hasWorkspaceScope(teamId),
  })
}

export function useBotAcpOptionsQuery(
  botId: string,
  query: GetBotsByBotIdAcpOptionsData['query'],
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  const scope = useWorkspaceSessionKey()
  return useQuery({
    queryKey: [...agentKeys.acpOptions(teamId, botId), scope, query] as const,
    queryFn: async ({ signal }) => {
      // This GET may launch an options session in the selected project.
      await verifyWorkspaceActor(scope, teamId, signal)
      const timer = AbortSignal.timeout(45_000)
      const { data, response } = await getBotsByBotIdAcpOptions({
        path: { bot_id: botId }, query, headers: dataPlaneTeamHeaders(teamId),
        signal: typeof AbortSignal.any === 'function' ? AbortSignal.any([signal, timer]) : signal,
        throwOnError: true,
      })
      if (response.status !== 200 || currentWorkspaceSessionKey() !== scope
        || data?.state !== 'idle' || data.session_id || data.agent_id !== query.acp_agent_id
        || !data.runtime_id?.trim() || !data.acp_session_id?.trim()
        || (query.project_path && data.project_path !== query.project_path)
        || (query.model_id && data.models?.current_model_id !== query.model_id)) {
        throw new UserFacingError(getMessages().common_loadFailed())
      }
      return data
    },
    enabled: (options.enabled ?? true) && Boolean(scope && botId && query.acp_agent_id)
      && activeTeamId === teamId && hasWorkspaceScope(teamId),
    retry: false,
  })
}

export const useCreateBotAgentMutation = createScopedMutation<
  unknown,
  { botId: string; body: PostBotsByBotIdAgentsData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    (await postBotsByBotIdAgents({ path: { bot_id: botId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [agentKeys.list(teamId, botId)],
})

export const useUpdateBotAgentMutation = createScopedMutation<
  BotagentsBotAgent,
  { botId: string; agentId: string; body: PatchBotsByBotIdAgentsByIdData['body']; teamId?: string; scope: string }
>({
  gcTime: 0,
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, agentId, body, scope }, ctx) => {
    // A PATCH can include values read before another edit. Name, setup and
    // enablement must share one queue, including submissions from other tabs.
    const key = JSON.stringify(['memoh-agent', ctx.capturedTeamId, botId, agentId])
    return withBrowserWriteLock(key, async () => {
      const enabled = body?.enabled
      await verifyWorkspaceActor(scope, ctx.capturedTeamId)
      const { data, response } = await patchBotsByBotIdAgentsById({
        path: { bot_id: botId, id: agentId }, body,
        headers: ctx.dataPlaneHeaders, signal: AbortSignal.timeout(15_000), throwOnError: true,
      })
      if (response.status !== 200 || data?.id !== agentId || data.bot_id !== botId || !ctx.isCurrentTeam()
        || (enabled !== undefined && data.enabled !== enabled)
        || (body?.name !== undefined && data.name !== body.name)) {
        throw new UserFacingError(enabled !== undefined
          ? getMessages().bots_agent_enableUnconfirmed()
          : getMessages().common_saveFailed())
      }
      return data
    })
  },
  onCacheWrite: (client, data, { botId, agentId }, ctx) => {
    if (!ctx.isCurrentTeam()) return
    // The form releases only the submitted draft. Show the accepted value until the list refreshes.
    client.setQueryData<BotagentsListResponse>(agentKeys.list(ctx.capturedTeamId, botId), (list) =>
      list?.items ? { ...list, items: list.items.map((agent) => agent.id === agentId ? data : agent) } : list)
  },
  invalidateKeys: (teamId, _data, { botId, agentId }) => [
    agentKeys.list(teamId, botId),
    agentKeys.detail(teamId, botId, agentId),
  ],
})

export const useDeleteBotAgentMutation = createScopedMutation<
  unknown,
  { botId: string; agentId: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, agentId }, ctx) =>
    (await deleteBotsByBotIdAgentsById({ path: { bot_id: botId, id: agentId }, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId, agentId }) => [
    agentKeys.list(teamId, botId),
    agentKeys.detail(teamId, botId, agentId),
  ],
})

export const useUpdateBotAgentCredentialMutation = createScopedMutation<
  unknown,
  { botId: string; agentId: string; body: PutBotsByBotIdAgentsByIdCredentialData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, agentId, body }, ctx) =>
    (await putBotsByBotIdAgentsByIdCredential({ path: { bot_id: botId, id: agentId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId, agentId }) => [
    agentKeys.credential(teamId, botId, agentId),
    agentKeys.account(teamId, botId, agentId),
  ],
})

export const useDeleteBotAgentCredentialMutation = createScopedMutation<
  unknown,
  { botId: string; agentId: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, agentId }, ctx) =>
    (await deleteBotsByBotIdAgentsByIdCredential({ path: { bot_id: botId, id: agentId }, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId, agentId }) => [
    agentKeys.credential(teamId, botId, agentId),
    agentKeys.account(teamId, botId, agentId),
  ],
})

export const useClaimBotAgentCredentialMutation = createScopedMutation<
  unknown,
  { botId: string; agentId: string; body: PostBotsByBotIdAgentsByIdCredentialClaimData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, agentId, body }, ctx) =>
    (await postBotsByBotIdAgentsByIdCredentialClaim({ path: { bot_id: botId, id: agentId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId, agentId }) => [
    agentKeys.credential(teamId, botId, agentId),
    agentKeys.account(teamId, botId, agentId),
  ],
})

export const useAgentDeviceLoginCodeMutation = createScopedMutation<
  unknown,
  { botId: string; agentId: string; body: PostBotsByBotIdAgentsByIdLoginDeviceCodeData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, agentId, body }, ctx) =>
    (await postBotsByBotIdAgentsByIdLoginDeviceCode({ path: { bot_id: botId, id: agentId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
})

export const useAgentDeviceLoginAuthorizeMutation = createScopedMutation<
  unknown,
  { botId: string; agentId: string; body?: PostBotsByBotIdAgentsByIdLoginDeviceAuthorizeData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, agentId, body }, ctx) =>
    (await postBotsByBotIdAgentsByIdLoginDeviceAuthorize({ path: { bot_id: botId, id: agentId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
})

export const useAgentDeviceLoginPollMutation = createScopedMutation<
  unknown,
  { botId: string; agentId: string; body: PostBotsByBotIdAgentsByIdLoginDevicePollData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, agentId, body }, ctx) =>
    (await postBotsByBotIdAgentsByIdLoginDevicePoll({ path: { bot_id: botId, id: agentId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
})

export const useAgentDeviceLoginCancelMutation = createScopedMutation<
  unknown,
  { botId: string; agentId: string; body: PostBotsByBotIdAgentsByIdLoginDeviceCancelData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, agentId, body }, ctx) =>
    (await postBotsByBotIdAgentsByIdLoginDeviceCancel({ path: { bot_id: botId, id: agentId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
})

export const useCreateAgentAuthorizationMutation = createScopedMutation<
  unknown,
  { body: PostAgentAuthorizationsData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ body }, ctx) =>
    (await postAgentAuthorizations({ body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
})

export const useDeleteAgentAuthorizationMutation = createScopedMutation<
  unknown,
  { authId: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ authId }, ctx) =>
    (await deleteAgentAuthorizationsById({ path: { id: authId }, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { authId }) => [agentKeys.authorization(teamId, authId)],
})
