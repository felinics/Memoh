import type { PinnedSessionRef } from '@memohai/core/sidebar'
import type { SessionSession } from '@memohai/sdk'
import { useInfiniteQuery, type InfiniteData } from '@tanstack/react-query'
import { useEffect, useState } from 'react'
import { useWorkspaceSessionKey } from '../account/workspace-session'
import { pruneMissingPinnedSessions, removeSessionFromPreferences } from '../preferences/hooks'
import { QUERY_KEY_HEADS } from '../sync/query-keys'
import { createScopedMutation } from '../sync/scoped-mutation'
import { hasWorkspaceScope } from '../transport/client'
import { chatClient, getCurrentTeamId, observationClient } from '../v2'

export const DEFAULT_SESSIONS_PAGE_LIMIT = 100
export type SessionRecord = SessionSession

interface SessionsListQuery {
  readonly cursor?: string
  readonly limit?: number
  readonly includeArchived?: boolean
}

type DirectorySession = SessionRecord & {
  readonly id: string
  // Unlike the live transcript, the directory is persisted as JSON.
  readonly turnClock?: string
  readonly turnOpen?: boolean
  readonly archived?: boolean
  readonly deletionBlocked?: boolean
}

interface SessionsListResult {
  readonly items: DirectorySession[]
  readonly next_cursor: string
}

export interface TeamSessionItem {
  readonly id: string
  readonly botId: string
  readonly session: DirectorySession
}

export const sessionKeys = {
  all: [QUERY_KEY_HEADS.sessions] as const,
  directory: (teamId: string) => [...sessionKeys.all, 'list', teamId] as const,
  detail: (teamId: string, botId: string, sessionId: string) =>
    [...sessionKeys.all, 'detail', teamId, botId, sessionId] as const,
  status: (teamId: string, botId: string, sessionId: string) =>
    [...sessionKeys.all, 'status', teamId, botId, sessionId] as const,
}

function sessionTime(value?: { seconds: bigint; nanos: number }) {
  return value ? new Date(Number(value.seconds) * 1000 + value.nanos / 1e6).toISOString() : undefined
}

export async function fetchSessions(
  botId: string,
  query?: SessionsListQuery,
  signal?: AbortSignal,
  teamId = getCurrentTeamId(),
): Promise<SessionsListResult> {
  const page = await observationClient.listConversations(
    { pageToken: query?.cursor, pageSize: query?.limit ?? DEFAULT_SESSIONS_PAGE_LIMIT, includeArchived: query?.includeArchived },
    { signal, headers: { 'X-Memoh-Tenant-ID': teamId } },
  )
  return {
    next_cursor: page.nextPageToken,
    items: page.items.map(item => ({
      bot_id: botId, id: item.conversationId, title: item.title.trim() || item.preview, type: 'chat', channel_type: 'web',
      turnClock: item.turnClock.toString(), turnOpen: item.turnOpen, archived: !!item.archivedAt,
      deletionBlocked: item.turnOpen || item.waiting || item.activeChildCount > 0,
      attention_kind: item.hasPendingAsk ? 'needs_input' : undefined,
      created_at: sessionTime(item.createdAt), updated_at: sessionTime(item.updatedAt),
    })),
  }
}

export type TeamSessionsQuery = ReturnType<typeof useTeamSessionsQuery>

interface UseTeamSessionsQueryOptions {
  readonly pinned?: readonly PinnedSessionRef[]
  readonly teamId?: string
}

