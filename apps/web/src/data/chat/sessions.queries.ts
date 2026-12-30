import { useEffect, useState } from 'react'
import { useQueries, useQuery } from '@tanstack/react-query'
import {
  deleteBotsByBotIdSessionsBySessionId,
  getBotsByBotIdSessions,
  getBotsByBotIdSessionsBySessionId,
  getBotsByBotIdSessionsBySessionIdStatus,
  getBotsByBotIdSessionsModelPreferenceSeed,
  patchBotsByBotIdSessionsBySessionId,
  postBotsByBotIdSessions,
  postBotsByBotIdSessionsBySessionIdFork,
  putBotsByBotIdSessionsBySessionIdMain,
  type GetBotsByBotIdSessionsBySessionIdResponse,
  type GetBotsByBotIdSessionsBySessionIdStatusResponse,
  type GetBotsByBotIdSessionsData,
  type GetBotsByBotIdSessionsModelPreferenceSeedResponse,
  type GetBotsByBotIdSessionsResponse,
  type PatchBotsByBotIdSessionsBySessionIdData,
  type PatchBotsByBotIdSessionsBySessionIdResponse,
  type PostBotsByBotIdSessionsBySessionIdForkResponse,
  type PostBotsByBotIdSessionsData,
  type PostBotsByBotIdSessionsResponse,
  type SessionSession,
} from '@memohai/sdk'
import { MAX_PINNED_SESSIONS, basenameOfPath, type PinnedSessionRef } from '@memohai/core/sidebar'
import { containerKeys, fetchBotWorkdirs } from '../bots/container.queries'
import {
  pruneMissingPinnedSessions,
  removeSessionFromPreferences,
} from '../preferences/hooks'
import {
  dataPlaneTeamHeaders,
  hasWorkspaceScope,
  useCurrentTeamId,
} from '../transport/client'
import { getMessages } from '@/infra/i18n'
import { currentWorkspaceSessionKey } from '../account/workspace-session'
import { apiErrorStatus, UserFacingError } from '../transport/errors'
import { QUERY_KEY_HEADS } from '../sync/query-keys'
import { createScopedMutation } from '../sync/scoped-mutation'
import { messageKeys } from './messages.queries'

export type SessionsListQuery = NonNullable<GetBotsByBotIdSessionsData['query']>
export type SessionsListResult = GetBotsByBotIdSessionsResponse
export type SessionDetailResult = GetBotsByBotIdSessionsBySessionIdResponse
export type SessionStatusResult = GetBotsByBotIdSessionsBySessionIdStatusResponse
export type ModelPreferenceSeedResult = GetBotsByBotIdSessionsModelPreferenceSeedResponse
export type CreateSessionBody = PostBotsByBotIdSessionsData['body']
export type CreateSessionResult = PostBotsByBotIdSessionsResponse
export type UpdateSessionBody = PatchBotsByBotIdSessionsBySessionIdData['body']
export type UpdateSessionResult = PatchBotsByBotIdSessionsBySessionIdResponse
export type ForkSessionApiResult = PostBotsByBotIdSessionsBySessionIdForkResponse
export type SessionRecord = SessionSession

export interface TeamSessionItem {
  readonly id: string
  readonly botId: string
  readonly session: SessionSession
}

export const sessionKeys = {
  all: [QUERY_KEY_HEADS.sessions] as const,
  botLists: (teamId: string, botId: string) =>
    [...sessionKeys.all, 'list', teamId, botId] as const,
  list: (teamId: string, botId: string, query?: SessionsListQuery) =>
    [...sessionKeys.all, 'list', teamId, botId, query ?? {}] as const,
  subSessions: (teamId: string, botId: string, parentSessionId: string, query?: SessionsListQuery) =>
    [...sessionKeys.all, 'sub-sessions', teamId, botId, parentSessionId, query ?? {}] as const,
  detail: (teamId: string, botId: string, sessionId: string) =>
    [...sessionKeys.all, 'detail', teamId, botId, sessionId] as const,
  status: (teamId: string, botId: string, sessionId: string) =>
    [...sessionKeys.all, 'status', teamId, botId, sessionId] as const,
  modelPreferenceSeed: (teamId: string, botId: string) =>
    [...sessionKeys.all, 'model-preference-seed', teamId, botId] as const,
}

