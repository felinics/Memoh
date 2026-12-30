import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  deleteBotsByBotIdSettings,
  deleteBotsById,
  getBots,
  getBotsByBotIdCompactionLogs,
  getBotsByBotIdSettings,
  getBotsByBotIdTokenUsage,
  getBotsByBotIdTokenUsageRecords,
  getBotsById,
  getBotsByIdChecks,
  getBotsNameAvailability,
  postBotsByBotIdSettings,
  putBotsByBotIdSettings,
  putBotsById,
  type BotsBot,
  type DeleteBotsByBotIdSettingsData,
  type GetBotsByBotIdCompactionLogsData,
  type GetBotsByBotIdSettingsData,
  type GetBotsByBotIdTokenUsageData,
  type GetBotsByBotIdTokenUsageRecordsData,
  type GetBotsByIdResponse,
  type GetBotsNameAvailabilityData,
  type GetBotsResponse,
  type HandlersCreateContainerResponse,
  type PostBotsByBotIdSettingsData,
  type PostBotsData,
  type PutBotsByBotIdSettingsData,
  type PutBotsByBotIdSettingsResponse,
  type PutBotsByIdData,
  type PutBotsByIdResponse,
} from '@memohai/sdk'
import { currentWorkspaceSessionKey, verifyWorkspaceActor } from '../account/workspace-session'
import { reconcileStarterPrompts } from '../chat/starter-prompts.queries'
import { dataPlaneTeamHeaders, hasWorkspaceScope, sdkClient, useCurrentTeamId } from '../transport/client'
import { apiErrorCorrelation, apiErrorStatus, PlatformApiError, resolveApiErrorMessage, type ErrorCorrelation } from '../transport/errors'
import { removeBotFromPreferences } from '../preferences/hooks'
import { QUERY_KEY_HEADS } from '../sync/query-keys'
import { createScopedMutation } from '../sync/scoped-mutation'
import { openJsonSseStream, type SSEErrorEvent } from '../transport/sse'
import {
  containerLayerProgressPercent,
  isContainerCreateStreamEvent,
  type ContainerCreateLayerStatus,
} from './container.queries'
import { notifyWorkspaceResourcesChanged } from '../edition-extensions'

export type BotsListResult = GetBotsResponse
export type BotDetailResult = GetBotsByIdResponse

export interface BotCreateSseEvent {
  type: string
  [key: string]: unknown
}

export type BotCreateStreamEvent =
  | { type: 'bot_created'; bot: BotsBot }
  | { type: 'pulling'; image: string }
  | { type: 'pull_progress'; layers: ContainerCreateLayerStatus[] }
  | { type: 'pull_skipped'; image: string; message?: string }
  | { type: 'pull_delegated'; image: string; message?: string }
  | { type: 'creating' }
  | { type: 'restoring' }
  | { type: 'complete'; container: HandlersCreateContainerResponse }
  | { type: 'ready'; bot: BotsBot }
  | SSEErrorEvent

export interface BotCreateProgress {
  phase: 'preserving' | 'pulling' | 'creating' | 'restoring' | 'complete' | 'error'
  layers?: ContainerCreateLayerStatus[]
  image?: string
  error?: string
}

export interface BotCreateProgressState {
  bot?: BotsBot
  progress?: BotCreateProgress
  setupError?: string
  errorDetails?: ErrorCorrelation
  errorCode?: string
}

export function botCreateProgressPercent(progress: BotCreateProgress | null | undefined): number {
  return containerLayerProgressPercent(progress?.layers)
}

export function reduceBotCreateProgressEvent(
  state: BotCreateProgressState,
  event: BotCreateStreamEvent,
): BotCreateProgressState {
  switch (event.type) {
    case 'bot_created':
      return { ...state, bot: event.bot }
    case 'pulling':
      return { ...state, progress: { phase: 'pulling', image: event.image } }
    case 'pull_progress':
      return {
        ...state,
        progress: {
          phase: 'pulling',
          image: state.progress?.image,
          layers: event.layers,
        },
      }
    case 'pull_skipped':
    case 'pull_delegated':
      return {
        ...state,
        progress: event.image === 'local'
          ? { phase: 'creating' }
          : { phase: 'pulling', image: event.image },
      }
    case 'creating':
      return { ...state, progress: { phase: 'creating' } }
    case 'restoring':
      return { ...state, progress: { phase: 'restoring' } }
    case 'complete':
      return { ...state, progress: { phase: 'complete' } }
    case 'ready':
      return { ...state, bot: event.bot }
    case 'error': {
      const message = resolveApiErrorMessage(event, event.message)
      return {
        ...state,
        setupError: message,
        errorDetails: apiErrorCorrelation(event),
        errorCode: event.code,
        progress: { phase: 'error', error: message },
      }
    }
  }
}

export function asBotCreateEvent(event: BotCreateSseEvent): BotCreateStreamEvent | null {
  if (event.type === 'bot_created' || event.type === 'ready') {
    const bot = event.bot as BotsBot | undefined
    if (typeof bot?.id === 'string' && /^[\w-]+$/.test(bot.id)) return { type: event.type, bot }
  }
  return isContainerCreateStreamEvent(event) ? event : null
}

