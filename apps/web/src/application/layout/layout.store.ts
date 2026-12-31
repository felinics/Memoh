import {
  buildLayoutSessionKey,
  DEFAULT_OVERVIEW_TAB,
  DEFAULT_PANEL_TABS,
  isDraftSessionKey,
  LAUNCHER_TAB_ID,
  OVERVIEW_TAB_ID,
  type DynamicRightPanelTab,
  type RightPanelActiveTabId,
  type RightPanelTab,
  type RightPanelTabInput,
} from '@memohai/core/sidebar'
import { PUSH_DRAWER_DEFAULTS } from '@memohai/ui'
import { create } from 'zustand'
import { getCurrentTeamId, registerSessionResetHook, registerTeamSwitchHook } from '@/data'
import { migrateV10SidebarWidth } from '@/data/upgrade/v10-to-v15/preferences'
import { renameFileTab, retainFileEditor } from '@/embeds/file-preview/file-edit'
import {
  readTabScopedJson,
  readTabScopedRaw,
  safeLocalGet,
  safeLocalSet,
  writeTabScopedJson,
  writeTabScopedRaw,
} from '@/infra/tab-storage'

export {
  buildLayoutSessionKey,
  DEFAULT_OVERVIEW_TAB,
  DEFAULT_PANEL_TABS,
  isDraftSessionKey,
  LAUNCHER_TAB_ID,
  OVERVIEW_TAB_ID,
  type DynamicRightPanelTab,
  type RightPanelActiveTabId,
  type RightPanelTab,
  type RightPanelTabInput,
}
export type {
  BrowserRightPanelTab,
  DesktopRightPanelTab,
  FileRightPanelTab,
  FilesRightPanelTab,
  OverviewRightPanelTab,
  RightPanelTabKind,
  SessionRightPanelTab,
  TerminalRightPanelTab,
} from '@memohai/core/sidebar'

export const LAYOUT_SIDEBAR_OPEN_STORAGE_KEY = 'memoh:v15:layout:sidebar-open'
export const LAYOUT_SIDEBAR_WIDTH_STORAGE_KEY = 'memoh:v15:layout:sidebar-width'
export const LAYOUT_PANEL_WIDTH_STORAGE_KEY = 'memoh:v15:layout:panel-width'
export const LAYOUT_PANEL_STATE_STORAGE_KEY = 'memoh:v15:layout:panel-state'

const MAX_PERSISTED_PANEL_SESSIONS = 40
const { left: LEFT_DRAWER, right: RIGHT_DRAWER } = PUSH_DRAWER_DEFAULTS

interface SessionPanelState {
  readonly open?: boolean
  readonly tabs?: RightPanelTab[]
  readonly active?: RightPanelActiveTabId
}

type PanelRecords = Pick<
  LayoutState,
  'panelOpenBySession' | 'panelTabsBySession' | 'activePanelTabBySession'
>

interface PersistedPanelState {
  readonly version: 1
  readonly teamId: string
  readonly open: Record<string, boolean>
  readonly tabs: Record<string, RightPanelTab[]>
  readonly active: Record<string, RightPanelActiveTabId>
  readonly subpages: Record<string, string | null>
}

function loadStoredSidebarOpen(): boolean {
  const raw = readTabScopedRaw(LAYOUT_SIDEBAR_OPEN_STORAGE_KEY, { seed: true })
  return raw !== 'false' && raw !== '0'
}

function clampWidth(value: number, min: number, max: number): number {
  return Number.isFinite(value) ? Math.min(max, Math.max(min, Math.round(value))) : min
}

function loadStoredWidth(key: string, fallback: number, min: number, max: number): number {
  const raw = safeLocalGet(key)
  if (!raw) return fallback
  const parsed = Number(raw)
  return Number.isFinite(parsed) ? clampWidth(parsed, min, max) : fallback
}

function asRecord(value: unknown): Record<string, unknown> {
  return value && typeof value === 'object' && !Array.isArray(value)
    ? (value as Record<string, unknown>)
    : {}
}

function readTrimmed(rec: Record<string, unknown>, key: string): string {
  const val = rec[key]
  return typeof val === 'string' ? val.trim() : ''
}

function readOptString(rec: Record<string, unknown>, key: string): string | undefined {
  return typeof rec[key] === 'string' ? rec[key] : undefined
}

