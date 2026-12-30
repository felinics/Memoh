import { useEffect, useState, useSyncExternalStore } from 'react'
import { useQuery, useQueryClient } from '@tanstack/react-query'
import {
  MAX_PINNED_SESSIONS,
  createGroupWithBot,
  mergeBotsIntoGroup,
  moveBotToGroup,
  moveBotToUnassigned,
  pinSession as pinSessionPure,
  projectBotGroups,
  pruneBotGroups,
  prunePinnedByBotIds,
  removeBotFromGroups,
  removePinnedByBotId,
  removePinnedBySessionIds,
  renameBotGroup,
  reorderBotGroups,
  reorderBotInGroup,
  reorderPinnedSessions,
  reorderSessionsWithManualFallback,
  toggleBotGroupCollapsed,
  togglePinSession as togglePinSessionPure,
  ungroupBotGroup,
  unpinSession as unpinSessionPure,
  type BotGroup,
  type BotGroupsProjection,
  type CreateBotGroupOptions,
  type PinSessionResult,
  type PinnedSessionRef,
  type SessionGroupBy,
  type SessionSortBy,
  type SessionViewPrefs,
} from '@memohai/core/sidebar'
import { QUERY_KEY_HEADS } from '../sync/query-keys'
import {
  getBrowserHost,
  getNotificationPermission,
  isNotificationSupported,
  requestNotificationPermission,
  type BrowserNotificationPermission,
} from '@/infra/browser-host'
import {
  authKeys,
  fetchCurrentUser,
  fetchDataPlaneUser,
  type DataPlaneUserResult,
  type PlatformUserProfile,
} from '../account/auth.queries'
import { safeSessionRemove } from '@/infra/tab-storage'
import { registerSessionResetHook, TAB_STARTER_PROMPTS_KEY } from '../sync/auth-session'
import { getCurrentTeamId, useCurrentTeamId } from '../transport/client'
import { legacyUpgrade } from '../edition-extensions'
import {
  DEFAULT_USER_PREFERENCES,
  DEFAULT_WORKSPACE_PREFERENCES,
  buildUserPrefsKey,
  buildWorkspacePrefsKey,
  getPreferencesRepository,
} from './local-repository'
import {
  DEFAULT_COMPOSER_SEND_KEY,
  DEFAULT_MERMAID_THEME,
  DEFAULT_SHIKI_THEME_DARK,
  DEFAULT_SHIKI_THEME_LIGHT,
  type ComposerSendKey,
  type MermaidTheme,
} from './appearance-helpers'
import type {
  PreferencesRepository,
  PreferencesScope,
  SidebarSectionId,
  UserPreferencesV1,
  WorkspacePreferencesV1,
} from './types'

interface StoreBinding<T> {
  readonly subscribe: (listener: () => void) => () => void
  readonly getSnapshot: () => T
}

const workspaceStoreCache = new WeakMap<
  PreferencesRepository,
  Map<string, StoreBinding<WorkspacePreferencesV1>>
>()

const userStoreCache = new WeakMap<
  PreferencesRepository,
  Map<string, StoreBinding<UserPreferencesV1>>
>()

function getServerWorkspacePreferences(): WorkspacePreferencesV1 {
  return DEFAULT_WORKSPACE_PREFERENCES
}

function getServerUserPreferences(): UserPreferencesV1 {
  return DEFAULT_USER_PREFERENCES
}

function getWorkspaceStoreBinding(
  repo: PreferencesRepository,
  scope: PreferencesScope,
): StoreBinding<WorkspacePreferencesV1> {
  const scopeKey = buildWorkspacePrefsKey(scope)
  let byKey = workspaceStoreCache.get(repo)
  if (!byKey) {
    byKey = new Map()
    workspaceStoreCache.set(repo, byKey)
  }
  let binding = byKey.get(scopeKey)
  if (!binding) {
    const stableScope: PreferencesScope = {
      edition: scope.edition,
      userId: scope.userId,
      teamId: scope.teamId,
    }
    legacyUpgrade().migrateWorkspacePreferences(stableScope, repo)
    binding = {
      subscribe: (listener) => repo.subscribeWorkspacePreferences(stableScope, listener),
      getSnapshot: () => repo.getWorkspacePreferences(stableScope),
    }
    byKey.set(scopeKey, binding)
  }
  return binding
}

