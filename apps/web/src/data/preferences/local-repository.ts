import {
  DEFAULT_SESSION_VIEW_PREFS,
  MAX_PINNED_SESSIONS,
  normalizeBotGroups,
  normalizePinnedSessions,
  type BotGroup,
  type PinnedSessionRef,
  type SessionGroupBy,
  type SessionSortBy,
  type SessionViewPrefs,
} from '@memohai/core/sidebar'
import {
  clearLocalByPrefix,
  safeLocalGet,
  safeLocalSet,
  subscribeLocalStorageKey,
} from '@/infra/tab-storage'
import {
  PREFERENCES_V15_STORAGE_PREFIX,
  registerSessionResetHook,
} from '../sync/auth-session'
import {
  isComposerSendKey,
  isMermaidTheme,
  normalizeFontFamilyInput,
} from './appearance-helpers'
import type {
  PreferencesRepository,
  PreferencesScope,
  SidebarCollapseState,
  SidebarSectionId,
  UserPreferencesV1,
  WorkspacePreferencesV1,
} from './types'

export const DEFAULT_SIDEBAR_COLLAPSE_STATE: SidebarCollapseState = {
  collapsedSections: [],
  unassignedBotsCollapsed: false,
  collapsedSessionGroups: [],
}

export const DEFAULT_WORKSPACE_PREFERENCES: WorkspacePreferencesV1 = {
  version: 1,
  botGroups: {
    groups: [],
    looseBotOrder: [],
  },
  sessions: {
    pinned: [],
    viewPrefs: DEFAULT_SESSION_VIEW_PREFS,
  },
  sidebar: DEFAULT_SIDEBAR_COLLAPSE_STATE,
}

export const DEFAULT_USER_PREFERENCES: UserPreferencesV1 = {
  version: 1,
}

const VALID_GROUP_BY: ReadonlySet<string> = new Set<SessionGroupBy>([
  'off',
  'project',
  'state',
  'type',
  'bot',
])

const VALID_SORT_BY: ReadonlySet<string> = new Set<SessionSortBy>([
  'updated_at',
  'last_prompted',
  'manual',
])

const VALID_SIDEBAR_SECTIONS: ReadonlySet<string> = new Set<SidebarSectionId>([
  'pinned',
  'sessions',
])

const MAX_COLLAPSED_SESSION_GROUPS = 200

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

export function buildWorkspacePrefsKey(scope: PreferencesScope): string {
  const userId = scope.userId.trim() || 'local'
  const teamId = scope.teamId.trim() || 'default'
  return `${PREFERENCES_V15_STORAGE_PREFIX}ws:v1:${scope.edition}:${userId}:${teamId}`
}

export function buildUserPrefsKey(scope: Pick<PreferencesScope, 'edition' | 'userId'>): string {
  const userId = scope.userId.trim() || 'local'
  return `${PREFERENCES_V15_STORAGE_PREFIX}user:v1:${scope.edition}:${userId}`
}

function parseLooseBotOrder(raw: unknown): string[] {
  if (!Array.isArray(raw)) return []
  const seen = new Set<string>()
  const result: string[] = []
  for (const item of raw) {
    if (typeof item !== 'string') continue
    const trimmed = item.trim()
    if (!trimmed || seen.has(trimmed)) continue
    seen.add(trimmed)
    result.push(trimmed)
  }
  return result
}

function parseBotGroups(raw: unknown): BotGroup[] {
  if (!Array.isArray(raw)) return []
  const candidates: BotGroup[] = []
  for (const item of raw) {
    if (!isRecord(item)) continue
    if (typeof item.id !== 'string' || typeof item.name !== 'string') continue
    const botIds = Array.isArray(item.botIds)
      ? item.botIds.filter((id): id is string => typeof id === 'string')
      : []
    candidates.push({
      id: item.id,
      name: item.name,
      botIds,
      collapsed: typeof item.collapsed === 'boolean' ? item.collapsed : undefined,
    })
  }
  return normalizeBotGroups(candidates)
}