function stripUndefined<T extends Record<string, unknown>>(obj: T): T {
  return Object.fromEntries(
    Object.entries(obj).filter(([, value]) => value !== undefined),
  ) as T
}

function ensureOverviewFirst(tabs: readonly RightPanelTab[] | undefined): RightPanelTab[] {
  if (!tabs || tabs.length === 0) return [DEFAULT_OVERVIEW_TAB]
  return [DEFAULT_OVERVIEW_TAB, ...tabs.filter((tab) => tab.id !== OVERVIEW_TAB_ID && tab.kind !== 'overview')]
}

function resolveValidActiveTab(
  tabId: RightPanelActiveTabId,
  tabs: readonly RightPanelTab[],
): RightPanelActiveTabId {
  return tabId === OVERVIEW_TAB_ID || tabId === LAUNCHER_TAB_ID || tabs.some((tab) => tab.id === tabId)
    ? tabId
    : OVERVIEW_TAB_ID
}

function sanitizeSubpages(raw: Record<string, unknown>): Record<string, string | null> {
  const subpages: Record<string, string | null> = {}
  for (const [botId, value] of Object.entries(raw).slice(-MAX_PERSISTED_PANEL_SESSIONS)) {
    if (botId && typeof value === 'string' && value.trim()) subpages[botId] = value.trim()
  }
  return subpages
}

function createEmptyPanelRecords(): PanelRecords {
  return { panelOpenBySession: {}, panelTabsBySession: {}, activePanelTabBySession: {} }
}

function readSessionPanels(records: PanelRecords): Record<string, SessionPanelState> {
  const keys = new Set([
    ...Object.keys(records.panelOpenBySession),
    ...Object.keys(records.panelTabsBySession),
    ...Object.keys(records.activePanelTabBySession),
  ])
  const panels: Record<string, SessionPanelState> = {}
  for (const key of keys) {
    panels[key] = {
      ...(key in records.panelOpenBySession ? { open: records.panelOpenBySession[key] } : {}),
      ...(key in records.panelTabsBySession ? { tabs: records.panelTabsBySession[key] } : {}),
      ...(key in records.activePanelTabBySession ? { active: records.activePanelTabBySession[key] } : {}),
    }
  }
  return panels
}

function writeSessionPanels(panels: Record<string, SessionPanelState>, limit?: number): PanelRecords {
  const records = createEmptyPanelRecords()
  const entries = limit ? Object.entries(panels).slice(-limit) : Object.entries(panels)
  for (const [key, entry] of entries) {
    if (entry.open !== undefined) records.panelOpenBySession[key] = entry.open
    if (entry.tabs !== undefined) records.panelTabsBySession[key] = entry.tabs
    if (entry.active !== undefined) records.activePanelTabBySession[key] = entry.active
  }
  return records
}

function patchSessionPanel(
  state: PanelRecords,
  sessionKey: string,
  patch: SessionPanelState,
): Partial<PanelRecords> {
  return {
    ...(patch.open !== undefined
      ? { panelOpenBySession: { ...state.panelOpenBySession, [sessionKey]: patch.open } }
      : {}),
    ...(patch.tabs !== undefined
      ? { panelTabsBySession: { ...state.panelTabsBySession, [sessionKey]: patch.tabs } }
      : {}),
    ...(patch.active !== undefined
      ? { activePanelTabBySession: { ...state.activePanelTabBySession, [sessionKey]: patch.active } }
      : {}),
  }
}

let tabSequence = 0

function syncTabSequenceFromId(id: string): void {
  const match = /:(\d+)$/.exec(id)
  const parsed = match ? Number(match[1]) : NaN
  if (Number.isFinite(parsed) && parsed > tabSequence) tabSequence = parsed
}

function buildTabFromInput(
  input: Exclude<RightPanelTabInput, { kind: 'overview' }>,
  id: string,
): DynamicRightPanelTab {
  return stripUndefined({ ...input, id }) as DynamicRightPanelTab
}