function getUserStoreBinding(
  repo: PreferencesRepository,
  scope: Pick<PreferencesScope, 'edition' | 'userId'>,
): StoreBinding<UserPreferencesV1> {
  const scopeKey = buildUserPrefsKey(scope)
  let byKey = userStoreCache.get(repo)
  if (!byKey) {
    byKey = new Map()
    userStoreCache.set(repo, byKey)
  }
  let binding = byKey.get(scopeKey)
  if (!binding) {
    const stableScope: Pick<PreferencesScope, 'edition' | 'userId'> = {
      edition: scope.edition,
      userId: scope.userId,
    }
    legacyUpgrade().migrateUserPreferences(stableScope, repo)
    binding = {
      subscribe: (listener) => repo.subscribeUserPreferences(stableScope, listener),
      getSnapshot: () => repo.getUserPreferences(stableScope),
    }
    byKey.set(scopeKey, binding)
  }
  return binding
}

let lastKnownUserId = 'local'

export function setActivePreferencesUserId(userId: string): void {
  const trimmed = userId.trim()
  if (trimmed) {
    lastKnownUserId = trimmed
  }
}

registerSessionResetHook('preferences-v15-user-scope', () => {
  lastKnownUserId = 'local'
})

export function resolveCurrentPreferencesScope(
  overrides: Partial<PreferencesScope> = {},
): PreferencesScope {
  const edition = overrides.edition ?? getBrowserHost().getRuntimeConfig().edition
  const userId = overrides.userId?.trim() || lastKnownUserId || 'local'
  const rawTeamId = overrides.teamId !== undefined ? overrides.teamId : getCurrentTeamId()
  const teamId = rawTeamId.trim() || 'default'
  const scope: PreferencesScope = { edition, userId, teamId }
  legacyUpgrade().migrateUserPreferences(scope, getPreferencesRepository())
  return scope
}

export function usePreferencesScope(overrides: Partial<PreferencesScope> = {}): PreferencesScope {
  const { teamId: currentTeamId } = useCurrentTeamId()
  const effectiveTeamId = overrides.teamId ?? currentTeamId
  const { data: platformUser } = useQuery<PlatformUserProfile>({
    queryKey: authKeys.me(),
    queryFn: ({ signal }) => fetchCurrentUser(signal),
    enabled: false,
  })
  const { data: dataPlaneUser } = useQuery<DataPlaneUserResult>({
    queryKey: authKeys.dataPlaneMe(effectiveTeamId),
    queryFn: ({ signal }) => fetchDataPlaneUser(signal, effectiveTeamId),
    enabled: false,
  })

  const resolvedUserId =
    overrides.userId?.trim()
    || platformUser?.id?.trim()
    || dataPlaneUser?.id?.trim()
    || lastKnownUserId
    || 'local'

  useEffect(() => {
    if (resolvedUserId !== 'local') {
      setActivePreferencesUserId(resolvedUserId)
    }
  }, [resolvedUserId])

  return resolveCurrentPreferencesScope({
    edition: overrides.edition,
    userId: resolvedUserId,
    teamId: overrides.teamId ?? currentTeamId,
  })
}

export function buildSessionGroupCollapseKey(
  groupBy: SessionGroupBy,
  sectionKey: string,
): string {
  return `${groupBy}:${sectionKey.trim()}`
}

/**
 * Deterministic cleanup called on bot deletion success.
 * Removes the deleted bot from custom groups (dissolving empty groups), clears its pinned sessions,
 * and drops any stale collapsed bot-group session key.
 */
