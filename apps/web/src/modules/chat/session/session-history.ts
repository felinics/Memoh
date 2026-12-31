import { parseTimestampMs } from '@memohai/core/sidebar'
import type { TeamSessionItem } from '@/data'
import type { Messages } from '@/infra/i18n'

export interface SessionListEntry {
  readonly id: string
  readonly title: string
  readonly updatedAtMs: number | null
  readonly archived?: boolean
}

export function normalizeSessions(items: readonly TeamSessionItem[], m: Messages): SessionListEntry[] {
  return items.map(({ id, session }) => ({
    id,
    title: session.title?.trim() || m.chat_untitledSession(),
    updatedAtMs: parseTimestampMs(session.updated_at ?? session.created_at),
    archived: session.archived,
  })).sort((a, b) => (b.updatedAtMs ?? 0) - (a.updatedAtMs ?? 0))
}