function sanitizeStoredTab(raw: unknown): RightPanelTab | null {
  const rec = asRecord(raw)
  const id = readTrimmed(rec, 'id')
  const kind = rec.kind
  if (!id || typeof kind !== 'string') return null
  if (kind === 'overview') return DEFAULT_OVERVIEW_TAB

  const botId = readTrimmed(rec, 'botId')
  if (!botId) return null
  const title = readOptString(rec, 'title')

  switch (kind) {
    case 'session': {
      const sessionId = readTrimmed(rec, 'sessionId')
      return sessionId
        ? buildTabFromInput({
            kind,
            botId,
            sessionId,
            title,
            channelType: readOptString(rec, 'channelType'),
            readOnly: typeof rec.readOnly === 'boolean' ? rec.readOnly : undefined,
          }, id)
        : null
    }
    case 'files':
      return buildTabFromInput({ kind, botId, title, initialPath: readOptString(rec, 'initialPath') }, id)
    case 'file': {
      const path = readTrimmed(rec, 'path')
      return path ? buildTabFromInput({ kind, botId, path, title }, id) : null
    }
    case 'terminal':
    case 'desktop':
      return buildTabFromInput({ kind, botId, title }, id)
    case 'browser':
      return buildTabFromInput({
        kind,
        botId,
        title,
        url: readOptString(rec, 'url'),
        port: typeof rec.port === 'number' && Number.isFinite(rec.port) ? rec.port : undefined,
        path: readOptString(rec, 'path'),
      }, id)
    default:
      return null
  }
}

function loadStoredPanelState(): PanelRecords & { botSettingsSubpageByBot: Record<string, string | null> } {
  const empty = { ...createEmptyPanelRecords(), botSettingsSubpageByBot: {} }
  const rec = asRecord(readTabScopedJson<unknown>(LAYOUT_PANEL_STATE_STORAGE_KEY, null, { seed: true }))
  if (rec.version !== 1) return empty

  const storedTeamId = readTrimmed(rec, 'teamId')
  const currentTeamId = getCurrentTeamId()
  if (storedTeamId && currentTeamId && storedTeamId !== currentTeamId) return empty

  const rawOpen = asRecord(rec.open)
  const rawTabs = asRecord(rec.tabs)
  const rawActive = asRecord(rec.active)
  const allKeys = [
    ...new Set([...Object.keys(rawOpen), ...Object.keys(rawTabs), ...Object.keys(rawActive)]),
  ].slice(-MAX_PERSISTED_PANEL_SESSIONS)

  const panels: Record<string, SessionPanelState> = {}
  for (const key of allKeys) {
    if (!key) continue
    let tabs: RightPanelTab[] | undefined
    const rawList = rawTabs[key]
    if (Array.isArray(rawList)) {
      const seenIds = new Set<string>()
      const validTabs: RightPanelTab[] = []
      for (const item of rawList) {
        const parsed = sanitizeStoredTab(item)
        if (!parsed || seenIds.has(parsed.id)) continue
        seenIds.add(parsed.id)
        syncTabSequenceFromId(parsed.id)
        validTabs.push(parsed)
      }
      tabs = ensureOverviewFirst(validTabs)
    }
    const activeRaw = rawActive[key]
    panels[key] = {
      ...(typeof rawOpen[key] === 'boolean' ? { open: rawOpen[key] } : {}),
      ...(tabs !== undefined ? { tabs } : {}),
      ...(typeof activeRaw === 'string' && activeRaw
        ? { active: resolveValidActiveTab(activeRaw, tabs ?? DEFAULT_PANEL_TABS) }
        : {}),
    }
  }

  return { ...writeSessionPanels(panels), botSettingsSubpageByBot: sanitizeSubpages(asRecord(rec.subpages)) }
}

function persistPanelState(state: PanelRecords & Pick<LayoutState, 'botSettingsSubpageByBot'>): void {
  const panels = readSessionPanels(state)
  const subpages = sanitizeSubpages(state.botSettingsSubpageByBot)
  if (Object.keys(panels).length === 0 && Object.keys(subpages).length === 0) {
    writeTabScopedRaw(LAYOUT_PANEL_STATE_STORAGE_KEY, null, { seed: true })
    return
  }
  const trimmed = writeSessionPanels(panels, MAX_PERSISTED_PANEL_SESSIONS)
  const payload: PersistedPanelState = {
    version: 1,
    teamId: getCurrentTeamId(),
    open: trimmed.panelOpenBySession,
    tabs: trimmed.panelTabsBySession,
    active: trimmed.activePanelTabBySession,
    subpages,
  }
  writeTabScopedJson(LAYOUT_PANEL_STATE_STORAGE_KEY, payload, { seed: true })
}