export function removeBotFromPreferences(
  botId: string,
  scopeOverrides: Partial<PreferencesScope> = {},
): void {
  const bid = botId.trim()
  if (!bid) return
  const scope = resolveCurrentPreferencesScope(scopeOverrides)
  const repo = getPreferencesRepository()
  const botCollapseKey = buildSessionGroupCollapseKey('bot', bid)
  repo.setWorkspacePreferences(scope, (current) => {
    const groupRes = removeBotFromGroups(current.botGroups.groups, bid)
    const nextLooseBotOrder = current.botGroups.looseBotOrder.filter((id) => id !== bid)
    const looseOrderChanged = nextLooseBotOrder.length !== current.botGroups.looseBotOrder.length
    const pinRes = removePinnedByBotId(current.sessions.pinned, bid)
    const nextFilterBotId =
      current.sessions.viewPrefs.filterBotId === bid
        ? null
        : current.sessions.viewPrefs.filterBotId
    const nextCollapsedSessionGroups = current.sidebar.collapsedSessionGroups.filter(
      (key) => key !== botCollapseKey,
    )
    const collapseChanged =
      nextCollapsedSessionGroups.length !== current.sidebar.collapsedSessionGroups.length
    if (
      !groupRes.changed
      && !looseOrderChanged
      && !pinRes.changed
      && !collapseChanged
      && nextFilterBotId === current.sessions.viewPrefs.filterBotId
    ) {
      return current
    }
    return {
      ...current,
      botGroups: {
        groups: groupRes.groups,
        looseBotOrder: nextLooseBotOrder,
      },
      sessions: {
        pinned: pinRes.pinned,
        viewPrefs: {
          ...current.sessions.viewPrefs,
          filterBotId: nextFilterBotId,
        },
      },
      sidebar: collapseChanged
        ? { ...current.sidebar, collapsedSessionGroups: nextCollapsedSessionGroups }
        : current.sidebar,
    }
  })
}

/**
 * Deterministic cleanup called on session deletion success.
 */
export function removeSessionFromPreferences(
  sessionId: string,
  scopeOverrides: Partial<PreferencesScope> = {},
): void {
  const sid = sessionId.trim()
  if (!sid) return
  const scope = resolveCurrentPreferencesScope(scopeOverrides)
  const repo = getPreferencesRepository()
  repo.setWorkspacePreferences(scope, (current) => {
    const pinRes = unpinSessionPure(current.sessions.pinned, sid)
    const nextManualOrder = current.sessions.viewPrefs.manualOrder.filter((id) => id !== sid)
    const manualChanged = nextManualOrder.length !== current.sessions.viewPrefs.manualOrder.length
    if (!pinRes.changed && !manualChanged) return current
    return {
      ...current,
      sessions: {
        pinned: pinRes.pinned,
        viewPrefs: manualChanged
          ? { ...current.sessions.viewPrefs, manualOrder: nextManualOrder }
          : current.sessions.viewPrefs,
      },
    }
  })
}

/**
 * Prunes pinned sessions that were authoritatively confirmed deleted (404/403).
 */
export function pruneMissingPinnedSessions(
  sessionIds: Iterable<string>,
  scopeOverrides: Partial<PreferencesScope> = {},
): void {
  const idSet = new Set<string>()
  for (const raw of sessionIds) {
    const trimmed = raw.trim()
    if (trimmed) idSet.add(trimmed)
  }
  if (idSet.size === 0) return

  const scope = resolveCurrentPreferencesScope(scopeOverrides)
  const repo = getPreferencesRepository()
  repo.setWorkspacePreferences(scope, (current) => {
    const pinRes = removePinnedBySessionIds(current.sessions.pinned, idSet)
    if (!pinRes.changed) return current
    return {
      ...current,
      sessions: {
        ...current.sessions,
        pinned: pinRes.pinned,
      },
    }
  })
}

export interface UseBotGroupsOptions {
  readonly scope?: Partial<PreferencesScope>
  /** Authoritative full bot list; when provided with `isAuthoritative: true`, enables lazy pruning. */
  readonly authoritativeBotIds?: readonly string[]
  readonly isAuthoritative?: boolean
}

