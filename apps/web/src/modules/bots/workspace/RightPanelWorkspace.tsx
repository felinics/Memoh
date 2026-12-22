import { Suspense, useEffect, useLayoutEffect, useRef, useState, useSyncExternalStore } from 'react'
import { useShallow } from 'zustand/react/shallow'
import { useQueryClient } from '@tanstack/react-query'
import { WorkspaceFileMenu } from '@/shared/WorkspaceFileMenu'
import {
  LAUNCHER_TAB_ID,
  OVERVIEW_TAB_ID,
  basenameOfPath,
  type DynamicRightPanelTab,
  type FileRightPanelTab,
  type RightPanelActiveTabId,
  type RightPanelTab,
  type RightPanelTabInput,
} from '@memohai/core/sidebar'
import { SettingsIcon } from '@memohai/icon/ui'
import {
  Check,
  FileText,
  FolderOpen,
  GitBranch,
  Globe,
  ImageOff,
  Layers,
  Monitor,
  Moon,
  Plus,
  SquareTerminal,
  X,
} from 'lucide-react'
import { toast } from 'sonner'
import {
  AlertDialog,
  AlertDialogAction,
  AlertDialogCancel,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
  BottomSheet,
  BottomSheetActionItem,
  BottomSheetSeparator,
  Dialog,
  DialogContent,
  DialogTitle,
  IconButton,
  MobileTopBar,
  MobileTopBarButton,
  MobileTopBarOverrideProvider,
  Spinner,
  StatusDot,
  TargetScope,
  useUiPageTarget,
  Tooltip,
  cn,
  createMobileTopBarOverrideStore,
  useIsMobileViewport,
  useMobileSheetDismiss,
  useMobileTopBarOverrideSnapshot,
  useTargetPendingBarrier,
} from '@memohai/ui'
import {
  appNeedsAttention,
  containerKeys,
  defaultFsBeaconBus,
  toBotSummary,
  useBotAppsQuery,
  useBotQuery,
  useCurrentTeamId,
  useWorkspaceSessionKey,
  useWriteContainerFsMutation,
} from '@/data'
import {
  LazyBrowserPreviewEmbed,
  LazyDesktopEmbed,
  LazyFilePreviewEmbed,
  LazyTerminalEmbed,
} from '@/embeds'
import { fileEditorFor, hasFileChanges, saveFileEditorDraft } from '@/embeds/file-preview/file-edit'
import { type Messages, useMessages } from '@/infra/i18n'
import { useMobileBackHandler } from '@/infra/mobile-back-stack'
import { BotAvatar } from '@/shared'
import { ChannelIcon } from '@/shared/icons'
import { MarkdownRenderContextProvider } from '@/shared/markdown/MarkdownBody'
import { BotSettingsView, type BotSettingsViewProps } from '../settings/BotSettingsView'
import { getBotSettingsSectionLabel } from '../settings/labels'
import { DEFAULT_BOT_SETTINGS_SECTION, type BotSettingsTab } from '../settings/types'
import {
  canManageBotPermissions,
  hasBotPermission,
  type BotPermission,
} from '../shared/permissions'
import { FileTreeLauncher, type FileTreeLauncherProps } from './FileTreeLauncher'
import { SubSessionView } from './SubSessionView'

function allowsBotPermission(
  permissions: readonly string[] | null | undefined,
  permission: BotPermission,
): boolean {
  if (!permissions || permissions.length === 0) return true
  return hasBotPermission(permissions, permission)
}

const KEEP_ALIVE_TAB_KINDS = new Set<DynamicRightPanelTab['kind']>([
  'desktop',
  'browser',
])

const MAX_CACHED_TERMINAL_BOTS = 4

interface MountedTerminalEntry {
  readonly key: string
  readonly scope: string
  readonly teamId: string
  readonly botId: string
  readonly tabId: string
  readonly sessionId: string | null
  readonly canManageBot: boolean
}

interface MountedTerminalCache {
  readonly entries: readonly MountedTerminalEntry[]
  readonly lruBots: readonly string[]
}

const EMPTY_TERMINAL_CACHE: MountedTerminalCache = { entries: [], lruBots: [] }

function reconcileTerminalCache(
  prev: MountedTerminalCache,
  params: {
    readonly scope: string
    readonly teamId: string
    readonly botId: string
    readonly sessionId: string | null
    readonly openTerminalTabIds: ReadonlySet<string>
    readonly activeTerminalTab: Extract<DynamicRightPanelTab, { kind: 'terminal' }> | null
    readonly canManageBot: boolean
  },
): MountedTerminalCache {
  const { scope, teamId, botId, sessionId, openTerminalTabIds, activeTerminalTab, canManageBot } = params
  if (!scope) {
    return prev.entries.length === 0 && prev.lruBots.length === 0 ? prev : EMPTY_TERMINAL_CACHE
  }

  const nextEntries: MountedTerminalEntry[] = []
  const seenKeys = new Set<string>()

  for (const entry of prev.entries) {
    if (entry.scope !== scope || entry.teamId !== teamId) continue
    if (botId && entry.botId === botId) {
      if (openTerminalTabIds.has(entry.tabId)) {
        const updated =
          entry.sessionId === sessionId && entry.canManageBot === canManageBot
            ? entry
            : { ...entry, sessionId, canManageBot }
        nextEntries.push(updated)
        seenKeys.add(updated.key)
        continue
      }
      if (entry.sessionId === sessionId) continue
    }
    nextEntries.push(entry)
    seenKeys.add(entry.key)
  }

  // Lazy-admit terminals only when active and visible so xterm.js never opens
  // inside display:none and background persisted tabs stay idle until visited.
  const activeTabBotId = activeTerminalTab ? (activeTerminalTab.botId || botId) : null
  if (activeTerminalTab && activeTabBotId) {
    const key = `${teamId}:${activeTabBotId}:${activeTerminalTab.id}`
    if (!seenKeys.has(key)) {
      seenKeys.add(key)
      nextEntries.push({
        key,
        scope,
        teamId,
        botId: activeTabBotId,
        tabId: activeTerminalTab.id,
        sessionId,
        canManageBot,
      })
    }
  }

  const cachedBotIds = new Set(nextEntries.map((entry) => entry.botId))
  let nextLruBots = prev.lruBots.filter((id) => cachedBotIds.has(id))
  if (activeTabBotId && cachedBotIds.has(activeTabBotId)) {
    nextLruBots = [...nextLruBots.filter((id) => id !== activeTabBotId), activeTabBotId]
  }
  if (nextLruBots.length > MAX_CACHED_TERMINAL_BOTS) {
    nextLruBots = nextLruBots.slice(nextLruBots.length - MAX_CACHED_TERMINAL_BOTS)
  }

  const allowedBots = new Set(nextLruBots)
  const boundedEntries = nextEntries.filter((entry) => allowedBots.has(entry.botId))

  const sameEntries =
    boundedEntries.length === prev.entries.length
    && boundedEntries.every((entry, idx) => entry === prev.entries[idx])
  const sameLru =
    nextLruBots.length === prev.lruBots.length
    && nextLruBots.every((id, idx) => id === prev.lruBots[idx])
  if (sameEntries && sameLru) return prev

  return { entries: boundedEntries, lruBots: nextLruBots }
}