function resolveTabId(input: RightPanelTabInput): string {
  if (input.kind === 'overview') return OVERVIEW_TAB_ID
  if (input.id?.trim() && input.id !== OVERVIEW_TAB_ID && input.id !== LAUNCHER_TAB_ID) {
    return input.id
  }
  if (input.kind === 'session') return `session:${input.botId}:${input.sessionId}`
  if (input.kind === 'files' || input.kind === 'desktop') return `${input.kind}:${input.botId}`
  // A path can change and the same URL can be opened in multiple tabs.
  // Keep their identities stable and independent of their contents.
  tabSequence += 1
  return `${input.kind}:${input.botId}:${tabSequence}`
}

function findMatchingTabIndex(tabs: readonly RightPanelTab[], input: RightPanelTabInput): number {
  switch (input.kind) {
    case 'overview':
      return 0
    case 'files':
      return tabs.findIndex((tab) => tab.kind === 'files' && tab.botId === input.botId)
    case 'file':
      return tabs.findIndex((tab) => tab.kind === 'file' && tab.botId === input.botId && tab.path === input.path)
    case 'session':
      return tabs.findIndex((tab) => tab.kind === 'session' && tab.botId === input.botId && tab.sessionId === input.sessionId)
    default: {
      if (input.id) {
        const byId = tabs.findIndex((tab) => tab.id === input.id)
        if (byId !== -1) return byId
      }
      return input.kind === 'desktop'
        ? tabs.findIndex((tab) => tab.kind === 'desktop' && tab.botId === input.botId)
        : -1
    }
  }
}

export interface LayoutState {
  readonly sidebarOpen: boolean
  readonly sidebarWidth: number
  readonly tabletSidebarOpen: boolean

  readonly panelWidth: number
  readonly panelOpenBySession: Record<string, boolean>
  readonly panelTabsBySession: Record<string, RightPanelTab[]>
  readonly activePanelTabBySession: Record<string, RightPanelActiveTabId>
  readonly botSettingsSubpageByBot: Record<string, string | null>

  readonly searchOpen: boolean
  readonly createBotOpen: boolean
}

export interface LayoutActions {
  toggleSidebar: () => void
  setSidebarOpen: (open: boolean) => void
  setSidebarWidth: (width: number) => void
  setTabletSidebarOpen: (open: boolean) => void

  togglePanel: (sessionKey: string) => void
  setPanelOpen: (sessionKey: string, open: boolean) => void
  setPanelWidth: (width: number) => void
  openPanelTab: (sessionKey: string, tab: RightPanelTabInput) => string | null
  renamePanelFiles: (botId: string, computerId: string, oldPath: string, newPath: string) => void
  closePanelTab: (sessionKey: string, tabId: string) => void
  setActivePanelTab: (sessionKey: string, tabId: RightPanelActiveTabId) => void
  setBotSettingsSubpage: (botId: string, subpage: string | null) => void
  clearSessionPanelState: (sessionKey: string) => void
  migrateSessionLayout: (fromKey: string, toKey: string) => void
  clearBotLayoutState: (botId: string) => void

  setSearchOpen: (open: boolean) => void
  toggleSearch: () => void
  setCreateBotOpen: (open: boolean) => void
}

export type LayoutStore = LayoutState & LayoutActions

const initialPanelState = loadStoredPanelState()

function loadInitialSidebarWidth(): number {
  migrateV10SidebarWidth(LAYOUT_SIDEBAR_WIDTH_STORAGE_KEY, LEFT_DRAWER.minWidth, LEFT_DRAWER.maxWidth)
  if (safeLocalGet(LAYOUT_SIDEBAR_WIDTH_STORAGE_KEY) === String(LEFT_DRAWER.compactWidth)) {
    return LEFT_DRAWER.compactWidth
  }
  return loadStoredWidth(
    LAYOUT_SIDEBAR_WIDTH_STORAGE_KEY,
    LEFT_DRAWER.defaultWidth,
    LEFT_DRAWER.minWidth,
    LEFT_DRAWER.maxWidth,
  )
}