function parsePinned(raw: unknown): PinnedSessionRef[] {
  if (!Array.isArray(raw)) return []
  const candidates: PinnedSessionRef[] = []
  for (const item of raw) {
    if (!isRecord(item)) continue
    if (typeof item.sessionId !== 'string' || typeof item.botId !== 'string') continue
    candidates.push({
      sessionId: item.sessionId,
      botId: item.botId,
      pinnedAt: typeof item.pinnedAt === 'number' && Number.isFinite(item.pinnedAt) ? item.pinnedAt : 0,
    })
  }
  return normalizePinnedSessions(candidates, MAX_PINNED_SESSIONS)
}

function parseViewPrefs(raw: unknown): SessionViewPrefs {
  if (!isRecord(raw)) return DEFAULT_SESSION_VIEW_PREFS
  const groupBy =
    typeof raw.groupBy === 'string' && VALID_GROUP_BY.has(raw.groupBy)
      ? (raw.groupBy as SessionGroupBy)
      : DEFAULT_SESSION_VIEW_PREFS.groupBy
  const sortBy =
    typeof raw.sortBy === 'string' && VALID_SORT_BY.has(raw.sortBy)
      ? (raw.sortBy as SessionSortBy)
      : DEFAULT_SESSION_VIEW_PREFS.sortBy
  const manualOrder = Array.isArray(raw.manualOrder)
    ? raw.manualOrder.filter((id): id is string => typeof id === 'string' && id.trim().length > 0)
    : []
  const filterBotId =
    typeof raw.filterBotId === 'string' && raw.filterBotId.trim().length > 0
      ? raw.filterBotId.trim()
      : null

  return {
    groupBy,
    sortBy,
    unreadOnly: typeof raw.unreadOnly === 'boolean' ? raw.unreadOnly : DEFAULT_SESSION_VIEW_PREFS.unreadOnly,
    hideScheduledRuns: raw.hideScheduledRuns === true,
    compactList: typeof raw.compactList === 'boolean' ? raw.compactList : DEFAULT_SESSION_VIEW_PREFS.compactList,
    showBotAvatar: typeof raw.showBotAvatar === 'boolean' ? raw.showBotAvatar : DEFAULT_SESSION_VIEW_PREFS.showBotAvatar,
    manualOrder,
    filterBotId,
  }
}

function normalizeSidebarCollapse(raw: unknown): SidebarCollapseState {
  if (!isRecord(raw)) return DEFAULT_SIDEBAR_COLLAPSE_STATE

  const collapsedSections: SidebarSectionId[] = []
  const seenSections = new Set<string>()
  if (Array.isArray(raw.collapsedSections)) {
    for (const item of raw.collapsedSections) {
      if (typeof item !== 'string' || !VALID_SIDEBAR_SECTIONS.has(item) || seenSections.has(item)) {
        continue
      }
      seenSections.add(item)
      collapsedSections.push(item as SidebarSectionId)
    }
  }

  const collapsedSessionGroups: string[] = []
  const seenGroups = new Set<string>()
  if (Array.isArray(raw.collapsedSessionGroups)) {
    for (const item of raw.collapsedSessionGroups) {
      if (typeof item !== 'string') continue
      const trimmed = item.trim()
      if (!trimmed || seenGroups.has(trimmed)) continue
      seenGroups.add(trimmed)
      collapsedSessionGroups.push(trimmed)
      if (collapsedSessionGroups.length >= MAX_COLLAPSED_SESSION_GROUPS) break
    }
  }

  return {
    collapsedSections,
    unassignedBotsCollapsed:
      typeof raw.unassignedBotsCollapsed === 'boolean' ? raw.unassignedBotsCollapsed : false,
    collapsedSessionGroups,
  }
}

