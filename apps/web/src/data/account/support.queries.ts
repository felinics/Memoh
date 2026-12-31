import { useQuery, useQueryClient } from '@tanstack/react-query'
import { useCurrentTeamId } from '../transport/client'
import { buildOrderedUploadForm, platformBlob, platformJson, platformUpload } from '../transport/platform'
import { QUERY_KEY_HEADS } from '../sync/query-keys'
import { createScopedMutation } from '../sync/scoped-mutation'

type Int64WireValue = string | number

export type SupportTicketStatus = 'OPEN' | 'WAITING_CUSTOMER' | 'WAITING_INTERNAL' | 'RESOLVED' | 'CLOSED'
export type SupportTicketAction = 'resolve' | 'reopen' | 'confirm-resolved'

export interface SupportParticipant {
  user_id?: string
  display_name?: string
  deleted?: boolean
}

export interface SupportAttachment {
  attachment_id: string
  message_id?: string
  filename?: string
  content_type?: string
  size_bytes?: Int64WireValue
  deleted_at?: string
}

export interface SupportMessage {
  message_id: string
  ticket_id?: string
  visibility?: string
  author_kind?: string
  author?: SupportParticipant
  body?: string
  attachments?: SupportAttachment[]
  created_at?: string
  edited_at?: string
  deleted_at?: string
}

export interface SupportTicket {
  ticket_id: string
  number?: Int64WireValue
  subject?: string
  status?: string
  team?: { team_id?: string }
  requester?: SupportParticipant
  follow_up_of_ticket_id?: string
  follow_up_of_number?: Int64WireValue
  created_at?: string
  updated_at?: string
}

export interface SupportTicketEvent {
  ticket_event_id: string
  kind?: string
  actor_kind?: string
  actor?: SupportParticipant
  payload?: Record<string, unknown>
  created_at?: string
}

export interface SupportTimelineEntry {
  message?: SupportMessage
  event?: SupportTicketEvent
}

export interface CreateSupportTicketInput {
  requestId: string
  subject: string
  body: string
  followUpOfTicketId?: string
  files: File[]
  teamId?: string
}

export interface AppendSupportMessageInput {
  ticketId: string
  requestId: string
  body: string
  files: File[]
  teamId?: string
}

export interface SupportWriteResult {
  ticket?: SupportTicket
  message?: SupportMessage
}

export const SUPPORT_MAX_FILE_BYTES = 10 * 1024 * 1024
export const SUPPORT_MAX_FILES_PER_MESSAGE = 5
export const SUPPORT_SUBJECT_MAX_LENGTH = 200
export const SUPPORT_BODY_MAX_BYTES = 32 * 1024
export const SUPPORT_TICKET_LIST_LIMIT = 50

const VALID_STATUSES: readonly string[] = [
  'OPEN',
  'WAITING_CUSTOMER',
  'WAITING_INTERNAL',
  'RESOLVED',
  'CLOSED',
]

export function normalizeTicketStatus(raw: unknown): SupportTicketStatus | undefined {
  if (typeof raw !== 'string') return undefined
  const short = raw.replace(/^TICKET_STATUS_/, '')
  return VALID_STATUSES.includes(short) ? (short as SupportTicketStatus) : undefined
}

export function isStaffKind(kind: string | undefined): boolean {
  return kind?.replace(/^AUTHOR_KIND_/, '') === 'STAFF'
}

export const supportKeys = {
  all: [QUERY_KEY_HEADS.support] as const,
  team: (teamId: string) => [QUERY_KEY_HEADS.support, teamId] as const,
  tickets: (teamId: string) => [QUERY_KEY_HEADS.support, teamId, 'tickets'] as const,
  ticket: (teamId: string, ticketId: string) => [QUERY_KEY_HEADS.support, teamId, 'ticket', ticketId] as const,
  timeline: (teamId: string, ticketId: string) => [QUERY_KEY_HEADS.support, teamId, 'timeline', ticketId] as const,
}

export function supportUploadForm(
  fields: readonly (readonly [name: string, value: string])[],
  files: readonly File[],
): FormData {
  return buildOrderedUploadForm(fields, files, 'files')
}

