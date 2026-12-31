import { useQuery } from '@tanstack/react-query'
import { useCurrentTeamId } from '../transport/client'
import { apiErrorStatus } from '../transport/errors'
import { platformJson, platformJsonOrNull } from '../transport/platform'
import { QUERY_KEY_HEADS } from '../sync/query-keys'
import { createScopedMutation } from '../sync/scoped-mutation'

export interface AnnouncementInboxItem {
  announcement_id: string
  title?: string
  body?: string
  published_at?: string
  read_at?: string
  [key: string]: unknown
}

export interface AnnouncementInboxResponse {
  items?: AnnouncementInboxItem[]
  announcements?: AnnouncementInboxItem[]
}

export const announcementKeys = {
  all: [QUERY_KEY_HEADS.announcementInbox] as const,
  inbox: (teamId: string, locale: string) =>
    [QUERY_KEY_HEADS.announcementInbox, teamId, locale] as const,
}

export async function fetchUnreadAnnouncements(
  locale: string,
  teamId?: string,
  signal?: AbortSignal,
): Promise<AnnouncementInboxResponse> {
  const params = new URLSearchParams({ unread_only: 'true', locale })
  const response = await platformJsonOrNull<AnnouncementInboxResponse>(
    `/platform/announcements/inbox?${params.toString()}`,
    { signal },
    { teamId },
  )
  return response ?? { items: [] }
}

export async function markAnnouncementRead(
  announcementId: string,
  teamId?: string,
): Promise<unknown> {
  return platformJson<unknown>(
    `/platform/announcements/inbox/${encodeURIComponent(announcementId)}:read`,
    {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ announcement_id: announcementId }),
    },
    { teamId },
  )
}

export function useUnreadAnnouncementsQuery(
  locale: string,
  options: { enabled?: boolean; teamId?: string } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: announcementKeys.inbox(teamId, locale),
    queryFn: ({ signal }) => fetchUnreadAnnouncements(locale, teamId, signal),
    refetchOnMount: 'always',
    retry: (failureCount, error) => (apiErrorStatus(error) === 404 ? false : failureCount < 1),
    enabled: (options.enabled ?? true) && Boolean(teamId),
  })
}

export const useMarkAnnouncementReadMutation = createScopedMutation<
  unknown,
  { announcementId: string; teamId?: string }
>({
  // Reading an announcement is a background acknowledgement.
  networkMode: 'online',
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: ({ announcementId }, ctx) => markAnnouncementRead(announcementId, ctx.capturedTeamId),
  invalidateKeys: (teamId) => [[QUERY_KEY_HEADS.announcementInbox, teamId]],
})