export function useBotGroups(options: UseBotGroupsOptions = {}) {
  const scope = usePreferencesScope(options.scope)
  const repo = getPreferencesRepository()
  const store = getWorkspaceStoreBinding(repo, scope)

  const workspacePrefs = useSyncExternalStore(
    store.subscribe,
    store.getSnapshot,
    getServerWorkspacePreferences,
  )

  const groups = workspacePrefs.botGroups.groups
  const looseBotOrder = workspacePrefs.botGroups.looseBotOrder

  // Lazy pruning against authoritative full bot list (syncing external localStorage).
  const { edition, userId, teamId } = scope
  const hasAuthoritativeList = Boolean(options.isAuthoritative && options.authoritativeBotIds)
  const authoritativeBotIdsKey = options.authoritativeBotIds
    ? options.authoritativeBotIds.join(',')
    : ''

  useEffect(() => {
    if (!hasAuthoritativeList) return
    const validSet = new Set(
      authoritativeBotIdsKey ? authoritativeBotIdsKey.split(',').filter(Boolean) : [],
    )
    const effectScope: PreferencesScope = { edition, userId, teamId }
    const current = repo.getWorkspacePreferences(effectScope)
    const groupRes = pruneBotGroups(current.botGroups.groups, validSet)
    const hasStaleLooseBot = current.botGroups.looseBotOrder.some((id) => !validSet.has(id))
    const pinRes = prunePinnedByBotIds(current.sessions.pinned, validSet)
    const hasStaleBotCollapse = current.sidebar.collapsedSessionGroups.some(
      (key) => key.startsWith('bot:') && !validSet.has(key.slice(4)),
    )
    if (
      !groupRes.changed
      && !hasStaleLooseBot
      && !pinRes.changed
      && !hasStaleBotCollapse
    ) {
      return
    }

    repo.setWorkspacePreferences(effectScope, (latest) => {
      const latestGroupRes = pruneBotGroups(latest.botGroups.groups, validSet)
      const nextLooseBotOrder = latest.botGroups.looseBotOrder.filter((id) => validSet.has(id))
      const looseOrderChanged = nextLooseBotOrder.length !== latest.botGroups.looseBotOrder.length
      const latestPinRes = prunePinnedByBotIds(latest.sessions.pinned, validSet)
      const nextCollapsedSessionGroups = latest.sidebar.collapsedSessionGroups.filter(
        (key) => !key.startsWith('bot:') || validSet.has(key.slice(4)),
      )
      const collapseChanged =
        nextCollapsedSessionGroups.length !== latest.sidebar.collapsedSessionGroups.length
      if (
        !latestGroupRes.changed
        && !looseOrderChanged
        && !latestPinRes.changed
        && !collapseChanged
      ) {
        return latest
      }
      return {
        ...latest,
        botGroups: {
          groups: latestGroupRes.groups,
          looseBotOrder: nextLooseBotOrder,
        },
        sessions: {
          ...latest.sessions,
          pinned: latestPinRes.pinned,
        },
        sidebar: collapseChanged
          ? { ...latest.sidebar, collapsedSessionGroups: nextCollapsedSessionGroups }
          : latest.sidebar,
      }
    })
  }, [hasAuthoritativeList, authoritativeBotIdsKey, repo, edition, userId, teamId])

  const updateGroups = (updater: (current: readonly BotGroup[]) => readonly BotGroup[]) => {
    repo.setWorkspacePreferences(scope, (current) => {
      const nextGroups = updater(current.botGroups.groups)
      if (nextGroups === current.botGroups.groups) return current
      return {
        ...current,
        botGroups: {
          ...current.botGroups,
          groups: nextGroups,
        },
      }
    })
  }

  return {
    groups,
    looseBotOrder,
    setLooseBotOrder(nextOrder: readonly string[]) {
      repo.setWorkspacePreferences(scope, (current) => {
        const prev = current.botGroups.looseBotOrder
        if (prev.length === nextOrder.length && prev.every((id, index) => id === nextOrder[index])) {
          return current
        }
        return {
          ...current,
          botGroups: {
            ...current.botGroups,
            looseBotOrder: [...nextOrder],
          },
        }
      })
    },
    project(orderedBotIds: readonly string[]): BotGroupsProjection {
      return projectBotGroups(groups, orderedBotIds)
    },
    setGroups(nextGroups: readonly BotGroup[]) {
      updateGroups(() => nextGroups)
    },
    mergeBots(sourceBotId: string, targetBotId: string, opts: CreateBotGroupOptions) {
      updateGroups((current) => mergeBotsIntoGroup(current, sourceBotId, targetBotId, opts))
    },
    createGroup(botId: string, opts: CreateBotGroupOptions) {
      updateGroups((current) => createGroupWithBot(current, botId, opts))
    },
    moveBotToGroup(botId: string, targetGroupId: string, targetIndex?: number) {
      updateGroups((current) => moveBotToGroup(current, botId, targetGroupId, targetIndex))
    },
    moveBotToUnassigned(botId: string) {
      updateGroups((current) => moveBotToUnassigned(current, botId))
    },
    renameGroup(groupId: string, name: string) {
      updateGroups((current) => renameBotGroup(current, groupId, name))
    },
    reorderGroups(fromIndex: number, toIndex: number) {
      updateGroups((current) => reorderBotGroups(current, fromIndex, toIndex))
    },
    reorderBotInGroup(groupId: string, fromIndex: number, toIndex: number) {
      updateGroups((current) => reorderBotInGroup(current, groupId, fromIndex, toIndex))
    },
    ungroup(groupId: string) {
      updateGroups((current) => ungroupBotGroup(current, groupId))
    },
    toggleCollapsed(groupId: string, collapsed?: boolean) {
      updateGroups((current) => toggleBotGroupCollapsed(current, groupId, collapsed))
    },
    prune(validBotIds: ReadonlySet<string>) {
      updateGroups((current) => {
        const res = pruneBotGroups(current, validBotIds)
        return res.changed ? res.groups : current
      })
    },
    removeBot(botId: string) {
      removeBotFromPreferences(botId, scope)
    },
  }
}