export async function fetchSessions(
  botId: string,
  query?: SessionsListQuery,
  signal?: AbortSignal,
  teamId?: string,
): Promise<SessionsListResult> {
  const { data } = await getBotsByBotIdSessions({
    path: { bot_id: botId },
    query,
    headers: dataPlaneTeamHeaders(teamId),
    signal,
    throwOnError: true,
  })
  return data
}

export async function fetchSession(
  botId: string,
  sessionId: string,
  signal?: AbortSignal,
  teamId?: string,
): Promise<SessionDetailResult> {
  const { data } = await getBotsByBotIdSessionsBySessionId({
    path: { bot_id: botId, session_id: sessionId },
    headers: dataPlaneTeamHeaders(teamId),
    signal,
    throwOnError: true,
  })
  return data
}

export async function fetchSessionStatus(
  botId: string,
  sessionId: string,
  signal?: AbortSignal,
  teamId?: string,
): Promise<SessionStatusResult> {
  const { data } = await getBotsByBotIdSessionsBySessionIdStatus({
    path: { bot_id: botId, session_id: sessionId },
    headers: dataPlaneTeamHeaders(teamId),
    signal,
    throwOnError: true,
  })
  return data
}

export async function fetchModelPreferenceSeed(
  botId: string,
  signal?: AbortSignal,
  teamId?: string,
): Promise<ModelPreferenceSeedResult> {
  const { data } = await getBotsByBotIdSessionsModelPreferenceSeed({
    path: { bot_id: botId },
    headers: dataPlaneTeamHeaders(teamId),
    signal,
    throwOnError: true,
  })
  return data
}

export async function forkSessionFromTurn(
  botId: string,
  sessionId: string,
  turnId: string,
  options?: { title?: string },
  teamId?: string,
): Promise<ForkSessionApiResult> {
  const title = options?.title?.trim() ?? ''
  const { data } = await postBotsByBotIdSessionsBySessionIdFork({
    path: { bot_id: botId.trim(), session_id: sessionId.trim() },
    body: {
      turn_id: turnId.trim(),
      ...(title ? { title } : {}),
    },
    headers: dataPlaneTeamHeaders(teamId),
    throwOnError: true,
  })
  return data
}

export const DEFAULT_SESSIONS_PAGE_LIMIT = 100

function normalizeSessionsListQuery(query?: SessionsListQuery): SessionsListQuery {
  if (!query) return { limit: DEFAULT_SESSIONS_PAGE_LIMIT }
  if (query.limit === undefined) {
    return { ...query, limit: DEFAULT_SESSIONS_PAGE_LIMIT }
  }
  return query
}

export function useSessionsQuery(
  botId: string,
  query?: SessionsListQuery,
  options: { enabled?: boolean; teamId?: string; verifyOnOpen?: boolean } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  const normalizedQuery = normalizeSessionsListQuery(query)
  return useQuery({
    queryKey: sessionKeys.list(teamId, botId, normalizedQuery),
    queryFn: ({ signal }) => fetchSessions(botId, normalizedQuery, signal, teamId),
    ...(options.verifyOnOpen ? { staleTime: 0, refetchOnWindowFocus: true } : {}),
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export function useSessionQuery(
  botId: string,
  sessionId: string,
  options: { enabled?: boolean; teamId?: string; verifyOnOpen?: boolean } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: sessionKeys.detail(teamId, botId, sessionId),
    queryFn: ({ signal }) => fetchSession(botId, sessionId, signal, teamId),
    ...(options.verifyOnOpen ? { staleTime: 0 } : {}),
    enabled: (options.enabled ?? true) && Boolean(botId) && Boolean(sessionId) && hasWorkspaceScope(teamId),
  })
}

export function useSessionStatusQuery(
  botId: string,
  sessionId: string,
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: sessionKeys.status(teamId, botId, sessionId),
    queryFn: ({ signal }) => fetchSessionStatus(botId, sessionId, signal, teamId),
    enabled: (options.enabled ?? true) && Boolean(botId) && Boolean(sessionId) && hasWorkspaceScope(teamId),
  })
}