export async function createSupportTicket(
  input: CreateSupportTicketInput,
  teamId?: string,
): Promise<SupportWriteResult> {
  const resolvedTeamId = teamId ?? input.teamId
  if (!input.files.length) {
    return platformJson<SupportWriteResult>(
      '/support/tickets',
      {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({
          request_id: input.requestId,
          subject: input.subject,
          body: input.body,
          ...(input.followUpOfTicketId ? { follow_up_of_ticket_id: input.followUpOfTicketId } : {}),
        }),
      },
      { teamId: resolvedTeamId },
    )
  }
  const fields: [string, string][] = [
    ['request_id', input.requestId],
    ['subject', input.subject],
    ['body', input.body],
  ]
  if (input.followUpOfTicketId) {
    fields.push(['follow_up_of_ticket_id', input.followUpOfTicketId])
  }
  return platformUpload<SupportWriteResult>(
    '/support/tickets:upload',
    supportUploadForm(fields, input.files),
    { teamId: resolvedTeamId },
  )
}

export async function appendSupportMessage(
  input: AppendSupportMessageInput,
  teamId?: string,
): Promise<SupportWriteResult> {
  const resolvedTeamId = teamId ?? input.teamId
  const path = `/support/tickets/${encodeURIComponent(input.ticketId)}/messages`
  if (!input.files.length) {
    return platformJson<SupportWriteResult>(
      path,
      {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ request_id: input.requestId, body: input.body }),
      },
      { teamId: resolvedTeamId },
    )
  }
  return platformUpload<SupportWriteResult>(
    `${path}:upload`,
    supportUploadForm(
      [
        ['request_id', input.requestId],
        ['body', input.body],
      ],
      input.files,
    ),
    { teamId: resolvedTeamId },
  )
}

export async function changeSupportTicketStatus(
  ticketId: string,
  action: SupportTicketAction,
  teamId?: string,
): Promise<SupportWriteResult> {
  return platformJson<SupportWriteResult>(
    `/support/tickets/${encodeURIComponent(ticketId)}:${action}`,
    {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: '{}',
    },
    { teamId },
  )
}

export function fetchSupportAttachment(
  attachmentId: string,
  teamId?: string,
  signal?: AbortSignal,
): Promise<Blob> {
  return platformBlob(`/support/attachments/${encodeURIComponent(attachmentId)}`, {
    teamId,
    signal,
  })
}

export function useSupportTicketsQuery(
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
    queryKey: supportKeys.tickets(teamId),
    queryFn: async ({ signal }): Promise<SupportTicket[]> => {
      const payload = await platformJson<{ tickets?: SupportTicket[] }>(
        `/support/tickets?limit=${SUPPORT_TICKET_LIST_LIMIT}`,
        { signal },
        { teamId },
      )
      return payload.tickets ?? []
    },
    enabled: (options.enabled ?? true) && Boolean(teamId),
    refetchInterval: options.refetchInterval ?? 60_000,
    refetchIntervalInBackground: options.refetchIntervalInBackground ?? false,
  })
}

export function useSupportTicketQuery(
  ticketId: string,
  options: {
    enabled?: boolean
    teamId?: string
    refetchInterval?: number | false
    refetchIntervalInBackground?: boolean
  } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  const queryClient = useQueryClient()
  return useQuery<SupportTicket | undefined>({
    queryKey: supportKeys.ticket(teamId, ticketId),
    queryFn: async ({ signal }): Promise<SupportTicket | undefined> => {
      const payload = await platformJson<{ ticket?: SupportTicket }>(
        `/support/tickets/${encodeURIComponent(ticketId)}`,
        { signal },
        { teamId },
      )
      const ticket = payload.ticket
      if (ticket) {
        queryClient.setQueryData<SupportTicket[]>(supportKeys.tickets(teamId), (list) =>
          list ? list.map((item) => (item.ticket_id === ticket.ticket_id ? ticket : item)) : list,
        )
      }
      return ticket
    },
    placeholderData: () =>
      queryClient
        .getQueryData<SupportTicket[]>(supportKeys.tickets(teamId))
        ?.find((item) => item.ticket_id === ticketId),
    enabled: (options.enabled ?? true) && Boolean(teamId) && Boolean(ticketId),
    refetchInterval: options.refetchInterval ?? 30_000,
    refetchIntervalInBackground: options.refetchIntervalInBackground ?? false,
  })
}