// The directory is scoped to an actor in a team, not to a bot. All pickers
// consume the same pages, filter and pinned rows from the workbench.
export function useTeamSessionsQuery({ pinned = [], teamId = getCurrentTeamId() }: UseTeamSessionsQueryOptions) {
  const scope = useWorkspaceSessionKey()
  const [includeArchived, setIncludeArchived] = useState(false)
  const directory = useInfiniteQuery({
    queryKey: [...sessionKeys.directory(teamId), scope, { includeArchived }],
    initialPageParam: '',
    queryFn: ({ pageParam, signal }) => fetchSessions('default', { cursor: pageParam, includeArchived }, signal, teamId),
    getNextPageParam: page => page.next_cursor || undefined,
    enabled: !!scope && hasWorkspaceScope(teamId),
    refetchInterval: 15_000,
  })

  // Only ListConversations knows whether a conversation is archived. Never
  // reinsert an off-page pin from GetConversation (which omits archivedAt).
  // A pin takes its place as soon as its page loads. Don't prune unseen rows
  // just because they have not been paged in or are excluded by the filter.
  const byId = new Map<string, TeamSessionItem>()
  const archived = new Set<string>()
  for (const page of directory.data?.pages ?? []) {
    for (const session of page.items) {
      const id = session.id.trim()
      if (!id || byId.has(id)) continue
      if (session.archived) {
        archived.add(id)
        if (!includeArchived) continue
      }
      byId.set(id, { id, botId: 'default', session })
    }
  }
  const removedIds = pinned.filter(ref => ref.botId === 'default' && archived.has(ref.sessionId))
    .map(ref => ref.sessionId).join(',')
  useEffect(() => {
    if (removedIds) pruneMissingPinnedSessions(removedIds.split(','), { teamId })
  }, [removedIds, teamId])

  return {
    items: Array.from(byId.values()),
    includeArchived,
    setIncludeArchived,
    isLoading: directory.isLoading || directory.isFetchingNextPage,
    isRefreshing: directory.isRefetching,
    hasMore: directory.hasNextPage && !directory.isFetchNextPageError,
    loadMore() {
      if (directory.hasNextPage && !directory.isFetching) void directory.fetchNextPage()
    },
    isError: directory.isError,
    retryFailed() {
      if (directory.isFetchNextPageError) void directory.fetchNextPage()
      else if (directory.isError) void directory.refetch()
    },
  }
}

type SessionTarget = { botId: string; sessionId: string; teamId?: string }

export const useRenameSessionMutation = createScopedMutation<void, SessionTarget & { title: string }>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ sessionId, title }, ctx) => {
    await chatClient.renameConversation({ conversationId: sessionId, title: title.trim() }, {
      headers: { 'X-Memoh-Tenant-ID': ctx.capturedTeamId },
    })
  },
  onCacheWrite: (client, _, { sessionId }, ctx) => {
    // The active conversation is keyed by principal and has a separate history cache.
    void client.invalidateQueries({ queryKey: ['v2', ctx.capturedTeamId, 'chat'],
      predicate: query => query.queryKey.length === 5 && query.queryKey[4] === sessionId })
  },
  invalidateKeys: (teamId, _, { botId, sessionId }) => [
    sessionKeys.directory(teamId),
    sessionKeys.detail(teamId, botId, sessionId),
  ],
})

export const useArchiveSessionMutation = createScopedMutation<void, SessionTarget & { archived: boolean }>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ sessionId, archived }, ctx) => {
    await chatClient.setConversationArchived({ conversationId: sessionId, archived }, {
      headers: { 'X-Memoh-Tenant-ID': ctx.capturedTeamId },
    })
  },
  onCacheWrite: (client, _data, { sessionId, archived }, ctx) => {
    // Both filter variants can be warm when the user switches back.
    const teamId = ctx.capturedTeamId
    client.setQueriesData<InfiniteData<SessionsListResult>>({ queryKey: sessionKeys.directory(teamId) }, old => old && ({
      ...old,
      pages: old.pages.map(page => ({
        ...page,
        items: page.items.map(item => item.id === sessionId ? { ...item, archived } : item),
      })),
    }))
    if (archived) pruneMissingPinnedSessions([sessionId], { teamId })
  },
  invalidateKeys: teamId => [sessionKeys.directory(teamId)],
})

export const useDeleteSessionMutation = createScopedMutation<void, SessionTarget>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ sessionId }, ctx) => {
    await chatClient.deleteConversation({ conversationId: sessionId }, {
      headers: { 'X-Memoh-Tenant-ID': ctx.capturedTeamId },
    })
  },
  onCacheWrite: (queryClient, _data, { botId, sessionId }, ctx) => {
    const teamId = ctx.capturedTeamId
    removeSessionFromPreferences(sessionId, { teamId })
    queryClient.setQueriesData<InfiniteData<SessionsListResult>>({ queryKey: sessionKeys.directory(teamId) }, old => old && ({
      ...old,
      pages: old.pages.map(page => ({ ...page, items: page.items.filter(session => session.id !== sessionId) })),
    }))
    queryClient.removeQueries({ queryKey: sessionKeys.detail(teamId, botId, sessionId) })
    queryClient.removeQueries({ queryKey: sessionKeys.status(teamId, botId, sessionId) })
  },
  invalidateKeys: teamId => [sessionKeys.directory(teamId)],
})