export interface UseSessionPreferencesOptions {
  readonly scope?: Partial<PreferencesScope>
}

export function useSessionPreferences(options: UseSessionPreferencesOptions = {}) {
  const scope = usePreferencesScope(options.scope)
  const repo = getPreferencesRepository()
  const store = getWorkspaceStoreBinding(repo, scope)

  const workspacePrefs = useSyncExternalStore(
    store.subscribe,
    store.getSnapshot,
    getServerWorkspacePreferences,
  )

  const { pinned, viewPrefs } = workspacePrefs.sessions

  const updateViewPrefs = (patch: Partial<SessionViewPrefs>) => {
    repo.setWorkspacePreferences(scope, (current) => {
      const prev = current.sessions.viewPrefs
      const nextViewPrefs: SessionViewPrefs = {
        ...prev,
        ...patch,
      }
      if (
        nextViewPrefs.groupBy === prev.groupBy
        && nextViewPrefs.sortBy === prev.sortBy
        && nextViewPrefs.unreadOnly === prev.unreadOnly
        && nextViewPrefs.hideScheduledRuns === prev.hideScheduledRuns
        && nextViewPrefs.compactList === prev.compactList
        && nextViewPrefs.showBotAvatar === prev.showBotAvatar
        && nextViewPrefs.filterBotId === prev.filterBotId
        && nextViewPrefs.manualOrder === prev.manualOrder
      ) {
        return current
      }
      return {
        ...current,
        sessions: {
          ...current.sessions,
          viewPrefs: nextViewPrefs,
        },
      }
    })
  }

  return {
    pinned,
    viewPrefs,
    maxPinned: MAX_PINNED_SESSIONS,
    pinSession(
      ref: Omit<PinnedSessionRef, 'pinnedAt'> & { pinnedAt?: number },
      opts?: { atIndex?: number },
    ): PinSessionResult {
      let result: PinSessionResult = { pinned, changed: false, reachedLimit: false }
      repo.setWorkspacePreferences(scope, (current) => {
        result = pinSessionPure(
          current.sessions.pinned,
          { sessionId: ref.sessionId, botId: ref.botId, pinnedAt: ref.pinnedAt ?? Date.now() },
          { maxPinned: MAX_PINNED_SESSIONS, atIndex: opts?.atIndex },
        )
        if (!result.changed) return current
        return {
          ...current,
          sessions: {
            ...current.sessions,
            pinned: result.pinned,
          },
        }
      })
      return result
    },
    unpinSession(sessionId: string) {
      repo.setWorkspacePreferences(scope, (current) => {
        const res = unpinSessionPure(current.sessions.pinned, sessionId)
        if (!res.changed) return current
        return {
          ...current,
          sessions: {
            ...current.sessions,
            pinned: res.pinned,
          },
        }
      })
    },
    togglePinSession(
      ref: Omit<PinnedSessionRef, 'pinnedAt'> & { pinnedAt?: number },
    ): PinSessionResult {
      let result: PinSessionResult = { pinned, changed: false, reachedLimit: false }
      repo.setWorkspacePreferences(scope, (current) => {
        result = togglePinSessionPure(
          current.sessions.pinned,
          { sessionId: ref.sessionId, botId: ref.botId, pinnedAt: ref.pinnedAt ?? Date.now() },
          { maxPinned: MAX_PINNED_SESSIONS },
        )
        if (!result.changed) return current
        return {
          ...current,
          sessions: {
            ...current.sessions,
            pinned: result.pinned,
          },
        }
      })
      return result
    },
    reorderPinned(fromIndex: number, toIndex: number) {
      repo.setWorkspacePreferences(scope, (current) => {
        const nextPinned = reorderPinnedSessions(current.sessions.pinned, fromIndex, toIndex)
        if (nextPinned === current.sessions.pinned) return current
        return {
          ...current,
          sessions: {
            ...current.sessions,
            pinned: nextPinned,
          },
        }
      })
    },
    reorderSessions(visibleSessionIds: readonly string[], fromIndex: number, toIndex: number) {
      repo.setWorkspacePreferences(scope, (current) => {
        const next = reorderSessionsWithManualFallback(
          visibleSessionIds,
          current.sessions.viewPrefs.manualOrder,
          current.sessions.viewPrefs.sortBy,
          fromIndex,
          toIndex,
        )
        return {
          ...current,
          sessions: {
            ...current.sessions,
            viewPrefs: {
              ...current.sessions.viewPrefs,
              sortBy: next.sortBy,
              manualOrder: next.manualOrder,
            },
          },
        }
      })
    },
    updateViewPrefs,
    setGroupBy(groupBy: SessionGroupBy) {
      updateViewPrefs({ groupBy })
    },
    setSortBy(sortBy: SessionSortBy) {
      updateViewPrefs({ sortBy })
    },
    setUnreadOnly(unreadOnly: boolean) {
      updateViewPrefs({ unreadOnly })
    },
    setHideScheduledRuns(hideScheduledRuns: boolean) {
      updateViewPrefs({ hideScheduledRuns })
    },
    setCompactList(compactList: boolean) {
      updateViewPrefs({ compactList })
    },
    setShowBotAvatar(showBotAvatar: boolean) {
      updateViewPrefs({ showBotAvatar })
    },
    setFilterBotId(filterBotId: string | null) {
      updateViewPrefs({ filterBotId })
    },
    removePinnedSession(sessionId: string) {
      removeSessionFromPreferences(sessionId, scope)
    },
    prunePinnedSessions(sessionIds: Iterable<string>) {
      pruneMissingPinnedSessions(sessionIds, scope)
    },
  }
}