function parseWorkspacePreferences(raw: string | null): WorkspacePreferencesV1 {
  if (!raw) return DEFAULT_WORKSPACE_PREFERENCES
  try {
    const parsed: unknown = JSON.parse(raw)
    if (!isRecord(parsed) || parsed.version !== 1) return DEFAULT_WORKSPACE_PREFERENCES
    const botGroupsRecord = isRecord(parsed.botGroups) ? parsed.botGroups : {}
    const sessionsRecord = isRecord(parsed.sessions) ? parsed.sessions : {}
    return {
      version: 1,
      botGroups: {
        groups: parseBotGroups(botGroupsRecord.groups),
        looseBotOrder: parseLooseBotOrder(botGroupsRecord.looseBotOrder),
      },
      sessions: {
        pinned: parsePinned(sessionsRecord.pinned),
        viewPrefs: parseViewPrefs(sessionsRecord.viewPrefs),
      },
      sidebar: normalizeSidebarCollapse(parsed.sidebar),
    }
  } catch {
    return DEFAULT_WORKSPACE_PREFERENCES
  }
}

function normalizeUserPreferences(raw: Record<string, unknown>): UserPreferencesV1 {
  const shikiThemeLight = typeof raw.shikiThemeLight === 'string' && raw.shikiThemeLight.trim()
    ? raw.shikiThemeLight.trim()
    : undefined
  const shikiThemeDark = typeof raw.shikiThemeDark === 'string' && raw.shikiThemeDark.trim()
    ? raw.shikiThemeDark.trim()
    : undefined
  const uiFontFamily = normalizeFontFamilyInput(raw.uiFontFamily) || undefined
  const codeFontFamily = normalizeFontFamilyInput(raw.codeFontFamily) || undefined

  return {
    version: 1,
    ...(isComposerSendKey(raw.composerSendKey) ? { composerSendKey: raw.composerSendKey } : {}),
    ...(shikiThemeLight ? { shikiThemeLight } : {}),
    ...(shikiThemeDark ? { shikiThemeDark } : {}),
    ...(isMermaidTheme(raw.mermaidTheme) ? { mermaidTheme: raw.mermaidTheme } : {}),
    ...(uiFontFamily ? { uiFontFamily } : {}),
    ...(codeFontFamily ? { codeFontFamily } : {}),
    ...(typeof raw.showExamplesEntry === 'boolean' ? { showExamplesEntry: raw.showExamplesEntry } : {}),
    ...(typeof raw.systemNotificationsEnabled === 'boolean'
      ? { systemNotificationsEnabled: raw.systemNotificationsEnabled }
      : {}),
  }
}

function parseUserPreferences(raw: string | null): UserPreferencesV1 {
  if (!raw) return DEFAULT_USER_PREFERENCES
  try {
    const parsed: unknown = JSON.parse(raw)
    if (!isRecord(parsed) || parsed.version !== 1) return DEFAULT_USER_PREFERENCES
    return normalizeUserPreferences(parsed)
  } catch {
    return DEFAULT_USER_PREFERENCES
  }
}

interface CacheEntry<T> {
  raw: string | null
  value: T
}

export class LocalPreferencesRepository implements PreferencesRepository {
  private readonly wsCache = new Map<string, CacheEntry<WorkspacePreferencesV1>>()
  private readonly userCache = new Map<string, CacheEntry<UserPreferencesV1>>()
  private readonly listeners = new Map<string, Set<() => void>>()
  private readonly storageUnsubscribers = new Map<string, () => void>()

  private emitKey(key: string): void {
    const set = this.listeners.get(key)
    if (!set) return
    for (const listener of set) {
      listener()
    }
  }

  private emitAll(): void {
    for (const set of this.listeners.values()) {
      for (const listener of set) {
        listener()
      }
    }
  }

  private subscribeKey(key: string, listener: () => void): () => void {
    let set = this.listeners.get(key)
    if (!set) {
      set = new Set()
      this.listeners.set(key, set)
      const unsubscribeStorage = subscribeLocalStorageKey(key, () => {
        this.wsCache.delete(key)
        this.userCache.delete(key)
        this.emitKey(key)
      })
      this.storageUnsubscribers.set(key, unsubscribeStorage)
    }
    set.add(listener)

    return () => {
      const currentSet = this.listeners.get(key)
      if (!currentSet) return
      currentSet.delete(listener)
      if (currentSet.size === 0) {
        this.listeners.delete(key)
        this.storageUnsubscribers.get(key)?.()
        this.storageUnsubscribers.delete(key)
      }
    }
  }

