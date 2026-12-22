import { useQuery } from '@tanstack/react-query'
import {
  getBotsByBotIdMessages,
  getBotsByBotIdMessagesLocate,
  type GetBotsByBotIdMessagesData,
  type GetBotsByBotIdMessagesLocateResponse,
  type GetBotsByBotIdMessagesResponse,
} from '@memohai/sdk'
import { getMessages } from '@/infra/i18n'
import { useWorkspaceSessionKey } from '../account/workspace-session'
import { QUERY_KEY_HEADS } from '../sync/query-keys'
import { dataPlaneTeamHeaders, hasWorkspaceScope, sdkApiUrl, useCurrentTeamId } from '../transport/client'
import { UserFacingError } from '../transport/errors'

export type MessagesListQuery = GetBotsByBotIdMessagesData['query']
export type MessagesListResult = GetBotsByBotIdMessagesResponse

export const messageKeys = {
  all: [QUERY_KEY_HEADS.messages] as const,
  botLists: (teamId: string, botId: string) =>
    [...messageKeys.all, 'list', teamId, botId] as const,
  list: (teamId: string, botId: string, query: MessagesListQuery) =>
    [...messageKeys.all, 'list', teamId, botId, query] as const,
}

export async function fetchMessages(
  botId: string,
  query: MessagesListQuery,
  signal?: AbortSignal,
  teamId?: string,
): Promise<MessagesListResult> {
  const { data } = await getBotsByBotIdMessages({
    path: { bot_id: botId },
    query,
    headers: dataPlaneTeamHeaders(teamId),
    signal,
    throwOnError: true,
  })
  return data
}

export function useReplyContextQuery<T>(
  teamId: string,
  botId: string,
  sessionId: string,
  externalId: string,
  select: (result: GetBotsByBotIdMessagesLocateResponse) => T,
) {
  const scope = useWorkspaceSessionKey()
  return useQuery({
    queryKey: [...messageKeys.all, 'reply', scope, teamId, botId, sessionId, externalId],
    enabled: Boolean(scope && botId && sessionId && externalId) && hasWorkspaceScope(teamId),
    select,
    gcTime: 0,
    retry: false,
    queryFn: async ({ signal }) => {
      const { data } = await getBotsByBotIdMessagesLocate({
        path: { bot_id: botId },
        query: { session_id: sessionId, external_message_id: externalId, before: 2, after: 2 },
        headers: dataPlaneTeamHeaders(teamId),
        signal,
        throwOnError: true,
      })
      if (!data?.target_id || !Array.isArray(data.items)) {
        throw new UserFacingError(getMessages().chat_locateMessageFailed())
      }
      return data
    },
  })
}

export function useMessagesQuery(
  botId: string,
  query: MessagesListQuery,
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: messageKeys.list(teamId, botId, query),
    queryFn: ({ signal }) => fetchMessages(botId, query, signal, teamId),
    enabled: (options.enabled ?? true) && Boolean(botId) && Boolean(query.session_id) && hasWorkspaceScope(teamId),
  })
}

/**
 * Builds the Data Plane media preview/download URL (`GET /bots/:bot_id/media/:content_hash`)
 * via `sdkApiUrl`, automatically attaching `?team_id=` when a workspace is active.
 */
export function botMediaUrl(
  botId: string,
  contentHash: string,
  teamId?: string,
): string {
  const query: Record<string, unknown> = {}
  const explicitTeam = teamId?.trim()
  if (explicitTeam) {
    query.team_id = explicitTeam
  }
  return sdkApiUrl({
    subresource: true,
    url: '/bots/{bot_id}/media/{content_hash}',
    path: {
      bot_id: botId.trim(),
      content_hash: contentHash.trim(),
    },
    query,
  })
}
