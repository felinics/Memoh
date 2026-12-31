import {
  isStaffKind,
  normalizeTicketStatus,
  type SupportParticipant,
  type SupportTicketEvent,
  type SupportTicketStatus,
} from '../account/support.queries'

export type CustomerStatus = 'open' | 'awaitingReply' | 'resolved' | 'closed'

export function customerStatus(status: SupportTicketStatus | undefined): CustomerStatus {
  switch (status) {
    case 'WAITING_CUSTOMER':
      return 'awaitingReply'
    case 'RESOLVED':
      return 'resolved'
    case 'CLOSED':
      return 'closed'
    default:
      return 'open'
  }
}

export type StatusMilestone = 'resolved' | 'closed' | 'reopened'

export function statusMilestone(event: SupportTicketEvent): StatusMilestone | undefined {
  if (event.kind !== 'TICKET_EVENT_KIND_STATUS_CHANGED') return undefined
  const to = normalizeTicketStatus(event.payload?.to)
  const from = normalizeTicketStatus(event.payload?.from)
  if (to === 'RESOLVED') return 'resolved'
  if (to === 'CLOSED') return 'closed'
  if (to === 'OPEN' && (from === 'RESOLVED' || from === 'CLOSED')) return 'reopened'
  return undefined
}

export type Speaker =
  | { kind: 'self' }
  | { kind: 'support' }
  | { kind: 'member'; id?: string; name?: string }

export function speakerOf(
  kind: string | undefined,
  participant: SupportParticipant | undefined,
  selfUserId: string,
): Speaker {
  if (isStaffKind(kind)) return { kind: 'support' }
  if (selfUserId && participant?.user_id === selfUserId) return { kind: 'self' }
  return {
    kind: 'member',
    id: participant?.user_id || undefined,
    name: participant?.deleted ? undefined : participant?.display_name || undefined,
  }
}

export function sameSpeaker(a: Speaker, b: Speaker): boolean {
  if (a.kind !== b.kind) return false
  return a.kind !== 'member' || (b.kind === 'member' && a.id === b.id)
}

export interface MilestoneStep {
  milestone: StatusMilestone
  speaker: Speaker
  at?: string
}

export function summarizeMilestones(
  steps: readonly [MilestoneStep, ...MilestoneStep[]],
): { first?: MilestoneStep; last: MilestoneStep } {
  const first = steps[0]
  const last = steps[steps.length - 1] ?? first
  if (first === last || (first.milestone === last.milestone && sameSpeaker(first.speaker, last.speaker))) {
    return { last }
  }
  return { first, last }
}