export function useModelPreferenceSeedQuery(
  botId: string,
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: sessionKeys.modelPreferenceSeed(teamId, botId),
    queryFn: ({ signal }) => fetchModelPreferenceSeed(botId, signal, teamId),
    enabled: (options.enabled ?? true) && Boolean(botId) && hasWorkspaceScope(teamId),
  })
}

export function useSubSessionsQuery(
  botId: string,
  parentSessionId: string,
  query?: Omit<SessionsListQuery, 'parent_session_id'>,
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  const fullQuery: SessionsListQuery = {
    ...query,
    parent_session_id: parentSessionId,
  }
  return useQuery({
    queryKey: sessionKeys.subSessions(teamId, botId, parentSessionId, query),
    queryFn: ({ signal }) => fetchSessions(botId, fullQuery, signal, teamId),
    enabled: (options.enabled ?? true) && Boolean(botId) && Boolean(parentSessionId) && hasWorkspaceScope(teamId),
  })
}

export type TeamSessionsQuery = ReturnType<typeof useTeamSessionsQuery>

export interface UseTeamSessionsQueryOptions {
  readonly botIds: readonly string[]
  readonly pinned?: readonly PinnedSessionRef[]
  readonly query?: Omit<SessionsListQuery, 'cursor'>
  readonly enabled?: boolean
  readonly teamId?: string
  /** Auto-prune pinned refs when targeted hydration confirms 404 or 403. Defaults to true. */
  readonly pruneMissingPinned?: boolean
}

interface MissingHydrationCandidate {
  readonly botId: string
  readonly sessionId: string
  readonly isPinned: boolean
}

interface BotSessionPageDescriptor {
  readonly botId: string
  readonly pageIndex: number
  readonly query: SessionsListQuery
}

/**
 * Team-level cross-bot merged sessions query.
 * Fans out concurrently over visible bots via `useQueries`, tags each session with `botId`,
 * supports cursor pagination (`loadMore` / `hasMore`), and lazily hydrates pinned & main
 * sessions absent from the loaded pages (pruning only on 404/403).
 */
