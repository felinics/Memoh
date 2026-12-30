import { arrayMove } from './utils'

export type SessionGroupBy = 'off' | 'project' | 'state' | 'type' | 'bot'
export type SessionSortBy = 'updated_at' | 'last_prompted' | 'manual'

export const MAX_PINNED_SESSIONS = 30

export interface PinnedSessionRef {
  readonly sessionId: string
  readonly botId: string
  readonly pinnedAt: number
}

export interface SessionViewPrefs {
  readonly groupBy: SessionGroupBy
  readonly sortBy: SessionSortBy
  readonly unreadOnly: boolean
  readonly hideScheduledRuns: boolean
  readonly compactList: boolean
  readonly showBotAvatar: boolean
  readonly manualOrder: readonly string[]
  readonly filterBotId: string | null
}

export const DEFAULT_SESSION_VIEW_PREFS: SessionViewPrefs = {
  groupBy: 'off',
  sortBy: 'updated_at',
  unreadOnly: false,
  hideScheduledRuns: false,
  compactList: true,
  showBotAvatar: false,
  manualOrder: [],
  filterBotId: null,
}

export interface SidebarSessionItem {
  readonly id: string
  readonly botId: string
  readonly updatedAt: number
  readonly lastPromptedAt?: number
  readonly unread?: boolean
  readonly projectKey?: string | null
  readonly stateKey?: string | null
  readonly typeKey?: string | null
}

export interface SessionListSection<T extends SidebarSessionItem = SidebarSessionItem> {
  readonly key: string
  readonly items: readonly T[]
}

export interface SessionListProjection<T extends SidebarSessionItem = SidebarSessionItem> {
  readonly pinned: readonly T[]
  readonly sessions: readonly T[]
  readonly sections: readonly SessionListSection<T>[]
  /** Pinned refs not present in the loaded sessions list (candidates for targeted hydration). */
  readonly missingPinnedRefs: readonly PinnedSessionRef[]
}

export interface ProjectSessionListOptions {
  /** When true, pinned sessions remain visible even when `unreadOnly` is active. Defaults to false. */
  readonly keepPinnedWhenUnreadOnly?: boolean
}

export interface PinSessionResult {
  readonly pinned: readonly PinnedSessionRef[]
  readonly changed: boolean
  readonly reachedLimit: boolean
}

export interface ManualReorderResult {
  readonly sortBy: 'manual'
  readonly manualOrder: readonly string[]
}

export function normalizePinnedSessions(
  pinned: readonly PinnedSessionRef[],
  maxPinned = MAX_PINNED_SESSIONS,
): PinnedSessionRef[] {
  const seen = new Set<string>()
  const result: PinnedSessionRef[] = []

  for (const entry of pinned) {
    const sessionId = entry.sessionId.trim()
    const botId = entry.botId.trim()
    if (!sessionId || !botId || seen.has(sessionId)) continue
    seen.add(sessionId)
    result.push({
      sessionId,
      botId,
      pinnedAt: Number.isFinite(entry.pinnedAt) ? entry.pinnedAt : 0,
    })
    if (result.length >= maxPinned) break
  }

  return result
}

export function pinSession(
  pinned: readonly PinnedSessionRef[],
  ref: PinnedSessionRef,
  options: { maxPinned?: number; atIndex?: number } = {},
): PinSessionResult {
  const maxPinned = options.maxPinned ?? MAX_PINNED_SESSIONS
  const normalized = normalizePinnedSessions(pinned, maxPinned)
  const sessionId = ref.sessionId.trim()
  const botId = ref.botId.trim()
  if (!sessionId || !botId) {
    return { pinned: normalized, changed: false, reachedLimit: false }
  }

  const existingIndex = normalized.findIndex((item) => item.sessionId === sessionId)
  if (existingIndex !== -1) {
    if (options.atIndex === undefined || options.atIndex === existingIndex) {
      return { pinned: normalized, changed: false, reachedLimit: false }
    }
    const moved = arrayMove(normalized, existingIndex, options.atIndex)
    return { pinned: moved, changed: true, reachedLimit: false }
  }

  if (normalized.length >= maxPinned) {
    return { pinned: normalized, changed: false, reachedLimit: true }
  }

  const nextEntry: PinnedSessionRef = {
    sessionId,
    botId,
    pinnedAt: Number.isFinite(ref.pinnedAt) ? ref.pinnedAt : Date.now(),
  }

  const next = [...normalized]
  if (options.atIndex === undefined || options.atIndex < 0 || options.atIndex >= next.length) {
    next.unshift(nextEntry)
  } else {
    next.splice(options.atIndex, 0, nextEntry)
  }

  return { pinned: next, changed: true, reachedLimit: false }
}

