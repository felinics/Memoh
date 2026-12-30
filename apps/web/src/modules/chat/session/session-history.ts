import { parseTimestampMs } from '@memohai/core/sidebar'
import type { SessionRecord } from '@/data'
import type { Messages } from '@/infra/i18n'

export interface SessionListEntry {
  readonly id: string
  readonly title: string
  readonly updatedAtMs: number | null
}

export function normalizeSessions(
  items: readonly SessionRecord[] | undefined,
  m: Messages,
  currentSessionId?: string,
  currentTitle?: string,
): SessionListEntry[] {
  const byId = new Map<string, SessionListEntry>()
  for (const item of items ?? []) {
    const id = item.id?.trim() ?? ''
    if (!id) continue
    if (item.type === 'channel') continue
    const title = item.title?.trim() || m.chat_untitledSession()
    const updatedAtMs = parseTimestampMs(item.updated_at ?? item.created_at)
    byId.set(id, { id, title, updatedAtMs })
  }
  if (currentSessionId && !byId.has(currentSessionId)) {
    byId.set(currentSessionId, {
      id: currentSessionId,
      title: currentTitle || m.chat_untitledSession(),
      updatedAtMs: null,
    })
  }
  return Array.from(byId.values()).sort((a, b) => (b.updatedAtMs ?? 0) - (a.updatedAtMs ?? 0))
}