export function useTeamSessionsQuery(options: UseTeamSessionsQueryOptions) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  const scopeReady = (options.enabled ?? true) && hasWorkspaceScope(teamId)
  const baseQuery = normalizeSessionsListQuery(options.query)

  const [paginationScope, setPaginationScope] = useState<{
    readonly teamId: string
    readonly cursorsByBot: Record<string, readonly string[]>
  }>({ teamId, cursorsByBot: {} })
  let activeCursorsByBot = paginationScope.cursorsByBot
  if (paginationScope.teamId !== teamId) {
    activeCursorsByBot = {}
    setPaginationScope({ teamId, cursorsByBot: activeCursorsByBot })
  }

  const botIds = new Set(options.botIds.map((id) => id.trim()).filter(Boolean))
  const pageDescriptors: BotSessionPageDescriptor[] = []
  for (const botId of botIds) {
    pageDescriptors.push({ botId, pageIndex: 0, query: baseQuery })
    const extraCursors = activeCursorsByBot[botId] ?? []
    for (let idx = 0; idx < extraCursors.length; idx += 1) {
      const cursor = extraCursors[idx]
      if (!cursor) continue
      pageDescriptors.push({
        botId,
        pageIndex: idx + 1,
        query: { ...baseQuery, cursor },
      })
    }
  }

  const botQueries = useQueries({
    queries: pageDescriptors.map((descriptor) => ({
      queryKey: sessionKeys.list(teamId, descriptor.botId, descriptor.query),
      queryFn: ({ signal }: { signal: AbortSignal }) =>
        fetchSessions(descriptor.botId, descriptor.query, signal, teamId),
      enabled: scopeReady,
    })),
    combine: (results) => {
      const mergedById = new Map<string, TeamSessionItem>()
      const settledBotIds = new Set<string>()
      const mainSessionByBot: Record<string, string> = {}
      const nextCursorByBot: Record<string, string> = {}
      let isLoading = false

      for (let i = 0; i < pageDescriptors.length; i += 1) {
        const descriptor = pageDescriptors[i]
        const result = results[i]
        if (!descriptor || !result) continue
        const { botId, pageIndex } = descriptor

        if (result.isLoading) isLoading = true
        if (pageIndex === 0 && !result.isLoading) {
          settledBotIds.add(botId)
          const mainId = result.data?.main_session_id?.trim()
          if (mainId) mainSessionByBot[botId] = mainId
        }

        const listItems = result.data?.items ?? []
        for (const session of listItems) {
          const id = session.id?.trim()
          if (!id || mergedById.has(id)) continue
          mergedById.set(id, {
            id,
            botId: session.bot_id?.trim() || botId,
            session,
          })
        }

        // Descriptors are in page order. Keep a failed page subscribed so a
        // retry can refetch its original cursor without duplicating a page.
        const next = result.data?.next_cursor?.trim()
        if (next && !activeCursorsByBot[botId]?.includes(next)) {
          nextCursorByBot[botId] = next
        } else {
          delete nextCursorByBot[botId]
        }
      }

      return {
        mergedById,
        baseItems: Array.from(mergedById.values()),
        settledBotIds,
        mainSessionByBot,
        nextCursorByBot,
        isLoading,
        failed: results.filter((result) => result.isError),
      }
    },
  })

  function loadMore(targetBotId?: string) {
    const next = botQueries.nextCursorByBot
    const ids = targetBotId ? [targetBotId] : Object.keys(next)
    setPaginationScope((prev) => {
      if (prev.teamId !== teamId) return prev
      const pages = { ...prev.cursorsByBot }
      for (const id of ids) {
        const cursor = next[id]
        if (cursor && !pages[id]?.includes(cursor)) pages[id] = [...(pages[id] ?? []), cursor]
      }
      return { teamId, cursorsByBot: pages }
    })
  }

  const missingCandidateMap = new Map<string, MissingHydrationCandidate>()
  if (options.pinned && options.pinned.length > 0) {
    for (const ref of options.pinned.slice(0, MAX_PINNED_SESSIONS)) {
      if (!botQueries.settledBotIds.has(ref.botId)) continue
      if (botQueries.mergedById.has(ref.sessionId)) continue
      const key = `${ref.botId}:${ref.sessionId}`
      missingCandidateMap.set(key, {
        botId: ref.botId,
        sessionId: ref.sessionId,
        isPinned: true,
      })
    }
  }
  for (const [botId, sessionId] of Object.entries(botQueries.mainSessionByBot)) {
    if (botQueries.mergedById.has(sessionId)) continue
    const key = `${botId}:${sessionId}`
    if (!missingCandidateMap.has(key)) {
      missingCandidateMap.set(key, { botId, sessionId, isPinned: false })
    }
  }
  const missingHydrationCandidates = Array.from(missingCandidateMap.values())

  const missingHydration = useQueries({
    queries: missingHydrationCandidates.map((ref) => ({
      queryKey: sessionKeys.detail(teamId, ref.botId, ref.sessionId),
      queryFn: ({ signal }: { signal: AbortSignal }) => fetchSession(ref.botId, ref.sessionId, signal, teamId),
      enabled: scopeReady,
      retry: (failureCount: number, error: unknown) => {
        const status = apiErrorStatus(error)
        if (status === 404 || status === 403) return false
        return failureCount < 1
      },
    })),
    combine: (results) => {
      const extraItems: TeamSessionItem[] = []
      const failed = []
      const confirmedDeletedPinnedIds: string[] = []
      let isLoading = false

      for (let i = 0; i < missingHydrationCandidates.length; i += 1) {
        const ref = missingHydrationCandidates[i]
        const result = results[i]
        if (!ref || !result) continue
        if (result.isLoading) isLoading = true
        if (result.isError) {
          const status = apiErrorStatus(result.error)
          if (status === 404 || status === 403) {
            if (ref.isPinned) confirmedDeletedPinnedIds.push(ref.sessionId)
            continue
          }
          failed.push(result)
        }
        if (result.data) {
          const id = result.data.id?.trim() || ref.sessionId
          if (!botQueries.mergedById.has(id)) {
            extraItems.push({
              id,
              botId: result.data.bot_id?.trim() || ref.botId,
              session: result.data,
            })
          }
        }
      }

      return {
        extraItems,
        failed,
        deletedPinnedKey: confirmedDeletedPinnedIds.join(','),
        isLoading,
      }
    },
  })

  useEffect(() => {
    if (options.pruneMissingPinned === false) return
    if (missingHydration.deletedPinnedKey) {
      pruneMissingPinnedSessions(missingHydration.deletedPinnedKey.split(','), { teamId })
    }
  }, [missingHydration.deletedPinnedKey, options.pruneMissingPinned, teamId])

  const items =
    missingHydration.extraItems.length === 0
      ? botQueries.baseItems
      : [...botQueries.baseItems, ...missingHydration.extraItems]

  const failed = [...botQueries.failed, ...missingHydration.failed]
  return {
    items,
    mainSessionByBot: botQueries.mainSessionByBot,
    isLoading: botQueries.isLoading || missingHydration.isLoading,
    hasMore: Object.keys(botQueries.nextCursorByBot).length > 0,
    hasMoreForBot: (id: string) => Boolean(botQueries.nextCursorByBot[id]),
    loadMore,
    isError: failed.length > 0,
    retryFailed() {
      for (const result of failed) {
        if (!result.isFetching) void result.refetch()
      }
    },
  }
}