export function unpinSession(
  pinned: readonly PinnedSessionRef[],
  sessionId: string,
): { readonly pinned: readonly PinnedSessionRef[]; readonly changed: boolean } {
  const sid = sessionId.trim()
  const next = pinned.filter((item) => item.sessionId !== sid)
  return { pinned: next, changed: next.length !== pinned.length }
}

export function togglePinSession(
  pinned: readonly PinnedSessionRef[],
  ref: PinnedSessionRef,
  options: { maxPinned?: number } = {},
): PinSessionResult {
  const sid = ref.sessionId.trim()
  if (pinned.some((item) => item.sessionId === sid)) {
    const res = unpinSession(pinned, sid)
    return { pinned: res.pinned, changed: res.changed, reachedLimit: false }
  }
  return pinSession(pinned, ref, options)
}

export function reorderPinnedSessions(
  pinned: readonly PinnedSessionRef[],
  fromIndex: number,
  toIndex: number,
): PinnedSessionRef[] {
  return arrayMove(pinned, fromIndex, toIndex)
}

export function removePinnedByBotId(
  pinned: readonly PinnedSessionRef[],
  botId: string,
): { readonly pinned: readonly PinnedSessionRef[]; readonly changed: boolean } {
  const bid = botId.trim()
  const next = pinned.filter((item) => item.botId !== bid)
  return { pinned: next, changed: next.length !== pinned.length }
}

export function prunePinnedByBotIds(
  pinned: readonly PinnedSessionRef[],
  validBotIds: ReadonlySet<string>,
): { readonly pinned: readonly PinnedSessionRef[]; readonly changed: boolean } {
  const next = pinned.filter((item) => validBotIds.has(item.botId))
  return { pinned: next, changed: next.length !== pinned.length }
}

export function removePinnedBySessionIds(
  pinned: readonly PinnedSessionRef[],
  sessionIds: ReadonlySet<string>,
): { readonly pinned: readonly PinnedSessionRef[]; readonly changed: boolean } {
  if (sessionIds.size === 0) return { pinned, changed: false }
  const next = pinned.filter((item) => !sessionIds.has(item.sessionId))
  return { pinned: next, changed: next.length !== pinned.length }
}

/**
 * Reorders sessions in the `Sessions` section.
 * If the current sort mode is not `manual`, freezes the visible screen order first,
 * applies the move, and transitions `sortBy` to `manual`.
 */
export function reorderSessionsWithManualFallback(
  visibleSessionIds: readonly string[],
  currentManualOrder: readonly string[],
  currentSortBy: SessionSortBy,
  fromIndex: number,
  toIndex: number,
): ManualReorderResult {
  const visibleSet = new Set(visibleSessionIds)
  const baseVisible = [...visibleSessionIds]
  const movedVisible = arrayMove(baseVisible, fromIndex, toIndex)

  const trailingHidden =
    currentSortBy === 'manual'
      ? currentManualOrder.filter((id) => !visibleSet.has(id))
      : []

  const seen = new Set<string>()
  const manualOrder: string[] = []
  for (const id of [...movedVisible, ...trailingHidden]) {
    if (!id || seen.has(id)) continue
    seen.add(id)
    manualOrder.push(id)
  }

  return {
    sortBy: 'manual',
    manualOrder,
  }
}

function resolveGroupKey(item: SidebarSessionItem, groupBy: SessionGroupBy): string {
  switch (groupBy) {
    case 'off':
      return 'all'
    case 'project':
      return item.projectKey?.trim() || 'none'
    case 'state':
      return item.stateKey?.trim() || 'idle'
    case 'type':
      return item.typeKey?.trim() || 'web'
    case 'bot':
      return item.botId
  }
}