export interface UseSidebarCollapseOptions {
  readonly scope?: Partial<PreferencesScope>
}

export function useSidebarCollapse(options: UseSidebarCollapseOptions = {}) {
  const scope = usePreferencesScope(options.scope)
  const repo = getPreferencesRepository()
  const store = getWorkspaceStoreBinding(repo, scope)

  const workspacePrefs = useSyncExternalStore(
    store.subscribe,
    store.getSnapshot,
    getServerWorkspacePreferences,
  )

  const { sidebar } = workspacePrefs

  return {
    collapsedSections: sidebar.collapsedSections,
    unassignedBotsCollapsed: sidebar.unassignedBotsCollapsed,
    collapsedSessionGroups: sidebar.collapsedSessionGroups,
    isSectionCollapsed(section: SidebarSectionId): boolean {
      return sidebar.collapsedSections.includes(section)
    },
    toggleSectionCollapsed(section: SidebarSectionId, collapsed?: boolean) {
      repo.setWorkspacePreferences(scope, (current) => {
        const isCollapsed = current.sidebar.collapsedSections.includes(section)
        const nextCollapsed = collapsed ?? !isCollapsed
        if (nextCollapsed === isCollapsed) return current
        const nextSections = nextCollapsed
          ? [...current.sidebar.collapsedSections, section]
          : current.sidebar.collapsedSections.filter((item) => item !== section)
        return {
          ...current,
          sidebar: {
            ...current.sidebar,
            collapsedSections: nextSections,
          },
        }
      })
    },
    setUnassignedBotsCollapsed(collapsed: boolean) {
      repo.setWorkspacePreferences(scope, (current) => {
        if (current.sidebar.unassignedBotsCollapsed === collapsed) return current
        return {
          ...current,
          sidebar: {
            ...current.sidebar,
            unassignedBotsCollapsed: collapsed,
          },
        }
      })
    },
    toggleUnassignedBotsCollapsed(collapsed?: boolean) {
      repo.setWorkspacePreferences(scope, (current) => {
        const nextCollapsed = collapsed ?? !current.sidebar.unassignedBotsCollapsed
        if (nextCollapsed === current.sidebar.unassignedBotsCollapsed) return current
        return {
          ...current,
          sidebar: {
            ...current.sidebar,
            unassignedBotsCollapsed: nextCollapsed,
          },
        }
      })
    },
    isSessionGroupCollapsed(groupBy: SessionGroupBy, sectionKey: string): boolean {
      const key = buildSessionGroupCollapseKey(groupBy, sectionKey)
      return sidebar.collapsedSessionGroups.includes(key)
    },
    toggleSessionGroupCollapsed(
      groupBy: SessionGroupBy,
      sectionKey: string,
      collapsed?: boolean,
    ) {
      const key = buildSessionGroupCollapseKey(groupBy, sectionKey)
      if (!sectionKey.trim()) return
      repo.setWorkspacePreferences(scope, (current) => {
        const isCollapsed = current.sidebar.collapsedSessionGroups.includes(key)
        const nextCollapsed = collapsed ?? !isCollapsed
        if (nextCollapsed === isCollapsed) return current
        const nextGroups = nextCollapsed
          ? [...current.sidebar.collapsedSessionGroups, key]
          : current.sidebar.collapsedSessionGroups.filter((item) => item !== key)
        return {
          ...current,
          sidebar: {
            ...current.sidebar,
            collapsedSessionGroups: nextGroups,
          },
        }
      })
    },
  }
}