/**
 * Fetches workdir metadata across visible bots (reusing `containerKeys.workdirs`)
 * so cross-bot sidebar session grouping resolves human-readable folder names instead of UUIDs.
 */
export function useTeamWorkdirsQuery(
  botIds: readonly string[],
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  const scopeReady = (options.enabled ?? true) && hasWorkspaceScope(teamId)

  const uniqueBotIds: string[] = []
  const seen = new Set<string>()
  for (const rawId of botIds) {
    const id = rawId.trim()
    if (!id || seen.has(id)) continue
    seen.add(id)
    uniqueBotIds.push(id)
  }

  return useQueries({
    queries: uniqueBotIds.map((botId) => ({
      queryKey: containerKeys.workdirs(teamId, botId),
      queryFn: ({ signal }: { signal: AbortSignal }) => fetchBotWorkdirs(teamId, botId, signal),
      enabled: scopeReady,
    })),
    combine: (results) => {
      const projectNameByWorkdirId: Record<string, string> = {}
      let isLoading = false

      for (const result of results) {
        if (result.isLoading) isLoading = true
        for (const workdir of result.data?.workdirs ?? []) {
          const id = workdir.id?.trim()
          if (!id) continue
          const name = workdir.name?.trim()
          const path = workdir.path?.trim()
          const label = name || (path ? basenameOfPath(path) : '')
          if (label) {
            projectNameByWorkdirId[id] = label
          }
        }
      }

      return {
        projectNameByWorkdirId,
        isLoading,
      }
    },
  })
}

interface OpenExternalSession {
  readonly teamId: string
  readonly scope: string
  readonly botId: string
  readonly body: CreateSessionBody
  readonly signal: AbortSignal
  readonly current: () => boolean
  readonly acp?: {
    readonly retrySessionId?: string
    readonly prepare: (session: OpenedSession) => Promise<void>
  }
}

type OpenedSession = CreateSessionResult & { id: string; bot_id: string; runtime_type: string }

export const useOpenExternalSessionMutation = createScopedMutation<OpenedSession, OpenExternalSession>({
  networkMode: 'always',
  gcTime: 0,
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async (target, ctx) => {
    const { botId, teamId, body, scope, current } = target
    const active = () => current() && ctx.isCurrentTeam() && currentWorkspaceSessionKey() === scope
    const requestSignal = (ms: number) => {
      const timeout = AbortSignal.timeout(ms)
      return typeof AbortSignal.any === 'function' ? AbortSignal.any([target.signal, timeout]) : timeout
    }
    const m = getMessages()
    if (!active()) throw new UserFacingError(m.chat_openExternalAgentFailed())
    const retryId = body.runtime_type === 'acp_agent' ? target.acp?.retrySessionId : undefined
    const session = retryId
      ? await fetchSession(botId, retryId, requestSignal(15_000), teamId)
      : (await postBotsByBotIdSessions({
          path: { bot_id: botId },
          body,
          headers: ctx.dataPlaneHeaders,
          signal: requestSignal(30_000),
          throwOnError: true,
        })).data
    if (!active() || !session?.id) throw new UserFacingError(m.chat_externalSessionUnconfirmed())
    const opened = session as OpenedSession
    if (target.acp) {
      await target.acp.prepare(opened)
      if (!active()) throw new UserFacingError(m.chat_externalSessionUnconfirmed())
    }
    return opened
  },
  onCacheWrite: (client, data, { scope, botId, teamId }) => {
    if (currentWorkspaceSessionKey() === scope) {
      client.setQueryData(sessionKeys.detail(teamId, botId, data.id), data)
    }
  },
  invalidateKeys: (teamId, data, { botId }) => (data ? [sessionKeys.botLists(teamId, botId)] : []),
})