export function useSupportTimelineQuery(
  ticketId: string,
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
    queryKey: supportKeys.timeline(teamId, ticketId),
    queryFn: async ({ signal }): Promise<SupportTimelineEntry[]> => {
      const payload = await platformJson<{ entries?: SupportTimelineEntry[] }>(
        `/support/tickets/${encodeURIComponent(ticketId)}/timeline?limit=200`,
        { signal },
        { teamId },
      )
      return payload.entries ?? []
    },
    enabled: (options.enabled ?? true) && Boolean(teamId) && Boolean(ticketId),
    refetchInterval: options.refetchInterval ?? 30_000,
    refetchIntervalInBackground: options.refetchIntervalInBackground ?? false,
  })
}

type StatusChange = { ticketId: string; action: SupportTicketAction; teamId?: string }

function upsertTicket(list: SupportTicket[] | undefined, ticket: SupportTicket): SupportTicket[] {
  return [ticket, ...(list ?? []).filter((item) => item.ticket_id !== ticket.ticket_id)]
}

export const useCreateSupportTicketMutation = createScopedMutation<
  SupportWriteResult,
  CreateSupportTicketInput & { scope?: string }
>({
  networkMode: 'always',
  resolveMeta: ({ teamId, requestId }) => ({ teamId, idempotencyKey: requestId }),
  mutationFn: (input, ctx) => createSupportTicket(input, ctx.capturedTeamId),
  onCacheWrite: (queryClient, { ticket, message }, _vars, ctx) => {
    if (!ticket) return
    queryClient.setQueryData<SupportTicket[]>(supportKeys.tickets(ctx.capturedTeamId), (list) =>
      upsertTicket(list, ticket),
    )
    queryClient.setQueryData(supportKeys.ticket(ctx.capturedTeamId, ticket.ticket_id), ticket)
    if (message) {
      queryClient.setQueryData<SupportTimelineEntry[]>(
        supportKeys.timeline(ctx.capturedTeamId, ticket.ticket_id),
        [{ message }],
      )
    }
  },
  invalidateKeys: (teamId) => [supportKeys.team(teamId)],
})

export const useAppendSupportMessageMutation = createScopedMutation<
  SupportWriteResult,
  AppendSupportMessageInput & { scope?: string }
>({
  networkMode: 'always',
  resolveMeta: ({ teamId, requestId }) => ({ teamId, idempotencyKey: requestId }),
  mutationFn: (input, ctx) => appendSupportMessage(input, ctx.capturedTeamId),
  onCacheWrite: (queryClient, { ticket, message }, _vars, ctx) => {
    if (!ticket) return
    queryClient.setQueryData<SupportTicket[]>(supportKeys.tickets(ctx.capturedTeamId), (list) =>
      upsertTicket(list, ticket),
    )
    queryClient.setQueryData(supportKeys.ticket(ctx.capturedTeamId, ticket.ticket_id), ticket)
    if (message) {
      queryClient.setQueryData<SupportTimelineEntry[]>(
        supportKeys.timeline(ctx.capturedTeamId, ticket.ticket_id),
        (entries) => [...(entries ?? []), { message }],
      )
    }
  },
  invalidateKeys: (teamId) => [supportKeys.team(teamId)],
})

export const useChangeSupportTicketStatusMutation = createScopedMutation<
  SupportWriteResult,
  StatusChange & { scope?: string }
>({
  networkMode: 'always',
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: (input, ctx) => changeSupportTicketStatus(input.ticketId, input.action, ctx.capturedTeamId),
  onCacheWrite: (queryClient, { ticket }, _vars, ctx) => {
    if (!ticket) return
    queryClient.setQueryData<SupportTicket[]>(supportKeys.tickets(ctx.capturedTeamId), (list) =>
      (list ?? []).map((item) => (item.ticket_id === ticket.ticket_id ? ticket : item)),
    )
    queryClient.setQueryData(supportKeys.ticket(ctx.capturedTeamId, ticket.ticket_id), ticket)
  },
  invalidateKeys: (teamId) => [supportKeys.team(teamId)],
})