export const useLayoutStore = create<LayoutStore>((set, get) => ({
  sidebarOpen: loadStoredSidebarOpen(),
  sidebarWidth: loadInitialSidebarWidth(),
  tabletSidebarOpen: false,
  panelWidth: loadStoredWidth(
    LAYOUT_PANEL_WIDTH_STORAGE_KEY,
    RIGHT_DRAWER.defaultWidth,
    RIGHT_DRAWER.minWidth,
    RIGHT_DRAWER.maxWidth,
  ),
  ...initialPanelState,
  searchOpen: false,
  createBotOpen: false,

  toggleSidebar: () => set((state) => ({ sidebarOpen: !state.sidebarOpen })),
  setSidebarOpen: (open) => set({ sidebarOpen: open }),
  setSidebarWidth: (width) => {
    const next = width === LEFT_DRAWER.compactWidth
      ? width
      : clampWidth(width, LEFT_DRAWER.minWidth, LEFT_DRAWER.maxWidth)
    safeLocalSet(LAYOUT_SIDEBAR_WIDTH_STORAGE_KEY, String(next))
    set({ sidebarWidth: next })
  },
  setTabletSidebarOpen: (open) => set({ tabletSidebarOpen: open }),

  togglePanel: (sessionKey) => {
    if (!sessionKey) return
    get().setPanelOpen(sessionKey, !get().panelOpenBySession[sessionKey])
  },

  setPanelOpen: (sessionKey, open) => {
    if (!sessionKey) return
    set((state) =>
      patchSessionPanel(
        state,
        sessionKey,
        open
          ? {
              open: true,
              tabs: ensureOverviewFirst(state.panelTabsBySession[sessionKey]),
              active: state.activePanelTabBySession[sessionKey] ?? OVERVIEW_TAB_ID,
            }
          : { open: false },
      ),
    )
  },

  setPanelWidth: (width) => {
    const next = clampWidth(width, RIGHT_DRAWER.minWidth, RIGHT_DRAWER.maxWidth)
    safeLocalSet(LAYOUT_PANEL_WIDTH_STORAGE_KEY, String(next))
    set({ panelWidth: next })
  },

  openPanelTab: (sessionKey, tab) => {
    if (!sessionKey) return null
    let focusedTabId: string = OVERVIEW_TAB_ID
    set((state) => {
      const currentTabs = ensureOverviewFirst(state.panelTabsBySession[sessionKey])
      let nextTabs = currentTabs
      if (tab.kind !== 'overview') {
        const existingIndex = findMatchingTabIndex(currentTabs, tab)
        if (existingIndex !== -1) {
          const existing = currentTabs[existingIndex]!
          focusedTabId = existing.id
          const next = { ...existing, ...buildTabFromInput(tab, existing.id) } as RightPanelTab
          if (existing.kind === 'file' && next.kind === 'file') retainFileEditor(existing, next)
          nextTabs = currentTabs.map((item, idx) => (idx === existingIndex ? next : item))
        } else {
          focusedTabId = resolveTabId(tab)
          nextTabs = [...currentTabs, buildTabFromInput(tab, focusedTabId)]
        }
      }
      return patchSessionPanel(state, sessionKey, { open: true, tabs: nextTabs, active: focusedTabId })
    })
    return focusedTabId
  },

  renamePanelFiles: (botId, computerId, oldPath, newPath) => {
    set((state) => {
      const updated: Record<string, RightPanelTab[]> = {}
      for (const [sessionKey, tabs] of Object.entries(state.panelTabsBySession)) {
        const next = tabs.map((tab) => (
          tab.kind === 'file' && tab.botId === botId
            ? renameFileTab(tab, computerId, oldPath, newPath)
            : tab
        ))
        if (next.some((tab, i) => tab !== tabs[i])) updated[sessionKey] = next
      }
      return Object.keys(updated).length
        ? { panelTabsBySession: { ...state.panelTabsBySession, ...updated } }
        : state
    })
  },

  closePanelTab: (sessionKey, tabId) => {
    if (!sessionKey || tabId === OVERVIEW_TAB_ID || tabId === LAUNCHER_TAB_ID) return
    set((state) => {
      const currentTabs = ensureOverviewFirst(state.panelTabsBySession[sessionKey])
      const closeIndex = currentTabs.findIndex((tab) => tab.id === tabId)
      if (closeIndex <= 0) return state

      const nextTabs = ensureOverviewFirst(currentTabs.filter((tab) => tab.id !== tabId))
      const currentActive = state.activePanelTabBySession[sessionKey] ?? OVERVIEW_TAB_ID
      const nextActive = currentActive === tabId
        ? (nextTabs[Math.min(closeIndex, nextTabs.length - 1)]?.id ?? OVERVIEW_TAB_ID)
        : currentActive
      return patchSessionPanel(state, sessionKey, { tabs: nextTabs, active: nextActive })
    })
  },

  setActivePanelTab: (sessionKey, tabId) => {
    if (!sessionKey) return
    set((state) => {
      const currentTabs = ensureOverviewFirst(state.panelTabsBySession[sessionKey])
      return patchSessionPanel(state, sessionKey, {
        tabs: currentTabs,
        active: resolveValidActiveTab(tabId, currentTabs),
      })
    })
  },

  setBotSettingsSubpage: (botId, subpage) => {
    if (!botId) return
    set((state) => ({
      botSettingsSubpageByBot: { ...state.botSettingsSubpageByBot, [botId]: subpage },
    }))
  },

  clearSessionPanelState: (sessionKey) => {
    if (!sessionKey) return
    set((state) => {
      const panels = readSessionPanels(state)
      if (!(sessionKey in panels)) return state
      delete panels[sessionKey]
      return writeSessionPanels(panels)
    })
  },

  migrateSessionLayout: (fromKey, toKey) => {
    if (!fromKey || !toKey || fromKey === toKey) return
    set((state) => {
      const panels = readSessionPanels(state)
      const source = panels[fromKey]
      if (!source || panels[toKey]?.tabs !== undefined) return state
      const existing = panels[toKey]
      const open = existing?.open ?? source.open
      const active = existing?.active ?? source.active
      panels[toKey] = {
        ...(open !== undefined ? { open } : {}),
        ...(source.tabs !== undefined ? { tabs: source.tabs } : {}),
        ...(active !== undefined ? { active } : {}),
      }
      delete panels[fromKey]
      return writeSessionPanels(panels)
    })
  },

  clearBotLayoutState: (botId) => {
    const bid = botId.trim()
    if (!bid) return
    const draftKey = buildLayoutSessionKey(bid, null)
    const sessionPrefix = `${bid}:`
    const isForDeletedBot = (key: string) => key === draftKey || key.startsWith(sessionPrefix)

    set((state) => {
      const nextPanels: Record<string, SessionPanelState> = {}
      for (const [key, entry] of Object.entries(readSessionPanels(state))) {
        if (isForDeletedBot(key)) continue
        if (entry.tabs) {
          const tabs = ensureOverviewFirst(
            entry.tabs.filter((tab) => tab.kind === 'overview' || tab.botId !== bid),
          )
          nextPanels[key] = {
            ...entry,
            tabs,
            ...(entry.active !== undefined ? { active: resolveValidActiveTab(entry.active, tabs) } : {}),
          }
        } else {
          nextPanels[key] = entry
        }
      }

      const nextSubpages = { ...state.botSettingsSubpageByBot }
      delete nextSubpages[bid]
      return { ...writeSessionPanels(nextPanels), botSettingsSubpageByBot: nextSubpages }
    })
  },

  setSearchOpen: (open) => set({ searchOpen: open }),
  toggleSearch: () => set((state) => ({ searchOpen: !state.searchOpen })),
  setCreateBotOpen: (open) => set({ createBotOpen: open }),
}))

useLayoutStore.subscribe((state, prev) => {
  if (state.sidebarOpen !== prev.sidebarOpen) {
    writeTabScopedRaw(LAYOUT_SIDEBAR_OPEN_STORAGE_KEY, state.sidebarOpen ? 'true' : 'false', { seed: true })
  }
  if (
    state.panelOpenBySession !== prev.panelOpenBySession
    || state.panelTabsBySession !== prev.panelTabsBySession
    || state.activePanelTabBySession !== prev.activePanelTabBySession
    || state.botSettingsSubpageByBot !== prev.botSettingsSubpageByBot
  ) {
    persistPanelState(state)
  }
})

function resetEphemeralLayoutState(): void {
  writeTabScopedRaw(LAYOUT_PANEL_STATE_STORAGE_KEY, null, { seed: true })
  useLayoutStore.setState({
    tabletSidebarOpen: false,
    searchOpen: false,
    createBotOpen: false,
    ...createEmptyPanelRecords(),
    botSettingsSubpageByBot: {},
  })
}

registerTeamSwitchHook('layout-store', ({ previousTeamId }) => {
  if (previousTeamId) resetEphemeralLayoutState()
})

registerSessionResetHook('layout-store', () => {
  resetEphemeralLayoutState()
})