  getWorkspacePreferences(scope: PreferencesScope): WorkspacePreferencesV1 {
    const key = buildWorkspacePrefsKey(scope)
    const raw = safeLocalGet(key)
    const cached = this.wsCache.get(key)
    if (cached && cached.raw === raw) {
      return cached.value
    }
    const value = parseWorkspacePreferences(raw)
    this.wsCache.set(key, { raw, value })
    return value
  }

  setWorkspacePreferences(
    scope: PreferencesScope,
    updater: (current: WorkspacePreferencesV1) => WorkspacePreferencesV1,
  ): WorkspacePreferencesV1 {
    const key = buildWorkspacePrefsKey(scope)
    const current = this.getWorkspacePreferences(scope)
    const next = updater(current)
    if (next === current) return current
    const normalized: WorkspacePreferencesV1 = {
      version: 1,
      botGroups: {
        groups: normalizeBotGroups(next.botGroups.groups),
        looseBotOrder: parseLooseBotOrder(next.botGroups.looseBotOrder),
      },
      sessions: {
        pinned: normalizePinnedSessions(next.sessions.pinned, MAX_PINNED_SESSIONS),
        viewPrefs: next.sessions.viewPrefs,
      },
      sidebar: normalizeSidebarCollapse(next.sidebar),
    }
    const serialized = JSON.stringify(normalized)
    safeLocalSet(key, serialized)
    this.wsCache.set(key, { raw: serialized, value: normalized })
    this.emitKey(key)
    return normalized
  }

  subscribeWorkspacePreferences(scope: PreferencesScope, listener: () => void): () => void {
    return this.subscribeKey(buildWorkspacePrefsKey(scope), listener)
  }

  getUserPreferences(scope: Pick<PreferencesScope, 'edition' | 'userId'>): UserPreferencesV1 {
    const key = buildUserPrefsKey(scope)
    const raw = safeLocalGet(key)
    const cached = this.userCache.get(key)
    if (cached && cached.raw === raw) {
      return cached.value
    }
    const value = parseUserPreferences(raw)
    this.userCache.set(key, { raw, value })
    return value
  }

  setUserPreferences(
    scope: Pick<PreferencesScope, 'edition' | 'userId'>,
    updater: (current: UserPreferencesV1) => UserPreferencesV1,
  ): UserPreferencesV1 {
    const key = buildUserPrefsKey(scope)
    const current = this.getUserPreferences(scope)
    const next = updater(current)
    if (next === current) return current
    const normalized = normalizeUserPreferences(next as unknown as Record<string, unknown>)
    const serialized = JSON.stringify(normalized)
    safeLocalSet(key, serialized)
    this.userCache.set(key, { raw: serialized, value: normalized })
    this.emitKey(key)
    return normalized
  }

  subscribeUserPreferences(
    scope: Pick<PreferencesScope, 'edition' | 'userId'>,
    listener: () => void,
  ): () => void {
    return this.subscribeKey(buildUserPrefsKey(scope), listener)
  }

  clearInMemoryCache(): void {
    this.wsCache.clear()
    this.userCache.clear()
    this.emitAll()
  }

  clearAll(): void {
    clearLocalByPrefix(PREFERENCES_V15_STORAGE_PREFIX)
    this.wsCache.clear()
    this.userCache.clear()
    this.emitAll()
  }
}

export const defaultPreferencesRepository: PreferencesRepository = new LocalPreferencesRepository()

let activePreferencesRepository: PreferencesRepository = defaultPreferencesRepository

export function getPreferencesRepository(): PreferencesRepository {
  return activePreferencesRepository
}

export function setPreferencesRepository(repository: PreferencesRepository): void {
  activePreferencesRepository = repository
}

registerSessionResetHook('preferences-v15-repository', () => {
  if (activePreferencesRepository instanceof LocalPreferencesRepository) {
    activePreferencesRepository.clearInMemoryCache()
  }
})