function dropBotFromTerminalCache(prev: MountedTerminalCache, deletedBotId: string): MountedTerminalCache {
  if (!prev.entries.some((entry) => entry.botId === deletedBotId)) return prev
  return {
    entries: prev.entries.filter((entry) => entry.botId !== deletedBotId),
    lruBots: prev.lruBots.filter((id) => id !== deletedBotId),
  }
}

function dropTerminalTabsFromCache(
  prev: MountedTerminalCache,
  removedTabIds: ReadonlySet<string>,
): MountedTerminalCache {
  if (removedTabIds.size === 0 || !prev.entries.some((entry) => removedTabIds.has(entry.tabId))) {
    return prev
  }
  const entries = prev.entries.filter((entry) => !removedTabIds.has(entry.tabId))
  const remainingBots = new Set(entries.map((entry) => entry.botId))
  return {
    entries,
    lruBots: prev.lruBots.filter((id) => remainingBots.has(id)),
  }
}

export interface RightPanelWorkspaceProps {
  readonly Catalog: BotSettingsViewProps['Catalog']
  readonly botId: string
  readonly teamId?: string
  readonly sessionId?: string | null
  readonly tabs: readonly RightPanelTab[]
  readonly activeTabId: RightPanelActiveTabId
  readonly onSelectTab: (tabId: RightPanelActiveTabId) => void
  readonly onOpenTab: (tab: RightPanelTabInput) => void
  readonly onFileRenamed: FileTreeLauncherProps['onFileRenamed']
  readonly onFileDeleted?: FileTreeLauncherProps['onFileDeleted']
  readonly onCloseTab: (tabId: string) => void
  readonly botSettingsTab?: BotSettingsTab
  readonly drawerState: 'closed' | 'opening' | 'open'
  readonly onBotSettingsTabChange: (tab: BotSettingsTab) => void
  readonly onOpenSessionInMain?: (botId: string, sessionId: string, scheduleId?: string) => void
  readonly onBotDeleted?: (botId: string) => void
  readonly className?: string
}

function tabPillClass(active: boolean): string {
  return cn(
    'flex h-9 shrink-0 items-center rounded-full text-[14px] outline-none focus-visible:bg-hover-soft',
    active ? 'bg-selected text-ink' : 'text-ink-2 hover:bg-hover-soft hover:text-ink',
  )
}

function resolveTabTitle(tab: DynamicRightPanelTab, m: Messages): string {
  const explicit = tab.title?.trim()
  if (explicit) return explicit
  switch (tab.kind) {
    case 'session':
      return m.chat_untitledSession()
    case 'files':
      return m.bots_files_panelTitle()
    case 'file':
      return basenameOfPath(tab.path) || tab.path
    case 'terminal':
      return m.bots_tabs_terminal()
    case 'browser':
      return m.bots_desktop_browser()
    case 'desktop':
      return m.bots_desktop_desktop()
  }
}

function TabKindIcon({ tab }: { readonly tab: DynamicRightPanelTab }) {
  switch (tab.kind) {
    case 'session':
      if (tab.channelType) {
        return <ChannelIcon channel={tab.channelType} size={14} />
      }
      return <GitBranch size={13} className="shrink-0 text-ink-2" aria-hidden="true" />
    case 'files':
      return <FolderOpen size={13} className="shrink-0 text-ink-2" aria-hidden="true" />
    case 'file':
      return <FileText size={13} className="shrink-0 text-ink-2" aria-hidden="true" />
    case 'terminal':
      return <SquareTerminal size={13} className="shrink-0 text-ink-2" aria-hidden="true" />
    case 'browser':
      return <Globe size={13} className="shrink-0 text-ink-2" aria-hidden="true" />
    case 'desktop':
      return <Monitor size={13} className="shrink-0 text-ink-2" aria-hidden="true" />
  }
}

function EmbedFallback() {
  const m = useMessages()
  return (
    <div className="grid h-full w-full place-items-center bg-page text-[13px] text-ink-3">
      {m.common_loading()}
    </div>
  )
}

function useDirtyFileIds(tabs: readonly RightPanelTab[]) {
  const files = tabs.filter((tab) => tab.kind === 'file')
  const snapshot = useShallow((open: readonly FileRightPanelTab[]) =>
    new Set(open.filter(hasFileChanges).map((tab) => tab.id)),
  )
  return useSyncExternalStore((notify) => {
    const subscriptions = files.map((tab) => fileEditorFor(tab).subscribe(notify))
    return () => subscriptions.forEach((unsubscribe) => unsubscribe())
  }, () => snapshot(files))
}

function FileTabPane({
  botId,
  teamId,
  tab,
  isActive,
  readOnly,
}: {
  readonly botId: string
  readonly teamId?: string
  readonly tab: FileRightPanelTab
  readonly isActive: boolean
  readonly readOnly?: boolean
}) {
  const queryClient = useQueryClient()
  const { teamId: activeTeamId } = useCurrentTeamId()
  const effectiveTeamId = teamId ?? activeTeamId

  useEffect(() => {
    return defaultFsBeaconBus.subscribe(botId, (paths) => {
      if (paths === null || paths.some((p) => p === tab.path || tab.path.endsWith(p))) {
        void queryClient.invalidateQueries({
          queryKey: containerKeys.fsRead(effectiveTeamId, botId, tab.path),
        })
        void queryClient.invalidateQueries({
          queryKey: containerKeys.fsStat(effectiveTeamId, botId, tab.path),
        })
      }
    })
  }, [botId, effectiveTeamId, queryClient, tab.path])

  return (
    <Suspense fallback={<EmbedFallback />}>
      <LazyFilePreviewEmbed
        botId={botId}
        path={tab.path}
        teamId={effectiveTeamId}
        isActive={isActive}
        readOnly={readOnly}
        editor={fileEditorFor(tab)}
        className="h-full"
      />
    </Suspense>
  )
}