function sortSessions<T extends SidebarSessionItem>(
  items: readonly T[],
  sortBy: SessionSortBy,
  manualOrder: readonly string[],
): T[] {
  const list = [...items]
  if (sortBy === 'updated_at') {
    list.sort((a, b) => b.updatedAt - a.updatedAt || a.id.localeCompare(b.id))
    return list
  }

  if (sortBy === 'last_prompted') {
    list.sort((a, b) => {
      const aPrompt = a.lastPromptedAt ?? a.updatedAt
      const bPrompt = b.lastPromptedAt ?? b.updatedAt
      return bPrompt - aPrompt || b.updatedAt - a.updatedAt || a.id.localeCompare(b.id)
    })
    return list
  }

  const orderIndex = new Map<string, number>()
  for (let i = 0; i < manualOrder.length; i += 1) {
    const id = manualOrder[i]
    if (id !== undefined && !orderIndex.has(id)) {
      orderIndex.set(id, i)
    }
  }

  list.sort((a, b) => {
    const ai = orderIndex.get(a.id)
    const bi = orderIndex.get(b.id)
    if (ai !== undefined && bi !== undefined) return ai - bi
    // Sessions not yet in manualOrder (e.g. newly arrived) float to the top by updatedAt DESC.
    if (ai === undefined && bi !== undefined) return -1
    if (ai !== undefined && bi === undefined) return 1
    return b.updatedAt - a.updatedAt || a.id.localeCompare(b.id)
  })
  return list
}

/**
 * Projects a flat list of sessions into top-level `Pinned` + grouped/sorted `Sessions`,
 * and identifies pinned refs missing from the currently loaded sessions for lazy hydration.
 */
export function projectSessionList<T extends SidebarSessionItem>(
  sessions: readonly T[],
  pinned: readonly PinnedSessionRef[],
  prefs: Pick<SessionViewPrefs, 'groupBy' | 'sortBy' | 'unreadOnly' | 'hideScheduledRuns' | 'manualOrder' | 'filterBotId'>,
  options: ProjectSessionListOptions = {},
): SessionListProjection<T> {
  const byId = new Map<string, T>()
  for (const item of sessions) {
    if (!byId.has(item.id)) {
      byId.set(item.id, item)
    }
  }

  const normalizedPinned = normalizePinnedSessions(pinned)
  const pinnedIdSet = new Set(normalizedPinned.map((ref) => ref.sessionId))

  const filterBotId = prefs.filterBotId?.trim() || null

  const pinnedItems: T[] = []
  const missingPinnedRefs: PinnedSessionRef[] = []

  for (const ref of normalizedPinned) {
    if (filterBotId && ref.botId !== filterBotId) continue
    const found = byId.get(ref.sessionId)
    if (!found) {
      missingPinnedRefs.push(ref)
      continue
    }
    if (prefs.hideScheduledRuns && found.typeKey === 'scheduled') continue
    if (prefs.unreadOnly && !options.keepPinnedWhenUnreadOnly && !found.unread) {
      continue
    }
    pinnedItems.push(found)
  }

  const unpinnedFiltered: T[] = []
  for (const item of byId.values()) {
    if (pinnedIdSet.has(item.id)) continue
    if (filterBotId && item.botId !== filterBotId) continue
    if (prefs.hideScheduledRuns && item.typeKey === 'scheduled') continue
    if (prefs.unreadOnly && !item.unread) continue
    unpinnedFiltered.push(item)
  }

  const sortedUnpinned = sortSessions(unpinnedFiltered, prefs.sortBy, prefs.manualOrder)

  const sections: SessionListSection<T>[] = []
  if (prefs.groupBy === 'off') {
    if (sortedUnpinned.length > 0) {
      sections.push({ key: 'all', items: sortedUnpinned })
    }
  } else {
    const grouped = new Map<string, T[]>()
    for (const item of sortedUnpinned) {
      const key = resolveGroupKey(item, prefs.groupBy)
      const bucket = grouped.get(key)
      if (bucket) {
        bucket.push(item)
      } else {
        grouped.set(key, [item])
      }
    }
    for (const [key, items] of grouped) {
      sections.push({ key, items })
    }
  }

  return {
    pinned: pinnedItems,
    sessions: sortedUnpinned,
    sections,
    missingPinnedRefs,
  }
}