function isBotCreateSseEvent(value: unknown): value is BotCreateSseEvent {
  return Boolean(value && typeof value === 'object' && typeof (value as Record<string, unknown>).type === 'string')
}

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

export async function fetchBots(signal?: AbortSignal, teamId?: string): Promise<BotsListResult> {
  const { data } = await getBots({
    headers: dataPlaneTeamHeaders(teamId),
    signal,
    throwOnError: true,
  })
  // Only a successful, explicit empty list means there is no Bot to resume.
  const items = data?.items
  if (!Array.isArray(items) || items.some((bot) => typeof bot?.id !== 'string' || !bot.id.trim())
    || new Set(items.map((bot) => bot.id)).size !== items.length) {
    throw new PlatformApiError(502, 'Invalid bot list')
  }
  if (!signal?.aborted) reconcileStarterPrompts(items, teamId)
  return data
}

export async function fetchBot(
  botId: string,
  signal?: AbortSignal,
  teamId?: string,
): Promise<BotDetailResult> {
  const { data } = await getBotsById({
    path: { id: botId },
    headers: dataPlaneTeamHeaders(teamId),
    signal,
    throwOnError: true,
  })
  return data
}

export async function openBotCreateStream(
  body: PostBotsData['body'],
  options: { requestKey: string; signal?: AbortSignal; teamId?: string },
) {
  return openJsonSseStream<BotCreateSseEvent>({
    signal: options.signal,
    invalidEventMessage: 'Invalid bot creation stream event',
    failureMessage: 'Bot creation stream failed',
    isEvent: isBotCreateSseEvent,
    open: (request) =>
      sdkClient.sse.post<BotCreateSseEvent>({
        url: '/bots',
        body,
        headers: {
          'Idempotency-Key': options.requestKey,
          ...dataPlaneTeamHeaders(options.teamId),
          ...request.headers,
          'Content-Type': 'application/json',
        },
        signal: request.signal,
        fetch: request.fetch,
        onSseError: request.onSseError,
        responseValidator: request.responseValidator,
        sseMaxRetryAttempts: request.sseMaxRetryAttempts,
      }),
  })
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

export function useBotQuery(botId: string, options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: botKeys.detail(teamId, botId),
    queryFn: ({ signal }) => fetchBot(botId, signal, teamId),
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export async function fetchBotNameAvailability(
  query: GetBotsNameAvailabilityData['query'],
  options: { signal?: AbortSignal; teamId?: string } = {},
) {
  const { data } = await getBotsNameAvailability({
    query,
    headers: dataPlaneTeamHeaders(options.teamId),
    signal: options.signal,
    throwOnError: true,
  })
  return data
}

export function useBotNameAvailabilityQuery(
  query: GetBotsNameAvailabilityData['query'],
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  const name = query?.name ?? ''
  const excludeBotId = query?.exclude_bot_id ?? ''
  return useQuery({
    queryKey: botKeys.nameAvailability(teamId, name, excludeBotId),
    queryFn: ({ signal }) => fetchBotNameAvailability(query, { signal, teamId }),
    enabled: (options.enabled ?? true) && Boolean(name.trim()) && hasWorkspaceScope(teamId),
  })
}

export function useBotChecksQuery(botId: string, options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: botKeys.checks(teamId, botId),
    queryFn: async ({ signal }) =>
      (await getBotsByIdChecks({ path: { id: botId }, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export function useBotSettingsQuery(
  botId: string,
  query?: GetBotsByBotIdSettingsData['query'],
  options: { enabled?: boolean; teamId?: string; verifyOnOpen?: boolean } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    ...(options.verifyOnOpen ? { staleTime: 0 } : {}),
    queryKey: botKeys.settings(teamId, botId),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdSettings({ path: { bot_id: botId }, query, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export function useBotTokenUsageQuery(
  botId: string,
  query: GetBotsByBotIdTokenUsageData['query'],
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: botKeys.tokenUsage(teamId, botId, query),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdTokenUsage({ path: { bot_id: botId }, query, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export function useBotTokenUsageRecordsQuery(
  botId: string,
  query: GetBotsByBotIdTokenUsageRecordsData['query'],
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: botKeys.tokenUsageRecords(teamId, botId, query),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdTokenUsageRecords({ path: { bot_id: botId }, query, headers: dataPlaneTeamHeaders(teamId), signal, throwOnError: true })).data,
    placeholderData: (previous, prevQuery) => {
      if (
        prevQuery?.queryKey[2] !== teamId
        || prevQuery?.queryKey[3] !== botId
        || prevQuery.state.status !== 'success'
      ) {
        return undefined
      }
      const prevParams = prevQuery.queryKey[4] as GetBotsByBotIdTokenUsageRecordsData['query'] | null
      if (
        prevParams?.from !== query?.from
        || prevParams?.to !== query?.to
        || prevParams?.model_id !== query?.model_id
        || prevParams?.session_type !== query?.session_type
      ) {
        return undefined
      }
      return previous
    },
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export function useBotCompactionLogsQuery(
  botId: string,
  query?: GetBotsByBotIdCompactionLogsData['query'],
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
    queryKey: botKeys.compactionLogs(teamId, botId, query),
    queryFn: async ({ signal }) =>
      (await getBotsByBotIdCompactionLogs({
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

export const useUpdateBotMutation = createScopedMutation<
  PutBotsByIdResponse,
  { botId: string; body: PutBotsByIdData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    (await putBotsById({ path: { id: botId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  onCacheWrite: (queryClient, data, { botId }, ctx) => {
    if (!data || typeof data !== 'object') return
    queryClient.setQueryData<BotDetailResult>(
      botKeys.detail(ctx.capturedTeamId, botId),
      (prev) => (prev ? { ...prev, ...data } : data),
    )
    queryClient.setQueryData<BotsListResult>(
      botKeys.list(ctx.capturedTeamId),
      (prev) => {
        if (!prev?.items) return prev
        let changed = false
        const nextItems = prev.items.map((item) => {
          if (item.id !== botId) return item
          changed = true
          return { ...item, ...data }
        })
        return changed ? { ...prev, items: nextItems } : prev
      },
    )
  },
  invalidateKeys: (teamId, _data, { botId }) => [botKeys.list(teamId), botKeys.detail(teamId, botId)],
})

interface DeleteBotRequest {
  botId: string
  expectedName: string
  teamId: string
  scope: string
}

export function useDeleteBotMutation() {
  const client = useQueryClient()
  return useMutation({
    // Never replay a destructive confirmation on the next reconnect.
    networkMode: 'always',
    retry: false,
    mutationFn: async ({ botId, expectedName, teamId, scope }: DeleteBotRequest) => {
      if (!scope || scope !== currentWorkspaceSessionKey() || scope !== currentWorkspaceSessionKey(teamId)) {
        throw new PlatformApiError(403, 'Workspace identity changed')
      }
      const bot = await fetchBot(botId, AbortSignal.timeout(10_000), teamId)
      if (bot?.id !== botId || !expectedName || bot.name !== expectedName || bot.status === 'deleting') {
        throw new PlatformApiError(409, 'Bot changed before deletion')
      }
      const grants = bot.current_user_permissions
      if (grants?.length && !grants.includes('manage')) {
        throw new PlatformApiError(403, 'Bot management permission changed')
      }
      await verifyWorkspaceActor(scope, teamId)
      const { data, response } = await deleteBotsById({
        path: { id: botId }, headers: dataPlaneTeamHeaders(teamId), throwOnError: true,
      })
      if (response.status !== 202 || data?.id !== botId || data.status !== 'deleting') {
        throw new PlatformApiError(502, 'Invalid bot deletion receipt')
      }
    },
    onSuccess: (_data, { botId, teamId, scope }) => {
      if (scope !== currentWorkspaceSessionKey()) return
      // Acknowledgement makes this Bot ineligible for chat even if the next
      // list read fails. Keep the pending entry for lifecycle refresh.
      const key = botKeys.list(teamId)
      const list = client.getQueryState(key)
      if (list && canUseBotList(list)) {
        client.setQueryData<BotsListResult>(key, (prev) => prev?.items
          ? { ...prev, items: prev.items.map((bot) => bot.id === botId ? { ...bot, status: 'deleting' } : bot) }
          : prev, { updatedAt: list.dataUpdatedAt })
      }
      removeBotFromPreferences(botId, { teamId })
      notifyWorkspaceResourcesChanged(client, teamId)
    },
    onSettled: (_data, _error, { botId, teamId, scope }) => {
      if (!scope || scope !== currentWorkspaceSessionKey()) return
      void client.invalidateQueries({ queryKey: botKeys.list(teamId) })
      void client.invalidateQueries({ queryKey: botKeys.detail(teamId, botId) })
    },
  })
}

export const useUpsertBotSettingsMutation = createScopedMutation<
  PutBotsByBotIdSettingsResponse,
  { botId: string; body: PutBotsByBotIdSettingsData['body']; teamId?: string; scope?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body, scope }, ctx) => {
    if (scope) await verifyWorkspaceActor(scope, ctx.capturedTeamId)
    return (await putBotsByBotIdSettings({ path: { bot_id: botId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data
  },
  invalidateKeys: (teamId, _data, { botId }) => [botKeys.settings(teamId, botId)],
})

export const useCreateBotSettingsMutation = createScopedMutation<
  unknown,
  { botId: string; body: PostBotsByBotIdSettingsData['body']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, body }, ctx) =>
    (await postBotsByBotIdSettings({ path: { bot_id: botId }, body, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [botKeys.settings(teamId, botId)],
})

export const useDeleteBotSettingsMutation = createScopedMutation<
  unknown,
  { botId: string; query?: DeleteBotsByBotIdSettingsData['query']; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, query }, ctx) =>
    (await deleteBotsByBotIdSettings({ path: { bot_id: botId }, query, headers: ctx.dataPlaneHeaders, throwOnError: true })).data,
  invalidateKeys: (teamId, _data, { botId }) => [botKeys.settings(teamId, botId)],
})