export const useSelectMainSessionMutation = createScopedMutation<
  void,
  { botId: string; sessionId: string; previousId?: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, sessionId, previousId }, ctx) => {
    await putBotsByBotIdSessionsBySessionIdMain({
      path: { bot_id: botId, session_id: sessionId },
      query: { previous_id: previousId },
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })
  },
  onCacheWrite: (client, _, { botId, sessionId }, ctx) => {
    const key = sessionKeys.list(ctx.capturedTeamId, botId, normalizeSessionsListQuery())
    client.setQueryData<SessionsListResult>(key, old => old && { ...old, main_session_id: sessionId })
  },
  invalidateKeys: (teamId, _, { botId }) => [sessionKeys.botLists(teamId, botId)],
})

export const useRenameSessionMutation = createScopedMutation<
  UpdateSessionResult,
  { botId: string; sessionId: string; title: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, sessionId, title }, ctx) =>
    (await patchBotsByBotIdSessionsBySessionId({
      path: { bot_id: botId, session_id: sessionId },
      body: { title: title.trim() },
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
  invalidateKeys: (teamId, _data, { botId, sessionId }) => [
    sessionKeys.botLists(teamId, botId),
    sessionKeys.detail(teamId, botId, sessionId),
  ],
})

export const useDeleteSessionMutation = createScopedMutation<
  unknown,
  { botId: string; sessionId: string; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ botId, sessionId }, ctx) =>
    (await deleteBotsByBotIdSessionsBySessionId({
      path: { bot_id: botId, session_id: sessionId },
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
  onCacheWrite: (queryClient, _data, { botId, sessionId }, ctx) => {
    const teamId = ctx.capturedTeamId
    removeSessionFromPreferences(sessionId, { teamId })
    queryClient.setQueriesData<SessionsListResult>({ queryKey: sessionKeys.botLists(teamId, botId) }, (old) => {
      if (!old?.items) return old
      const items = old.items.filter((session) => session.id?.trim() !== sessionId)
      if (old.main_session_id === sessionId) return { ...old, items, main_session_id: '' }
      return items.length === old.items.length ? old : { ...old, items }
    })
    queryClient.removeQueries({ queryKey: sessionKeys.detail(teamId, botId, sessionId) })
    queryClient.removeQueries({ queryKey: sessionKeys.status(teamId, botId, sessionId) })
    queryClient.removeQueries({ queryKey: messageKeys.list(teamId, botId, { session_id: sessionId }) })
  },
  invalidateKeys: (teamId, _data, { botId }) => [sessionKeys.botLists(teamId, botId)],
})

export interface UpdateSessionModelPreferenceVariables {
  readonly botId: string
  readonly sessionId: string
  readonly preferredChatModelId?: string
  readonly preferredReasoningEffort?: string
  readonly expectedModelPreferenceRevision: string
  readonly teamId?: string
}

export const useUpdateSessionModelPreferenceMutation = createScopedMutation<
  UpdateSessionResult,
  UpdateSessionModelPreferenceVariables
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async (
    {
      botId,
      sessionId,
      preferredChatModelId,
      preferredReasoningEffort,
      expectedModelPreferenceRevision,
    },
    ctx,
  ) =>
    (await patchBotsByBotIdSessionsBySessionId({
      path: { bot_id: botId, session_id: sessionId },
      body: {
        preferred_chat_model_id: preferredChatModelId,
        preferred_reasoning_effort: preferredReasoningEffort,
        expected_model_preference_revision: expectedModelPreferenceRevision,
      },
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
  invalidateKeys: (teamId, _data, { botId, sessionId }) => [
    sessionKeys.detail(teamId, botId, sessionId),
    sessionKeys.modelPreferenceSeed(teamId, botId),
  ],
})