export interface UseUserPreferencesOptions {
  readonly scope?: Partial<Pick<PreferencesScope, 'edition' | 'userId'>>
}

export function useUserPreferences(options: UseUserPreferencesOptions = {}) {
  const scope = usePreferencesScope(options.scope)
  const repo = getPreferencesRepository()
  const store = getUserStoreBinding(repo, scope)

  const prefs = useSyncExternalStore(
    store.subscribe,
    store.getSnapshot,
    getServerUserPreferences,
  )

  const update = (patch: Partial<Omit<UserPreferencesV1, 'version'>>) => {
    repo.setUserPreferences(scope, (current) => ({
      ...current,
      ...patch,
      version: 1,
    }))
  }

  return {
    scope,
    preferences: prefs,
    composerSendKey: prefs.composerSendKey ?? DEFAULT_COMPOSER_SEND_KEY,
    shikiThemeLight: prefs.shikiThemeLight ?? DEFAULT_SHIKI_THEME_LIGHT,
    shikiThemeDark: prefs.shikiThemeDark ?? DEFAULT_SHIKI_THEME_DARK,
    mermaidTheme: prefs.mermaidTheme ?? DEFAULT_MERMAID_THEME,
    uiFontFamily: prefs.uiFontFamily ?? '',
    codeFontFamily: prefs.codeFontFamily ?? '',
    showExamplesEntry: prefs.showExamplesEntry ?? true,
    systemNotificationsEnabled: prefs.systemNotificationsEnabled ?? false,
    update,
    setComposerSendKey(composerSendKey: ComposerSendKey) {
      update({ composerSendKey })
    },
    setShikiThemeLight(shikiThemeLight: string) {
      update({ shikiThemeLight })
    },
    setShikiThemeDark(shikiThemeDark: string) {
      update({ shikiThemeDark })
    },
    setMermaidTheme(mermaidTheme: MermaidTheme) {
      update({ mermaidTheme })
    },
    setUiFontFamily(uiFontFamily: string) {
      update({ uiFontFamily })
    },
    setCodeFontFamily(codeFontFamily: string) {
      update({ codeFontFamily })
    },
    setShowExamplesEntry(showExamplesEntry: boolean) {
      if (!showExamplesEntry) safeSessionRemove(TAB_STARTER_PROMPTS_KEY)
      update({ showExamplesEntry })
    },
    setSystemNotificationsEnabled(systemNotificationsEnabled: boolean) {
      update({ systemNotificationsEnabled })
    },
  }
}