function desktopThumbnail(host: HTMLElement | null) {
  const frame = host?.querySelector<HTMLVideoElement | HTMLCanvasElement>('video, canvas')
  if (!frame) return
  const width = frame instanceof HTMLVideoElement ? frame.videoWidth : frame.width
  const height = frame instanceof HTMLVideoElement ? frame.videoHeight : frame.height
  if (!width || !height || (frame instanceof HTMLVideoElement && frame.readyState < 2)) return
  const thumbnail = document.createElement('canvas')
  thumbnail.width = 160
  thumbnail.height = Math.round(160 * height / width)
  const context = thumbnail.getContext('2d')
  if (!context) return
  try {
    context.drawImage(frame, 0, 0, thumbnail.width, thumbnail.height)
    return thumbnail.toDataURL('image/jpeg', 0.8)
  } catch {
    // A disconnected stream may no longer have a drawable frame.
    return undefined
  }
}

export function RightPanelWorkspace({
  Catalog,
  botId,
  teamId,
  sessionId,
  tabs,
  activeTabId,
  onSelectTab,
  onOpenTab,
  onFileRenamed,
  onFileDeleted,
  onCloseTab,
  botSettingsTab,
  drawerState,
  onBotSettingsTabChange,
  onOpenSessionInMain,
  onBotDeleted,
  className,
}: RightPanelWorkspaceProps) {
  const m = useMessages()
  const queryClient = useQueryClient()
  const writeFileMutation = useWriteContainerFsMutation()
  const isMobile = useIsMobileViewport()
  const dismissSheet = useMobileSheetDismiss()
  const [mobileTopBarStore] = useState(() => createMobileTopBarOverrideStore())
  const topBarOverride = useMobileTopBarOverrideSnapshot(isMobile ? mobileTopBarStore : null)
  const [mobileTabsOpen, setMobileTabsOpen] = useState(false)
  const dirtyTabIds = useDirtyFileIds(tabs)
  const [closingFile, setClosingFile] = useState<FileRightPanelTab | null>(null)
  const [savingClose, setSavingClose] = useState(false)
  const [terminalTitles, setTerminalTitles] = useState<Readonly<Record<string, string>>>({})
  const [terminalCache, setTerminalCache] = useState<MountedTerminalCache>(EMPTY_TERMINAL_CACHE)
  const scope = useWorkspaceSessionKey()
  const { teamId: activeTeamId } = useCurrentTeamId()
  const effectiveTeamId = teamId ?? activeTeamId
  const botQuery = useBotQuery(botId, { teamId })
  const bot = botQuery.data
  const botSummary = bot ? toBotSummary(bot) : null
  const botDisplayName = botSummary?.name || m.bots_tabs_overview()
  const permissions = bot?.current_user_permissions
  const canWorkspaceRead = allowsBotPermission(permissions, 'workspace_read')
  const canWorkspaceWrite = allowsBotPermission(permissions, 'workspace_write')
  const canWorkspaceExec = allowsBotPermission(permissions, 'workspace_exec')
  const canManageBot = canManageBotPermissions(permissions)
  const canShowLauncher = canWorkspaceRead || canWorkspaceExec || canManageBot || Boolean(sessionId)
  const contentHostRef = useRef<HTMLDivElement>(null)
  const drawerSettled = drawerState === 'open'
  const [hasSettledOnce, setHasSettledOnce] = useState(drawerSettled)

  if (drawerSettled && !hasSettledOnce) {
    setHasSettledOnce(true)
  }

  const currentSettingsTab: BotSettingsTab = botSettingsTab ?? 'overview'
  const desktopSettingsOpen = !isMobile && currentSettingsTab !== 'overview'
  const isDrawerSettling = !drawerSettled || !hasSettledOnce
  useTargetPendingBarrier(Boolean(botId) && isDrawerSettling && !desktopSettingsOpen, 'bot')
  useTargetPendingBarrier(Boolean(botId) && isDrawerSettling, 'workspace')

  function canAccessTab(tab: DynamicRightPanelTab): boolean {
    switch (tab.kind) {
      case 'files':
      case 'file':
        return canWorkspaceRead
      case 'terminal':
        return canWorkspaceExec
      case 'browser':
      case 'desktop':
        return canManageBot
      case 'session':
        return true
    }
  }

  const dynamicTabs = tabs.filter(
    (tab): tab is DynamicRightPanelTab => tab.kind !== 'overview' && canAccessTab(tab),
  )
  const activeDynamicTab: DynamicRightPanelTab | undefined =
    activeTabId !== OVERVIEW_TAB_ID && activeTabId !== LAUNCHER_TAB_ID
      ? dynamicTabs.find((tab) => tab.id === activeTabId)
      : undefined
  const openTerminalTabIds = new Set(
    dynamicTabs.filter((tab) => tab.kind === 'terminal').map((tab) => tab.id),
  )
  const activeTerminalTab =
    Boolean(botId) && drawerSettled && activeDynamicTab?.kind === 'terminal'
      ? activeDynamicTab
      : null
  const reconciledTerminalCache = reconcileTerminalCache(terminalCache, {
    scope,
    teamId: effectiveTeamId,
    botId,
    sessionId: sessionId ?? null,
    openTerminalTabIds,
    activeTerminalTab,
    canManageBot,
  })
  if (reconciledTerminalCache !== terminalCache) {
    setTerminalCache(reconciledTerminalCache)
  }
  const activeDynamicTabId = activeDynamicTab?.id ?? ''
  const activeDynamicTabKind = activeDynamicTab?.kind ?? null
  const isLauncherActive = canShowLauncher && activeTabId === LAUNCHER_TAB_ID
  const isOverviewActive = !isLauncherActive && !activeDynamicTab
  const tabListRef = useRef<HTMLDivElement>(null)

  // Launching from the overview or a deep link can select a tab beyond the visible strip.
  useLayoutEffect(() => {
    const strip = tabListRef.current
    if (!strip) return
    const selected = strip.querySelector<HTMLElement>('[role="tab"][aria-selected="true"]')
    selected?.scrollIntoView({ block: 'nearest', inline: 'nearest' })
  }, [activeTabId, isMobile, dynamicTabs.length])

  const isInBotSettingsSection = isOverviewActive && currentSettingsTab !== 'overview'
  // The selected tab persists when the workspace closes. Back only follows
  // pages visited during this opening, without reopening closed files.
  const mobileTrail = useRef<RightPanelActiveTabId[]>([])
  useLayoutEffect(() => {
    const trail = mobileTrail.current
    if (!isMobile || !drawerSettled) {
      trail.length = 0
      return
    }
    if (trail.at(-1) !== activeTabId) trail.push(activeTabId)
  }, [activeTabId, drawerSettled, isMobile])

  // Desktop settings are portalled independently of the drawer and its selected tab.
  // Only the overview needs to wait for the first slide to finish.
  const showPanel = isOverviewActive && hasSettledOnce
  const workspaceTarget = useUiPageTarget(showPanel && !isDrawerSettling ? 'workspace' : undefined)
  const settingsActive = (showPanel && drawerState !== 'closed') || desktopSettingsOpen
  const appsQuery = useBotAppsQuery(botId, {
    teamId,
    enabled: settingsActive && canManageBot && Boolean(bot?.id),
  })
  const appAttentionCount = appsQuery.data?.items?.filter(appNeedsAttention).length ?? 0

  useEffect(() => {
    if (!drawerSettled || !activeDynamicTabId) return
    if (activeDynamicTabKind !== 'terminal' && activeDynamicTabKind !== 'desktop') return
    const host = contentHostRef.current
    if (!host) return

    const rafId = requestAnimationFrame(() => {
      const panes = host.querySelectorAll<HTMLElement>('[data-workspace-pane]')
      let activePane: HTMLElement | null = null
      for (const pane of panes) {
        if (pane.dataset.workspacePane === activeDynamicTabId) {
          activePane = pane
          break
        }
      }
      if (!activePane) return
      if (activeDynamicTabKind === 'terminal') {
        activePane.querySelector<HTMLTextAreaElement>('.xterm-helper-textarea')?.focus({
          preventScroll: true,
        })
      } else if (activeDynamicTabKind === 'desktop') {
        const video = activePane.querySelector('video')
        if (video && video.srcObject && video.paused) {
          void video.play().catch(() => {})
        }
      }
    })
    return () => {
      cancelAnimationFrame(rafId)
    }
  }, [drawerSettled, activeDynamicTabId, activeDynamicTabKind])

  function handleTerminalTitleChange(tabId: string, title: string) {
    const trimmed = title.trim()
    setTerminalTitles((prev) => {
      if ((prev[tabId] ?? '') === trimmed) return prev
      const next = { ...prev }
      if (trimmed) {
        next[tabId] = trimmed
      } else {
        delete next[tabId]
      }
      return next
    })
  }

  function resolveDisplayedTabTitle(tab: DynamicRightPanelTab): string {
    if (tab.kind === 'terminal') {
      const liveTitle = terminalTitles[tab.id]?.trim()
      if (liveTitle) return liveTitle
    }
    return resolveTabTitle(tab, m)
  }

  function confirmCloseTab(tabId: string) {
    setClosingFile(null)
    setTerminalTitles((prev) => {
      if (!(tabId in prev)) return prev
      const next = { ...prev }
      delete next[tabId]
      return next
    })
    onCloseTab(tabId)
  }

  function requestCloseTab(tabId: string) {
    const target = dynamicTabs.find((tab) => tab.id === tabId)
    if (!target) return
    if (target.kind === 'file' && dirtyTabIds.has(tabId)) {
      if (activeTabId !== tabId) onSelectTab(tabId)
      setClosingFile(target)
      return
    }
    confirmCloseTab(tabId)
  }

  const requestCloseTabRef = useRef(requestCloseTab)
  useEffect(() => {
    requestCloseTabRef.current = requestCloseTab
  })

  useEffect(() => {
    if (typeof window === 'undefined') return
    const onCloseWorkspaceTab = (event: Event) => {
      const detail = (event as CustomEvent<{ readonly tabId?: string }>).detail
      const targetTabId = detail?.tabId
      if (!targetTabId) return
      event.preventDefault()
      requestCloseTabRef.current(targetTabId)
    }
    const onEvictWorkspaceTerminals = (event: Event) => {
      const detail = (event as CustomEvent<{ readonly tabIds?: readonly string[] }>).detail
      const tabIds = detail?.tabIds
      if (!tabIds?.length) return
      const removed = new Set(tabIds)
      setTerminalCache((prev) => dropTerminalTabsFromCache(prev, removed))
      setTerminalTitles((prev) => {
        let changed = false
        for (const id of removed) {
          if (id in prev) {
            changed = true
            break
          }
        }
        if (!changed) return prev
        const next = { ...prev }
        for (const id of removed) delete next[id]
        return next
      })
    }
    window.addEventListener('memoh:close-workspace-tab', onCloseWorkspaceTab)
    window.addEventListener('memoh:evict-workspace-terminals', onEvictWorkspaceTerminals)
    return () => {
      window.removeEventListener('memoh:close-workspace-tab', onCloseWorkspaceTab)
      window.removeEventListener('memoh:evict-workspace-terminals', onEvictWorkspaceTerminals)
    }
  }, [])

  const pendingCloseTab = closingFile && dynamicTabs.includes(closingFile) ? closingFile : null
  const pendingCloseTabName = pendingCloseTab ? resolveDisplayedTabTitle(pendingCloseTab) : ''

  async function handleSaveAndClose() {
    if (!pendingCloseTab || savingClose) return
    const targetTab = pendingCloseTab
    const editor = fileEditorFor(targetTab)
    if (editor.getState().saving) return
    const tabBotId = targetTab.botId || botId
    setSavingClose(true)
    try {
      const saved = await saveFileEditorDraft({
        editor,
        botId: tabBotId,
        teamId: effectiveTeamId,
        scope,
        path: targetTab.path,
        write: (input) => writeFileMutation.mutateAsync(input),
      })
      if (saved && !hasFileChanges(targetTab)) {
        confirmCloseTab(targetTab.id)
        return
      }
      const state = editor.getState()
      if (state.conflict) {
        void queryClient.invalidateQueries({
          queryKey: containerKeys.fsRead(effectiveTeamId, tabBotId, targetTab.path),
        })
      }
      setClosingFile(null)
      toast.error(
        state.error
        || (state.conflict ? m.bots_files_externalChange_saveConflict() : m.bots_files_saveFailed()),
      )
    } finally {
      setSavingClose(false)
    }
  }

  function openFilesTab() {
    if (!canWorkspaceRead) return
    onOpenTab({ kind: 'files', botId, title: m.bots_files_panelTitle() })
  }

  const desktopHost = useRef<HTMLDivElement>(null)
  const desktopKey = JSON.stringify([teamId, botId])
  const [desktop, setDesktop] = useState<{ key: string; open: boolean; preview?: string | null }>({
    key: desktopKey,
    open: false,
  })
  if (desktop.key !== desktopKey || (!canManageBot && (desktop.open || desktop.preview))) {
    setDesktop({ key: desktopKey, open: false })
  }

  function openDesktop() {
    if (canManageBot) setDesktop({ ...desktop, open: true })
  }

  function openTerminalTab() {
    if (!canWorkspaceExec) return
    onOpenTab({ kind: 'terminal', botId, title: m.bots_tabs_terminal() })
  }

  function openBrowserTab(address?: string, targetBotId = botId) {
    if (!canManageBot) return
    const trimmed = address?.trim()
    onOpenTab({
      kind: 'browser',
      botId: targetBotId,
      title: trimmed ? trimmed.replace(/^https?:\/\//, '').slice(0, 18) : m.bots_desktop_browser(),
      ...(trimmed ? { url: trimmed } : {}),
    })
  }

  function openFileTab(path: string, title?: string, targetBotId = botId) {
    if (!canWorkspaceRead) return
    onOpenTab({ kind: 'file', botId: targetBotId, path, title: title?.trim() || basenameOfPath(path) })
  }

  function handleFileDeleted(deletedBotId: string, computerId: string, paths: readonly string[]) {
    if (paths.length === 0) return
    for (const tab of tabs) {
      if (tab.kind !== 'file' || (tab.botId || botId) !== deletedBotId) continue
      const matchesDeleted = paths.some((deletedPath) => (
        tab.path === deletedPath
        || tab.path.startsWith(deletedPath === '/' ? '/' : `${deletedPath}/`)
      ))
      if (!matchesDeleted) continue
      if (hasFileChanges(tab)) continue
      const edit = fileEditorFor(tab).getState()
      if (edit.editing && edit.computerId && edit.computerId !== computerId) continue
      confirmCloseTab(tab.id)
    }
    onFileDeleted?.(deletedBotId, computerId, paths)
  }

  function openSubSessionTab(subSessionId: string, title?: string) {
    onOpenTab({
      kind: 'session',
      botId,
      sessionId: subSessionId,
      title: title?.trim() || m.v15_workspace_subSessions(),
      readOnly: true,
    })
  }

  function handleOpenChannelSession(platform: string, channelSessionId: string, title?: string) {
    const trimmedSessionId = channelSessionId.trim()
    if (!trimmedSessionId) {
      onBotSettingsTabChange('channels')
      return
    }
    onOpenTab({
      kind: 'session',
      botId,
      sessionId: trimmedSessionId,
      channelType: platform,
      title: title?.trim() || platform,
      readOnly: true,
    })
  }

  function renderDynamicTab(
    tab: Exclude<DynamicRightPanelTab, { kind: 'terminal' }>,
    tabBotId: string,
    isActive: boolean,
  ) {
    function openMarkdownFile(path: string) {
      if (!canWorkspaceRead) {
        toast.error(m.chat_workspaceLinkUnavailable())
        return
      }
      openFileTab(path, undefined, tabBotId)
    }
    const onOpenBrowserPreview = canManageBot ? (address: string) => openBrowserTab(address, tabBotId) : undefined
    switch (tab.kind) {
      case 'files':
        return (
          <FileTreeLauncher
            botId={tabBotId}
            teamId={teamId}
            sessionId={sessionId ?? undefined}
            initialDir={tab.initialPath}
            initialView="files"
            canReadFiles={canWorkspaceRead}
            canWriteFiles={canWorkspaceWrite}
            canExecTerminal={canWorkspaceExec}
            canManageWorkspace={canManageBot}
            onOpenTerminal={openTerminalTab}
            onOpenDesktop={openDesktop}
            onOpenBrowser={openBrowserTab}
            onFileRenamed={onFileRenamed}
            onFileDeleted={handleFileDeleted}
            onOpenFile={openFileTab}
            onOpenSubSession={openSubSessionTab}
          />
        )
      case 'file':
        return (
          <MarkdownRenderContextProvider
            botId={tabBotId}
            teamId={effectiveTeamId}
            onOpenWorkspaceFile={canWorkspaceRead ? openMarkdownFile : undefined}
            onOpenBrowserPreview={onOpenBrowserPreview}
          >
            <FileTabPane
              key={JSON.stringify([sessionId, tab.path])}
              botId={tabBotId}
              teamId={teamId}
              tab={tab}
              isActive={isActive}
              readOnly={!canWorkspaceWrite}
            />
          </MarkdownRenderContextProvider>
        )
      case 'desktop':
        return (
          <Suspense fallback={<EmbedFallback />}>
            <LazyDesktopEmbed
              botId={tabBotId}
              teamId={teamId}
              className="h-full"
            />
          </Suspense>
        )
      case 'browser':
        return (
          <Suspense fallback={<EmbedFallback />}>
            <LazyBrowserPreviewEmbed
              botId={tabBotId}
              teamId={teamId}
              initialPort={tab.port}
              initialPath={tab.path}
              initialAddress={tab.url}
              isActive={isActive}
              className="h-full"
            />
          </Suspense>
        )
      case 'session':
        return (
          <SubSessionView
            key={tab.sessionId}
            botId={tabBotId}
            sessionId={tab.sessionId}
            teamId={teamId}
            onOpenFile={(path, source) => source === 'markdown' ? openMarkdownFile(path) : openFileTab(path)}
            onOpenBrowserPreview={onOpenBrowserPreview}
            onOpenSubSession={(subId) => openSubSessionTab(subId)}
            onOpenInMainWindow={
              onOpenSessionInMain
                ? () => onOpenSessionInMain(tabBotId, tab.sessionId)
                : undefined
            }
          />
        )
    }
  }

  function backWithinWorkspace() {
    if (topBarOverride?.onBack) {
      topBarOverride.onBack()
      return true
    }
    if (isInBotSettingsSection) {
      onBotSettingsTabChange('overview')
      return true
    }
    if (activeDynamicTab?.kind === 'file' && dirtyTabIds.has(activeDynamicTab.id)) {
      requestCloseTab(activeDynamicTab.id)
      return true
    }
    const trail = mobileTrail.current
    while (trail.length > 1) {
      trail.pop()
      const previous = trail.at(-1)
      if (!previous || previous === activeTabId) continue
      if (previous === OVERVIEW_TAB_ID || (previous === LAUNCHER_TAB_ID && canShowLauncher)
        || dynamicTabs.some(tab => tab.id === previous)) {
        onSelectTab(previous)
        return true
      }
    }
    return false
  }

  function handleMobileBack() {
    if (!backWithinWorkspace()) dismissSheet?.()
  }

  // Let the shell consume its own history entry once the tab trail is empty.
  useMobileBackHandler(backWithinWorkspace, Boolean(botId) && isMobile && drawerSettled, 20)

  const mobileTopBarTitle =
    topBarOverride?.title
    ?? (isInBotSettingsSection
      ? getBotSettingsSectionLabel(currentSettingsTab, m)
      : isLauncherActive
        ? m.v15_workspace_newTab()
        : activeDynamicTab
          ? resolveDisplayedTabTitle(activeDynamicTab)
          : m.bots_tabs_overview())

  const unsavedCloseDialog = (
    <AlertDialog
      open={Boolean(pendingCloseTab)}
      onOpenChange={(open) => {
        if (!open && !savingClose) setClosingFile(null)
      }}
    >
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle className="break-words">
            {m.chat_unsaved_title({ name: pendingCloseTabName })}
          </AlertDialogTitle>
          <AlertDialogDescription className="break-words">
            {m.chat_unsaved_description()}
          </AlertDialogDescription>
        </AlertDialogHeader>
        <AlertDialogFooter className="flex-wrap">
          <AlertDialogCancel size="sm" disabled={savingClose}>
            {m.common_cancel()}
          </AlertDialogCancel>
          <AlertDialogAction
            size="sm"
            variant="danger"
            disabled={savingClose}
            onClick={() => {
              if (pendingCloseTab) {
                confirmCloseTab(pendingCloseTab.id)
              }
            }}
          >
            {m.chat_unsaved_dontSave()}
          </AlertDialogAction>
          <AlertDialogAction
            size="sm"
            variant="primary"
            loading={savingClose}
            disabled={savingClose}
            onClick={() => {
              void handleSaveAndClose()
            }}
          >
            {m.chat_unsaved_save()}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  )

  const workspaceTools = [
    { label: m.bots_files_panelTitle(), Icon: FolderOpen, open: openFilesTab, allowed: canWorkspaceRead },
    { label: m.bots_tabs_terminal(), Icon: SquareTerminal, open: openTerminalTab, allowed: canWorkspaceExec },
    { label: m.bots_desktop_browser(), Icon: Globe, open: openBrowserTab, allowed: canManageBot },
  ].filter((tool) => tool.allowed)

  const workspaceBody = (
    <div ref={contentHostRef} className="flex min-h-0 flex-1 flex-col overflow-hidden">
      {Boolean(botId) && canManageBot && (
        <Dialog
          open={desktop.open}
          onOpenChange={(open) => {
            if (open) return
            setDesktop({
              key: desktopKey,
              open: false,
              preview: desktopThumbnail(desktopHost.current) ?? desktop.preview,
            })
          }}
        >
          <DialogContent
            showClose
            mobilePresentation="fullscreen"
            className="h-[94dvh] max-w-[96vw] overflow-hidden bg-page p-0"
          >
            <DialogTitle className="sr-only">{m.bots_desktop_desktop()}</DialogTitle>
            <div ref={desktopHost} className="min-h-0 flex-1">
              <Suspense fallback={<EmbedFallback />}>
                <LazyDesktopEmbed botId={botId} teamId={teamId} className="h-full pt-12 pb-4 fullscreen:py-0" />
              </Suspense>
            </div>
          </DialogContent>
        </Dialog>
      )}
      {Boolean(botId) && (showPanel || desktopSettingsOpen) && (
        <BotSettingsView
          key={`overview:${teamId ?? ''}:${botId}`}
          className="min-h-0 flex-1 overflow-hidden"
          Catalog={Catalog}
          tools={workspaceTools}
          active={settingsActive}
          dialogOnly={!showPanel}
          botId={botId}
          teamId={teamId}
          activeTab={botSettingsTab}
          appAttentionCount={appAttentionCount}
          onTabChange={onBotSettingsTabChange}
          onOpenSessionInMain={onOpenSessionInMain}
          desktopPreview={(running) =>
            <span className="relative grid h-11 w-[72px] shrink-0 place-items-center overflow-hidden rounded-lg bg-rail text-ink-2 dark:bg-black/40">
              {desktop.preview && (
                <img
                  src={desktop.preview}
                  alt=""
                  className={cn('absolute inset-0 size-full object-cover', running === false && 'opacity-25 grayscale')}
                />
              )}
              {running === false ? (
                <Moon size={16} strokeWidth={1.75} className="relative" aria-hidden />
              ) : !desktop.preview && (
                desktop.preview === null ? (
                  <ImageOff size={16} aria-label={m.v15_desktop_statusUnavailable()} />
                ) : (
                  <Spinner size="sm" aria-label={m.common_loading()} />
                )
              )}
              {running && desktop.preview === undefined && !desktop.open && canManageBot && drawerSettled && (
                <Suspense fallback={null}>
                  <LazyDesktopEmbed
                    botId={botId}
                    teamId={teamId}
                    onPreview={(host) => {
                      const preview = desktopThumbnail(host) ?? null
                      setDesktop((current) => current.open || current.key !== desktopKey ? current : { ...current, preview })
                    }}
                  />
                </Suspense>
              )}
            </span>
          }
          onOpenDesktop={canManageBot ? openDesktop : undefined}
          onOpenChannelSession={handleOpenChannelSession}
          onBotDeleted={
            onBotDeleted
              ? (deletedBotId) => {
                  setTerminalCache((prev) => dropBotFromTerminalCache(prev, deletedBotId))
                  onBotDeleted(deletedBotId)
                }
              : undefined
          }
        />
      )}

      {hasSettledOnce && (
        <TargetScope prefix="workspace">
          {isLauncherActive && (
            <div className="flex min-h-0 flex-1 flex-col overflow-hidden">
              <FileTreeLauncher
                key={`${teamId ?? ''}:${botId}:${sessionId ?? ''}`}
                botId={botId}
                teamId={teamId}
                sessionId={sessionId ?? undefined}
                initialView="launcher"
                canReadFiles={canWorkspaceRead}
                canWriteFiles={canWorkspaceWrite}
                canExecTerminal={canWorkspaceExec}
                canManageWorkspace={canManageBot}
                onOpenTerminal={openTerminalTab}
                onOpenDesktop={openDesktop}
                onOpenBrowser={openBrowserTab}
                onFileRenamed={onFileRenamed}
                onFileDeleted={handleFileDeleted}
                onOpenFile={openFileTab}
                onOpenSubSession={openSubSessionTab}
              />
            </div>
          )}

          {dynamicTabs.map((tab) => {
            if (tab.kind === 'terminal') return null
            const tabBotId = tab.botId || botId
            const isActive = activeDynamicTab?.id === tab.id
            if (!isActive && !KEEP_ALIVE_TAB_KINDS.has(tab.kind)) {
              return null
            }
            return (
              <div
                key={`${effectiveTeamId}:${tabBotId}:${tab.id}`}
                data-workspace-pane={tab.id}
                aria-hidden={!isActive || undefined}
                className={cn(
                  'min-h-0 flex-1 flex-col overflow-hidden',
                  isActive ? 'flex' : 'hidden',
                )}
              >
                {renderDynamicTab(tab, tabBotId, isActive && drawerSettled)}
              </div>
            )
          })}

          {reconciledTerminalCache.entries.map((entry) => {
            const isActive = Boolean(botId) && entry.botId === botId && activeDynamicTab?.id === entry.tabId
            return (
              <div
                key={entry.key}
                data-workspace-pane={entry.tabId}
                aria-hidden={!isActive || undefined}
                className={cn(
                  'min-h-0 flex-1 flex-col overflow-hidden',
                  isActive ? 'flex' : 'hidden',
                )}
              >
                <Suspense fallback={<EmbedFallback />}>
                  <LazyTerminalEmbed
                    botId={entry.botId}
                    teamId={entry.teamId || undefined}
                    tabId={entry.tabId}
                    autoFocus={isActive && drawerSettled}
                    onOpenBrowserUrl={
                      entry.canManageBot ? (address) => openBrowserTab(address, entry.botId) : undefined
                    }
                    onTitleChange={(title) => handleTerminalTitleChange(entry.tabId, title)}
                    className="h-full"
                  />
                </Suspense>
              </div>
            )
          })}
        </TargetScope>
      )}
    </div>
  )

  if (isMobile) {
    return (
      <div
        {...workspaceTarget}
        className={cn(
          'surface-neutral-scope flex h-full min-h-0 flex-col bg-page text-ink',
          className,
        )}
      >
        <MobileTopBarOverrideProvider store={mobileTopBarStore}>
          <MobileTopBar
            surface="page"
            scrolled={isInBotSettingsSection || !isOverviewActive || Boolean(topBarOverride)}
            onBack={handleMobileBack}
            backLabel={topBarOverride?.backLabel ?? m.common_back()}
            title={mobileTopBarTitle}
            trailing={
              topBarOverride ? (
                topBarOverride.actions
              ) : (
                <MobileTopBarButton
                  label={m.settings_keyboard_scopes_workspace()}
                  onClick={() => setMobileTabsOpen(true)}
                  className="relative"
                >
                  <Layers size={20} strokeWidth={1.75} aria-hidden="true" />
                  {dynamicTabs.length > 0 && (
                    <span className="absolute top-1.5 right-1.5 grid min-w-4 place-items-center rounded-full bg-accent px-1 text-[10px] leading-4 font-semibold text-accent-ink tabular-nums">
                      {dynamicTabs.length}
                    </span>
                  )}
                </MobileTopBarButton>
              )
            }
          />
          {workspaceBody}
        </MobileTopBarOverrideProvider>

        <BottomSheet
          open={mobileTabsOpen}
          onOpenChange={setMobileTabsOpen}
          title={m.settings_keyboard_scopes_workspace()}
        >
          <div className="pb-2">
            <BottomSheetActionItem
              active={isOverviewActive}
              icon={
                <BotAvatar
                  bot={botSummary ?? { id: botId, name: botDisplayName }}
                  size={20}
                />
              }
              trailing={
                isOverviewActive ? (
                  <Check size={18} strokeWidth={2} className="text-ink" />
                ) : undefined
              }
              onClick={() => {
                onSelectTab(OVERVIEW_TAB_ID)
                setMobileTabsOpen(false)
              }}
            >
              {botDisplayName}
            </BottomSheetActionItem>

            {dynamicTabs.map((tab) => {
              const isSelected = activeTabId === tab.id
              const isDirtyTab = tab.kind === 'file' && dirtyTabIds.has(tab.id)
              const tabTitle = resolveDisplayedTabTitle(tab)
              return (
                <div
                  key={tab.id}
                  className={cn(
                    'flex min-h-[var(--phone-row-min-height,48px)] w-full items-center pr-1.5',
                    isSelected && 'bg-hover-soft',
                  )}
                >
                  <button
                    type="button"
                    onClick={() => {
                      onSelectTab(tab.id)
                      setMobileTabsOpen(false)
                    }}
                    className="flex min-h-[var(--phone-row-min-height,48px)] min-w-0 flex-1 items-center gap-3 py-2.5 pl-4 text-left text-[15px] text-ink outline-none active:bg-hover-soft"
                  >
                    <span aria-hidden="true" className="grid size-5 shrink-0 place-items-center text-ink-2">
                      <TabKindIcon tab={tab} />
                    </span>
                    <span className={cn('min-w-0 flex-1 truncate', isSelected && 'font-medium')}>
                      {tabTitle}
                    </span>
                    {isDirtyTab ? (
                      <span
                        aria-hidden="true"
                        className="size-1.5 shrink-0 rounded-full bg-accent"
                      />
                    ) : null}
                  </button>
                  <button
                    type="button"
                    aria-label={`${m.chat_tabMenu_close()} ${tabTitle}`}
                    onClick={() => requestCloseTab(tab.id)}
                    className="inline-flex size-11 shrink-0 items-center justify-center rounded-full text-ink-3 outline-none active:bg-hover active:text-ink"
                  >
                    <X size={18} strokeWidth={1.75} aria-hidden="true" />
                  </button>
                </div>
              )
            })}

            {(workspaceTools.length > 0 || canManageBot) && (
              <>
                <BottomSheetSeparator />
                {workspaceTools.map(({ label, Icon, open }) => (
                  <BottomSheetActionItem
                    key={label}
                    icon={<Icon size={19} strokeWidth={1.7} />}
                    onClick={() => {
                      open()
                      setMobileTabsOpen(false)
                    }}
                  >
                    {label}
                  </BottomSheetActionItem>
                ))}
                {canManageBot && (
                  <BottomSheetActionItem
                    icon={<Monitor size={19} strokeWidth={1.7} />}
                    onClick={() => {
                      openDesktop()
                      setMobileTabsOpen(false)
                    }}
                  >
                    {m.bots_desktop_desktop()}
                  </BottomSheetActionItem>
                )}
              </>
            )}
          </div>
        </BottomSheet>
        {unsavedCloseDialog}
      </div>
    )
  }

  return (
    <div
      {...workspaceTarget}
      className={cn(
        'surface-neutral-scope flex h-full min-h-0 flex-col bg-page text-ink',
        className,
      )}
    >
      {/* The scroll fade contributes 6px of the first tab's 9px inset. */}
      <div className="@container/strip flex h-[54px] shrink-0 items-center gap-1 pr-12 pl-[3px] select-none">
        <div
          role="tablist"
          aria-label={m.settings_keyboard_scopes_workspace()}
          className="flex min-w-0 flex-1 items-center"
        >
          <div
            ref={tabListRef}
            onWheel={(event) => {
              const el = event.currentTarget
              if (event.deltaY !== 0 && event.deltaX === 0 && el.scrollWidth > el.clientWidth) {
                el.scrollLeft += event.deltaY
              }
            }}
            className="scroll-none flex min-w-0 items-center gap-1 overflow-x-auto scroll-px-1.5 px-1.5 [mask-image:linear-gradient(to_right,transparent,black_6px,black_calc(100%-6px),transparent)]"
          >
            <button
              type="button"
              role="tab"
              aria-selected={activeTabId === OVERVIEW_TAB_ID}
              onClick={() => onSelectTab(OVERVIEW_TAB_ID)}
              className={cn(
                tabPillClass(activeTabId === OVERVIEW_TAB_ID),
                'gap-1.5 pr-3 pl-2',
                dynamicTabs.length > 0 && '@max-[276px]/strip:pr-2',
              )}
            >
              <BotAvatar
                bot={botSummary ?? { id: botId, name: botDisplayName }}
                size={20}
              />
              <span className={cn('max-w-[82px] truncate', dynamicTabs.length > 0 && '@max-[276px]/strip:sr-only')}>
                {botDisplayName}
              </span>
            </button>

            {dynamicTabs.map((tab) => {
              const isSelected = activeTabId === tab.id
              const isDirtyTab = tab.kind === 'file' && dirtyTabIds.has(tab.id)
              const title = resolveDisplayedTabTitle(tab)
              const pill = (
                <div
                  key={tab.id}
                  className={cn(
                    'group/tab relative min-w-14 max-w-[148px] px-2.5 [@media(pointer:coarse)]:min-w-20 [@media(pointer:coarse)]:pr-8',
                    tabPillClass(isSelected),
                  )}
                >
                  <button
                    type="button"
                    role="tab"
                    aria-selected={isSelected}
                    title={title}
                    onClick={() => onSelectTab(tab.id)}
                    className={cn(
                      'flex h-full min-w-0 flex-1 items-center gap-1.5 text-left outline-none',
                      '[mask-image:linear-gradient(to_right,black_calc(100%-28px),transparent_calc(100%-16px))] [mask-size:calc(100%+28px)_100%] [mask-repeat:no-repeat]',
                      'transition-[mask-position] duration-150 ease-out motion-reduce:transition-none',
                      'group-hover/tab:[mask-position:right] group-has-[:focus-visible]/tab:[mask-position:right] [@media(hover:none)]:[mask-position:right] [@media(pointer:coarse)]:[mask-image:none]',
                    )}
                  >
                    <TabKindIcon tab={tab} />
                    <span className="min-w-0 flex-1 truncate">{title}</span>
                    {isDirtyTab ? (
                      <span
                        aria-hidden="true"
                        className="size-1.5 shrink-0 rounded-full bg-accent"
                      />
                    ) : null}
                  </button>
                  <button
                    type="button"
                    onClick={(event) => {
                      event.stopPropagation()
                      requestCloseTab(tab.id)
                    }}
                    aria-label={`${m.chat_tabMenu_close()} ${title}`}
                    className="pointer-events-none absolute right-1.5 grid size-5 shrink-0 place-items-center rounded-full text-ink-3 opacity-0 outline-none transition-opacity duration-150 motion-reduce:transition-none hover:bg-hover hover:text-ink group-has-[:focus-visible]/tab:pointer-events-auto group-has-[:focus-visible]/tab:opacity-100 group-hover/tab:pointer-events-auto group-hover/tab:opacity-100 [@media(hover:none)]:pointer-events-auto [@media(hover:none)]:opacity-100 [@media(pointer:coarse)]:pointer-events-auto [@media(pointer:coarse)]:right-1 [@media(pointer:coarse)]:size-7 [@media(pointer:coarse)]:min-h-7 [@media(pointer:coarse)]:min-w-7 [@media(pointer:coarse)]:opacity-100"
                  >
                    <X size={13} aria-hidden="true" />
                  </button>
                </div>
              )
              if (tab.kind !== 'file' || !canWorkspaceRead) return pill
              return (
                <WorkspaceFileMenu key={tab.id} path={tab.path} botId={tab.botId || botId} teamId={effectiveTeamId} allowed>
                  {pill}
                </WorkspaceFileMenu>
              )
            })}
          </div>

          {canShowLauncher && (
            <Tooltip
              label={m.v15_workspace_newTab()}
              render={
                <button
                  type="button"
                  role="tab"
                  aria-selected={activeTabId === LAUNCHER_TAB_ID}
                  aria-label={m.v15_workspace_newTab()}
                  onClick={() => onSelectTab(LAUNCHER_TAB_ID)}
                  className={cn(tabPillClass(activeTabId === LAUNCHER_TAB_ID), 'w-9 justify-center')}
                >
                  <Plus size={17} aria-hidden="true" />
                </button>
              }
            />
          )}
        </div>
        {isOverviewActive && bot && canManageBot && (
          <IconButton
            label={m.chat_botSettings()}
            aria-haspopup="dialog"
            className="relative"
            onClick={() => onBotSettingsTabChange(DEFAULT_BOT_SETTINGS_SECTION)}
          >
            <SettingsIcon size={18} aria-hidden />
            {appAttentionCount > 0 && (
              <StatusDot status="danger" size="xs" className="absolute top-0.5 right-0.5" />
            )}
          </IconButton>
        )}
      </div>

      {workspaceBody}
      {unsavedCloseDialog}
    </div>
  )
}