export function useComposerSendKey(options: UseUserPreferencesOptions = {}) {
  const { composerSendKey, setComposerSendKey } = useUserPreferences(options)
  return {
    sendKey: composerSendKey,
    setSendKey: setComposerSendKey,
  }
}

export function useNotificationSettings(options: UseUserPreferencesOptions = {}) {
  const { systemNotificationsEnabled, setSystemNotificationsEnabled } = useUserPreferences(options)
  const host = getBrowserHost()
  const isDesktop = host.kind !== 'browser'
  const supported = isDesktop || isNotificationSupported()
  const [pending, setPending] = useState(false)
  // System permission belongs to the host. Unlike the user's preference,
  // this shared capability is never persisted between launches.
  const client = useQueryClient()
  const queryKey = [QUERY_KEY_HEADS.capabilities, 'notification-permission', host.kind]
  const { data, refetch } = useQuery<BrowserNotificationPermission>({
    queryKey,
    queryFn: () => getNotificationPermission(),
    enabled: !isDesktop,
    initialData: isDesktop ? 'granted' : undefined,
    networkMode: 'always',
    refetchOnWindowFocus: 'always',
  })
  const permission = data ?? getNotificationPermission()

  useEffect(() => {
    if (isDesktop) return
    // A permission panel can take window focus without hiding the page.
    const refresh = () => { void refetch({ cancelRefetch: false }) }
    window.addEventListener('focus', refresh)
    return () => window.removeEventListener('focus', refresh)
  }, [isDesktop, refetch])

  const active =
    systemNotificationsEnabled && supported && (isDesktop || permission === 'granted')

  async function setEnabled(value: boolean): Promise<void> {
    if (!value) {
      setSystemNotificationsEnabled(false)
      return
    }
    if (!supported) return
    if (isDesktop) {
      setSystemNotificationsEnabled(true)
      return
    }
    setPending(true)
    try {
      const nextPermission = await requestNotificationPermission()
      client.setQueryData(queryKey, nextPermission)
      setSystemNotificationsEnabled(nextPermission === 'granted')
    } catch {
      setSystemNotificationsEnabled(false)
      client.setQueryData(queryKey, getNotificationPermission())
    } finally {
      setPending(false)
    }
  }

  return {
    active,
    desktop: isDesktop,
    supported,
    enabled: systemNotificationsEnabled,
    permission,
    pending,
    setEnabled,
  }
}
