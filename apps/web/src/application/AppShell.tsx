import { legacyUpgrade, usePendingLegacyDraft, useUpgradeWelcome } from '@/data/edition-extensions'
import { canSelectMain } from '@/modules/chat/session/useMainSession'
import { NewSessionButton } from '@/modules/chat/session-list/NewSessionButton'
import { isRuntimeRunActive } from '@memohai/core/chat-engine'
import {
  ConfirmDialog,
  IconButton,
  MobileTopBarButton,
  PUSH_DRAWER_DEFAULTS,
  cn,
  useIsMobileViewport,
  useTargetPendingBarrier,
  useUiPageTarget,
} from '@memohai/ui'
import { useQueryClient } from '@tanstack/react-query'
import { useRouter, useRouterState } from '@tanstack/react-router'
import { ChevronLeft, PanelLeft, PanelRight } from 'lucide-react'
import {
  startTransition,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
  type ReactNode,
  type SyntheticEvent,
} from 'react'
import { toast } from 'sonner'
import {
  botKeys,
  integrationKeys,
  readDraftBot,
  toBotSummaries,
  useBotsQuery,
  useCurrentTeamId,
  supportActions, useSupportState,
  usePreferencesScope,
  useSessionPreferences,
  useTeamSessionsQuery,
  useUnreadAttentionQuery,
  useWorkspaceSessionKey,
  type BotsBot,
  type BotSummary,
  type UnreadAttentionList,
} from '@/data'
import { activeEdition, type Edition } from '@/editions'
import { FileEditGuard, hasFileChanges } from '@/embeds/file-preview/file-edit'
import {
  canManageBotPermissions,
  CreateBotDialog,
  DEFAULT_BOT_SETTINGS_SECTION,
  hasBotPermission,
  isBotSettingsPage,
  isBotSettingsSectionId,
  type BotPermission,
  type BotSettingsPage,
  type BotSettingsSectionId,
  type CreatedBot,
} from '@/modules/bots'
import { getChatRuntimeHost, SessionViewer, useChatRuntimeStore, useHasComposerDraft } from '@/modules/chat'
import { ChatPage } from '@/pages/chat'
import { SettingsOverlay } from '@/pages/settings'
import { useWebReleaseQuery } from '@/data'
import { getBrowserHost } from '@/infra/browser-host'
import { useMessages } from '@/infra/i18n'
import { registerPageLeaveGuard } from '@/infra/page-leave'
import { useConfirmedLogout, useExitDescription } from '@/shared/routing/use-confirmed-logout'
import { bindPickerBack } from '@/infra/mobile-native-bridge'
import { dismissMobileLayer, hasOpenTransientOverlay, useMobileBackHandler } from '@/infra/mobile-back-stack'
import {
  backOrSettingsOverlay,
  buildSessionPath,
  closeSettingsOverlay,
  consumeAppEntryAnimation,
  isWorkbenchPathname,
  normalizeLocationHash,
  normalizeRouteHandle,
  openSettingsOverlay,
  parseSettingsHash,
  useSettingsPages,
  resolveActiveBot,
} from '@/shared/routing'
import { useRetainedValue } from '@/shared/dialog/useRetainedValue'
import { useTargetOrchestrator } from '@/shared/targets'
import { canGoBackInApp, closeMobileLayer, openMobileLayer, type WorkspacePreview } from '@/shared/routing/mobile-layer'
import { CompactShell } from './compact'
import {
  buildLayoutSessionKey,
  useIsWideViewport,
  useLayoutStore,
} from './layout'
import { AttentionNotificationBridge } from './notifications/useAttentionNotifications'
import { SearchDialog } from './search'
import { useAppShortcuts } from './shortcuts'
import { stripTargetFromLocation } from './targets/url'
import { WideShell } from './wide'

declare module '@tanstack/react-router' {
  interface HistoryState {
    mobileHome?: boolean
  }
}

function parseWorkbenchPathname(pathname: string): {
  routeHandle: string
  routeSessionId: string
} {
  const match = /^\/@([^/]+)(?:\/([^/]+))?\/?$/.exec(pathname)
  if (!match) {
    return { routeHandle: '', routeSessionId: '' }
  }
  const routeHandle = normalizeRouteHandle(match[1])
  let routeSessionId = ''
  if (match[2]) {
    try {
      routeSessionId = decodeURIComponent(match[2]).trim()
    } catch {
      routeSessionId = match[2].trim()
    }
  }
  return { routeHandle, routeSessionId }
}

function resolveBotSettingsPageFromTarget(target: string): BotSettingsPage | null {
  if (!target.startsWith('bot.')) return null
  const path = target.slice('bot.'.length)
  if (isBotSettingsPage(path)) return path
  const segment = path.split('.')[0] ?? ''
  return isBotSettingsSectionId(segment) ? segment : null
}

function allowsBotPermission(
  permissions: readonly string[] | null | undefined,
  permission: BotPermission,
): boolean {
  if (!permissions || permissions.length === 0) return true
  return hasBotPermission(permissions, permission)
}

function blockSwitchingInteraction(event: SyntheticEvent) {
  event.preventDefault()
  event.stopPropagation()
}

function hasUnsavedFiles(sessionKey?: string): boolean {
  const { panelTabsBySession } = useLayoutStore.getState()
  const groups = sessionKey ? [panelTabsBySession[sessionKey] ?? []] : Object.values(panelTabsBySession)
  return groups.some((tabs) => tabs.some((tab) => tab.kind === 'file' && hasFileChanges(tab)))
}

function hasOpenPath(botId: string, path: string): boolean {
  const groups = Object.values(useLayoutStore.getState().panelTabsBySession)
  return groups.some((tabs) => tabs.some((tab) => tab.kind === 'file' && tab.botId === botId
    && (tab.path === path || tab.path.startsWith(path + '/'))))
}

export interface AppShellProps {
  readonly edition?: Edition
  readonly children: ReactNode
}

export function AppShell({ edition = activeEdition, children }: AppShellProps) {
  const scope = useWorkspaceSessionKey()
  // The router publishes the requested URL before its access check finishes.
  // The previous team's chat must not resolve that handle or rewrite the visit.
  const leavingWorkspace = useRouterState({ select: ({ location, status }) => {
    const owner = location.state.chatSelection?.scope
    return status === 'pending' && (!isWorkbenchPathname(location.pathname) || Boolean(owner && owner !== scope))
  } })
  const shell = leavingWorkspace ? null : <ActiveAppShell edition={edition} scope={scope}>{children}</ActiveAppShell>
  const WorkspaceAccess = edition.slots.workspaceAccess
  return WorkspaceAccess ? <WorkspaceAccess>{shell}</WorkspaceAccess> : shell
}

function ActiveAppShell({ edition = activeEdition, children, scope }: AppShellProps & { scope: string }) {
  const m = useMessages()
  const release = useWebReleaseQuery()
  const announced = useRef('')
  useEffect(() => {
    if (release.data?.available && release.data.version !== announced.current) {
      const version = release.data.version
      toast.success(m.about_newVersionAvailable({ version }), { id: 'web-update' })
      announced.current = version
    }
  }, [release.data, m])
  const router = useRouter()
  const queryClient = useQueryClient()
  const { teamId } = useCurrentTeamId()
  const saved = useRouterState({ select: ({ location }) => location.state.chatSelection })
  const selection = scope && saved?.scope === scope ? saved : null
  const isMobile = useIsMobileViewport()
  const settingsPages = useSettingsPages()
  const isWide = useIsWideViewport() && !isMobile
  const logoutMutation = useConfirmedLogout()
  const feedbackOpen = useSupportState((state) => state.open)
  const feedbackSwitch = useSupportState((state) => state.pendingSwitch)

  useEffect(() => registerPageLeaveGuard(hasUnsavedFiles), [])

  const pathname = useRouterState({
    select: (state) => state.location.pathname,
  })
  const searchStr = useRouterState({
    select: (state) => state.location.searchStr,
  })
  const hash = useRouterState({ select: (state) => state.location.hash })
  const settingsOpen = Boolean(parseSettingsHash(hash))

  const [optimisticSelection, setOptimisticSelection] = useState<{
    readonly fromPathname: string
    readonly targetPathname: string
    readonly botId: string | null
    readonly sessionId: string | null
  } | null>(null)

  if (optimisticSelection && pathname !== optimisticSelection.fromPathname) {
    setOptimisticSelection(null)
  }

  const activeOptimistic =
    optimisticSelection && optimisticSelection.targetPathname !== pathname
      ? optimisticSelection
      : null

  useEffect(() => router.subscribe('onResolved', () => {
    setOptimisticSelection(null)
  }), [router])

  const sidebarOpen = useLayoutStore((state) => state.sidebarOpen)
  const sidebarCompact = useLayoutStore(
    (state) => state.sidebarWidth === PUSH_DRAWER_DEFAULTS.left.compactWidth,
  )
  const hasMacChrome = getBrowserHost().getRuntimeConfig().capabilities.nativeWindowChrome
  const mobileHome = useRouterState({ select: ({ location }) => location.state.mobileHome === true })
  const tabletSidebarOpen = useLayoutStore((state) => state.tabletSidebarOpen)
  const compactSidebarOpen = isMobile ? mobileHome : tabletSidebarOpen
  const layer = useRouterState({ select: ({ location }) => location.state.mobileLayer })
  const pickerOpen = isMobile && Boolean(layer && layer.kind !== 'workspace')
  useEffect(() => {
    if (pickerOpen) return bindPickerBack()
  }, [pickerOpen])
  const workspace = layer?.kind === 'workspace' && layer.scope === scope ? layer : null
  const searchOpen = useLayoutStore((state) => state.searchOpen)
  const createBotOpen = useLayoutStore((state) => state.createBotOpen)
  const panelOpenBySession = useLayoutStore((state) => state.panelOpenBySession)

  const toggleSidebar = useLayoutStore((state) => state.toggleSidebar)
  const setTabletSidebarOpen = useLayoutStore((state) => state.setTabletSidebarOpen)
  const setSearchOpen = useLayoutStore((state) => state.setSearchOpen)
  const toggleSearch = useLayoutStore((state) => state.toggleSearch)
  const setCreateBotOpen = useLayoutStore((state) => state.setCreateBotOpen)
  const togglePanel = useLayoutStore((state) => state.togglePanel)
  const openPanelTab = useLayoutStore((state) => state.openPanelTab)
  const setBotSettingsSubpage = useLayoutStore((state) => state.setBotSettingsSubpage)

  function setCompactSidebarOpen(open: boolean) {
    if (!isMobile) {
      setTabletSidebarOpen(open)
      return
    }
    const { history } = router
    const { state, href } = history.location
    if (Boolean(state.mobileHome) === open || parseSettingsHash(history.location.hash)) return
    if (open) {
      const next = { ...state, mobileLayer: undefined, mobileHome: true, chatOrigin: state.chatOrigin ?? state.__TSR_key }
      if (state.mobileLayer) history.replace(href, next)
      else history.push(href, next)
    } else if (canGoBackInApp(history)) history.back()
    else history.replace(href, { ...state, mobileHome: false })
  }

  // Reloading a WebView recreates the document-level tracker, but the
  // workbench still has its in-app history. Let overlays consume Back first.
  useMobileBackHandler((source) => {
    if (source !== 'native' || !router.history.canGoBack()) return false
    router.history.back()
    return true
  }, true, -1)

  // Home and settings entries share the chat underneath. A promotion or
  // deletion on the current entry supersedes older copies in either direction.
  useLayoutEffect(() => router.subscribe('onBeforeNavigate', ({ fromLocation: from, toLocation: to }) => {
    if (!from || from.state.__TSR_index === to.state.__TSR_index) return
    const origin = from.state.chatOrigin ?? from.state.__TSR_key
    if (!origin) return
    if (origin !== (to.state.chatOrigin ?? to.state.__TSR_key)) return
    const selection = from.state.chatSelection
    const destination = to.state.chatSelection
    if (from.pathname === to.pathname && selection?.botId === destination?.botId
      && selection?.sessionId === destination?.sessionId) return

    // This traversal has already passed the leave guards. A replacement gets
    // a new history key, so retain the original owner for later traversals.
    const { search, hash, state } = router.history.location
    const next = { ...state, chatOrigin: origin }
    if (selection?.scope === scope) next.chatSelection = selection
    else delete next.chatSelection
    router.history.replace(from.pathname + search + hash, next, { ignoreBlocker: true })
  }), [router, scope])

  const botsQuery = useBotsQuery({ teamId, trackLifecycle: true })
  useTargetPendingBarrier(botsQuery.isLoading, 'bot')
  useTargetPendingBarrier(botsQuery.isLoading, 'workspace')
  useTargetPendingBarrier(botsQuery.isLoading, 'chat')
  const { pinned } = useSessionPreferences(
    teamId ? { scope: { teamId } } : undefined,
  )
  const activeRunsBySession = useChatRuntimeStore((state) => state.activeRunsBySession)
  const lastRuntimeBotId = useChatRuntimeStore((state) => state.activeBotId)

  const [entering, setEntering] = useState(() => consumeAppEntryAnimation())
  // File edits live outside React. Capture them when leaving, not when rendering the dialog.
  const [exit, setExit] = useState<{
    action: 'logout' | { proceed: () => void }
    hasFiles: boolean
  } | null>(null)
  const pendingExit = exit?.action ?? feedbackSwitch
  const isLogout = useRetainedValue(pendingExit === 'logout', pendingExit !== null) ?? false
  const unsavedFiles = useRetainedValue(exit?.hasFiles ?? false, pendingExit !== null) ?? false
  const exitDescription = useExitDescription({ unsavedFiles, isLogout })
  const [lastRouteBotId, setLastRouteBotId] = useState<string | null>(null)
  useEffect(() => {
    if (!entering) return
    let raf2 = 0
    const raf1 = requestAnimationFrame(() => {
      raf2 = requestAnimationFrame(() => {
        setEntering(false)
      })
    })
    return () => {
      cancelAnimationFrame(raf1)
      cancelAnimationFrame(raf2)
    }
  }, [entering])

  const rawBotById = new Map<string, BotsBot>(
    (botsQuery.data?.items ?? [])
      .filter((bot): bot is BotsBot & { id: string } => Boolean(bot.id?.trim()))
      .map((bot) => [bot.id.trim(), bot]),
  )
  const bots: BotSummary[] = toBotSummaries(botsQuery.data?.items)
  const botById = new Map<string, BotSummary>(bots.map((bot) => [bot.id, bot]))
  const botIds = bots.map((bot) => bot.id)
  const unread = useUnreadAttentionQuery({ teamId }).data?.items ?? []
  const unreadIds = new Set(unread.map((item) => item.session_id))

  const { routeHandle, routeSessionId } = parseWorkbenchPathname(pathname)
  const resolvedRouteBot = routeHandle ? resolveActiveBot(bots, routeHandle) : null
  const activeBotId = resolvedRouteBot?.id ?? null
  const teamSessionsQuery = useTeamSessionsQuery({ botIds, pinned, teamId })

  const primarySessionIdByBot = teamSessionsQuery.mainSessionByBot
  const latestPreviewByBot: Record<string, string> = {}
  const unreadByBot: Record<string, number> = {}
  const unreadSessionIds = new Set<string>()
  const pendingSessionIds = new Set<string>()

  for (const entry of teamSessionsQuery.items) {
    if (primarySessionIdByBot[entry.botId] === entry.id) {
      const preview = entry.session.title?.trim()
      if (preview) latestPreviewByBot[entry.botId] = preview
      if (entry.session.unread) unreadByBot[entry.botId] = 1
    }

    if (entry.session.unread) {
      unreadSessionIds.add(entry.id)
    }

    if (entry.session.attention_kind === 'needs_input') {
      pendingSessionIds.add(entry.id)
    }
  }

  for (const [botId, mainId] of Object.entries(primarySessionIdByBot)) {
    if (unreadIds.has(mainId)) unreadByBot[botId] = 1
  }

  const runningSessionIds = new Set<string>()
  for (const [sid, run] of Object.entries(activeRunsBySession)) {
    if (run && isRuntimeRunActive(run.status)) {
      runningSessionIds.add(sid)
    }
  }

  if (activeBotId && lastRouteBotId !== activeBotId) {
    setLastRouteBotId(activeBotId)
  }

  const activeSessionId = routeSessionId
    ? routeSessionId
    : activeBotId
      ? primarySessionIdByBot[activeBotId] ?? null
      : null

  const sessionKey = activeBotId ? buildLayoutSessionKey(activeBotId, activeSessionId) : ''
  const rightPanelAvailable = Boolean(activeBotId && sessionKey)
  const rightPanelOpen = rightPanelAvailable && Boolean(panelOpenBySession[sessionKey])

  const workspaceOpen = isMobile
    ? Boolean(workspace) && (workspace?.preview
      ? canPreviewBotSettings(workspace.preview.botId)
      : rightPanelAvailable)
    : (!isWide && rightPanelOpen)
  const compactLayerOpen = !isWide && (compactSidebarOpen || workspaceOpen)

  function openWorkspace(preview?: WorkspacePreview) {
    if (isMobile) {
      if (!preview && rightPanelAvailable && sessionKey) {
        useLayoutStore.getState().setPanelOpen(sessionKey, true)
      }
      openMobileLayer(router.history, { kind: 'workspace', scope, preview })
      return
    }
    if (rightPanelAvailable && sessionKey) {
      useLayoutStore.getState().setPanelOpen(sessionKey, true)
    }
  }

  function closeWorkspace() {
    const currentLayer = router.history.location.state.mobileLayer
    if (isMobile) {
      if (currentLayer?.kind === 'workspace') {
        if (!currentLayer.preview && rightPanelAvailable && sessionKey) {
          useLayoutStore.getState().setPanelOpen(sessionKey, false)
        }
        closeMobileLayer(router.history)
      }
      return
    }
    if (rightPanelAvailable && sessionKey) {
      useLayoutStore.getState().setPanelOpen(sessionKey, false)
    }
    if (currentLayer?.kind === 'workspace') {
      const { href, state } = router.history.location
      const next = { ...state }
      delete next.mobileLayer
      router.history.replace(href, next)
    }
  }

  const prevViewportSyncRef = useRef({
    isMobile,
    mobileWorkspace: Boolean(workspace && !workspace.preview),
    sessionKey,
  })
  useEffect(() => {
    const prev = prevViewportSyncRef.current
    const mobileWorkspace = Boolean(workspace && !workspace.preview)
    prevViewportSyncRef.current = { isMobile, mobileWorkspace, sessionKey }

    if (prev.isMobile === isMobile) {
      if (isMobile && prev.sessionKey === sessionKey && prev.mobileWorkspace && !mobileWorkspace && rightPanelAvailable && sessionKey) {
        useLayoutStore.getState().setPanelOpen(sessionKey, false)
      }
      return
    }

    if (prev.isMobile && !isMobile) {
      if (rightPanelAvailable && sessionKey) {
        useLayoutStore.getState().setPanelOpen(sessionKey, prev.mobileWorkspace)
      }
      if (router.history.location.state.mobileLayer?.kind === 'workspace') {
        const { href, state } = router.history.location
        const next = { ...state }
        delete next.mobileLayer
        router.history.replace(href, next)
      }
    } else if (!prev.isMobile && isMobile) {
      if (rightPanelOpen && !workspace && !mobileHome) {
        openMobileLayer(router.history, { kind: 'workspace', scope })
      }
    }
  }, [isMobile, mobileHome, rightPanelAvailable, rightPanelOpen, router, scope, sessionKey, workspace])
  const handlesBrowserBack = isMobile || compactLayerOpen
  useEffect(() => {
    if (!handlesBrowserBack) return
    return router.history.block({
      enableBeforeUnload: false,
      blockerFn: ({ action }) => action === 'BACK' && dismissMobileLayer('browser'),
    })
  }, [handlesBrowserBack, router])

  useLayoutEffect(() => {
    return getChatRuntimeHost().subscribeSessionPromoted(({ botId, sessionId }) => {
      useLayoutStore.getState().migrateSessionLayout(
        buildLayoutSessionKey(botId, null),
        buildLayoutSessionKey(botId, sessionId),
      )
    })
  }, [])

  useEffect(() => {
    if (!searchStr) return
    const params = new URLSearchParams(searchStr.startsWith('?') ? searchStr.slice(1) : searchStr)
    if (params.get('create_bot') !== '1') return
    params.delete('create_bot')
    const remaining = params.toString()
    const nextUrl = `${pathname}${remaining ? `?${remaining}` : ''}${normalizeLocationHash(router.state.location.hash)}`
    useLayoutStore.getState().setCreateBotOpen(true)
    router.history.replace(nextUrl, router.history.location.state)
  }, [pathname, router, searchStr])

  const workbenchTarget = useUiPageTarget(pathname === '/' ? 'workbench' : undefined)
  const targetOrchestrator = useTargetOrchestrator()
  const activeTarget = targetOrchestrator?.activeTarget ?? null
  useTargetPendingBarrier(!isMobile && !(isWide ? sidebarOpen : tabletSidebarOpen), 'chat.sessions.new')
  const handledTargetKeyRef = useRef<string | null>(null)

  useEffect(() => {
    if (!activeTarget) {
      handledTargetKeyRef.current = null
      return
    }
    if (activeTarget === 'chat.sessions.new') {
      const layout = useLayoutStore.getState()
      if (isWide) layout.setSidebarOpen(true)
      else if (!isMobile) layout.setTabletSidebarOpen(true)
      return
    }
    if (!rightPanelAvailable || !activeBotId || !sessionKey) return
    if (!activeTarget.startsWith('bot.') && !activeTarget.startsWith('workspace.') && activeTarget !== 'bot' && activeTarget !== 'workspace') {
      return
    }
    const targetRunKey = `${activeTarget}::${activeBotId}::${sessionKey}`
    if (handledTargetKeyRef.current === targetRunKey) return
    handledTargetKeyRef.current = targetRunKey

    const store = useLayoutStore.getState()
    const section = resolveBotSettingsPageFromTarget(activeTarget)
    if (section) {
      store.setBotSettingsSubpage(activeBotId, section)
      if (!isMobile) return
    } else if (activeTarget === 'bot' || activeTarget.startsWith('bot.')) {
      store.setBotSettingsSubpage(activeBotId, null)
    }
    store.openPanelTab(sessionKey, { kind: 'overview' })
    if (!isMobile) return
    const { history } = router
    const { href, state, pathname, search, hash } = history.location
    if (state.mobileLayer?.kind === 'workspace') return
    if (!state.mobileLayer && new URLSearchParams(search).has('target')) {
      // Leave a clean chat behind. Only the destination may execute the
      // deep link. TanStack batches a replace + push unless we flush here.
      const chat = stripTargetFromLocation({ pathname, searchStr: search, hash })
      history.replace(chat, state, { ignoreBlocker: true })
      history.flush()
    }
    openMobileLayer(history, { kind: 'workspace', scope }, href)
  }, [activeBotId, activeTarget, isMobile, isWide, rightPanelAvailable, router, scope, sessionKey])

  function resolveBotHandle(botId: string): string {
    const matched = botById.get(botId)
    return matched?.handle?.trim() || matched?.name?.trim() || matched?.id || botId
  }

  function navigateWithOptimisticSelection(
    targetPathname: string,
    botId: string | null,
    sessionId: string | null,
    search = '',
  ) {
    const fromPathname = pathname
    const willSwitchPath = !settingsOpen && targetPathname !== fromPathname
    // An unsaved settings form can still cancel a notification click.
    if (willSwitchPath) {
      if (document.activeElement instanceof HTMLElement && document.activeElement.closest('main')) {
        document.activeElement.blur()
      }
      setOptimisticSelection({
        fromPathname,
        targetPathname,
        botId,
        sessionId,
      })
    }
    startTransition(() => {
      const draftBotId = activeBotId ?? selection?.botId ?? lastRuntimeBotId
      const state = targetPathname === '/' && scope && draftBotId
        ? { chatSelection: { scope, botId: draftBotId, sessionId: null } }
        : undefined
      const layer = router.history.location.state.mobileLayer
      if (layer && layer.kind !== 'workspace') router.history.replace(targetPathname + search, state)
      else router.history.push(targetPathname + search, state)
      if (willSwitchPath && router.history.location.pathname === fromPathname) {
        setOptimisticSelection(null)
      }
    })
  }

  function handleSelectBot(botId: string) {
    navigateWithOptimisticSelection(buildSessionPath(resolveBotHandle(botId)), botId, null)
  }

  function openSession(botId: string, sessionId: string, notice: boolean, scheduleId?: string) {
    const params = new URLSearchParams()
    if (notice) params.set('notice', '1')
    if (scheduleId) params.set('schedule', scheduleId)
    navigateWithOptimisticSelection(
      buildSessionPath(resolveBotHandle(botId), sessionId),
      botId,
      sessionId,
      params.size ? '?' + params.toString() : '',
    )
  }

  function handleSelectSession(botId: string, sessionId: string, scheduleId?: string) {
    const inbox = queryClient.getQueryData<UnreadAttentionList>(integrationKeys.unread(teamId))
    const entry = inbox?.items?.find((item) => item.session_id === sessionId && item.bot_id === botId)
    openSession(botId, sessionId, entry?.attention_kind === 'update', scheduleId ?? entry?.schedule_id)
  }

  function handleNewSession() {
    // Until promotion, the first message and any follow-up share this draft.
    const { activeBotId: botId, focusedViewId: viewId } = useChatRuntimeStore.getState()
    if (botId && getChatRuntimeHost().engine.firstSend.entryFor({ botId, viewId })) {
      toast.info(m.chat_waitForFirstMessage())
      return
    }
    if (activeBotId) {
      setLastRouteBotId(activeBotId)
    }
    navigateWithOptimisticSelection('/', null, null)
  }

  function handleSessionDeleted(botId: string, deletedSessionId: string) {
    const layout = useLayoutStore.getState()
    layout.clearSessionPanelState(buildLayoutSessionKey(botId, deletedSessionId))
    for (const [key, tabs] of Object.entries(layout.panelTabsBySession)) {
      for (const tab of tabs) {
        if (tab.kind === 'session' && tab.botId === botId && tab.sessionId === deletedSessionId) {
          layout.closePanelTab(key, tab.id)
        }
      }
    }

    // A notification can switch the active chat while the DELETE is in flight.
    const { pathname, hash, state } = router.history.location
    const { routeHandle, routeSessionId } = parseWorkbenchPathname(pathname)
    if (!routeHandle || resolveActiveBot(bots, routeHandle)?.id !== botId) return
    const saved = state.chatSelection
    const selected = saved?.scope === scope && saved.botId === botId ? saved.sessionId : null
    if ((routeSessionId || selected) !== deletedSessionId) return

    const mainId = primarySessionIdByBot[botId]
    const nextSessionId = mainId === deletedSessionId ? undefined : mainId
    router.history.replace(buildSessionPath(resolveBotHandle(botId), nextSessionId) + hash, {
      ...state,
      chatOrigin: state.chatOrigin ?? state.__TSR_key,
      chatSelection: { scope, botId, sessionId: nextSessionId ?? null },
    })
  }

  function handleBotCreated(createdBot: CreatedBot) {
    const handle = createdBot.name?.trim() || createdBot.id?.trim() || ''
    if (handle) {
      setTabletSidebarOpen(false)
      router.history.push(buildSessionPath(handle))
    }
  }

  function handleBotDeleted(deletedBotId: string) {
    useLayoutStore.getState().clearBotLayoutState(deletedBotId)
    setLastRouteBotId((current) => current === deletedBotId ? null : current)
    if (activeBotId === deletedBotId && router.history.location.pathname === pathname) {
      router.history.replace('/')
    } else if (workspace?.preview?.botId === deletedBotId) {
      closeWorkspace()
    }
  }

  function handleOpenSettings(section?: string) {
    if (settingsPages) {
      openSettingsOverlay(router, section, undefined, { replace: false })
      return
    }
    openSettingsOverlay(router, section ?? 'providers')
  }

  function confirmDiscard(proceed: () => void) {
    if (hasUnsavedFiles()) setExit({ action: { proceed }, hasFiles: true })
    else if (!supportActions().deferSwitch(proceed)) proceed()
  }

  function clearPendingExit() {
    setExit(null)
    if (feedbackSwitch) supportActions().cancelSwitch()
  }

  async function handleConfirmExit() {
    if (!pendingExit || logoutMutation.isPending) return
    if (pendingExit !== 'logout') {
      clearPendingExit()
      pendingExit.proceed()
      return
    }
    if (!await logoutMutation.confirm()) return
    clearPendingExit()
    router.history.replace(edition.authProvider.loginPath || '/login')
  }

  function handleOpenFile(path: string, botId: string, source?: 'markdown') {
    if (!rightPanelAvailable || !sessionKey) {
      if (source === 'markdown') toast.error(m.chat_workspaceLinkUnavailable())
      return
    }
    if (source === 'markdown' && (botId !== activeBotId
      || !allowsBotPermission(getActiveBotPermissions(botId), 'workspace_read'))) {
      toast.error(m.chat_workspaceLinkUnavailable())
      return
    }
    openPanelTab(sessionKey, { kind: 'file', botId, path })
    if (!isWide) {
      openWorkspace()
    }
  }

  function handleOpenBrowserPreview(url: string) {
    if (!rightPanelAvailable || !activeBotId || !sessionKey
      || !canManageBotPermissions(getActiveBotPermissions(activeBotId))) {
      toast.error(m.chat_workspaceLinkUnavailable())
      return
    }
    openPanelTab(sessionKey, {
      kind: 'browser',
      botId: activeBotId,
      url,
      title: m.bots_desktop_browser(),
    })
    if (!isWide) {
      openWorkspace()
    }
  }

  function canPreviewBotSettings(botId: string) {
    return botById.has(botId) && canManageBotPermissions(getActiveBotPermissions(botId))
  }

  function handleOpenBotSettings(botId: string, section: BotSettingsSectionId = DEFAULT_BOT_SETTINGS_SECTION) {
    const normalizedBotId = botId.trim()
    if (!normalizedBotId) return

    const current = normalizedBotId === activeBotId
    if (isMobile) {
      if (!canPreviewBotSettings(normalizedBotId)) return
      const target = {
        botId: normalizedBotId,
        sessionId: current ? activeSessionId : (primarySessionIdByBot[normalizedBotId] ?? null),
      }
      openPanelTab(buildLayoutSessionKey(target.botId, target.sessionId), { kind: 'overview' })
      openWorkspace(current ? undefined : target)
    } else if (!current) {
      router.history.push(buildSessionPath(resolveBotHandle(normalizedBotId)))
    }
    setBotSettingsSubpage(normalizedBotId, section)
  }

  function handleOpenSubSession(botId: string, subSessionId: string) {
    if (!rightPanelAvailable || !sessionKey) return
    openPanelTab(sessionKey, {
      kind: 'session',
      botId,
      sessionId: subSessionId,
    })
    if (!isWide) {
      openWorkspace()
    }
  }

  function handleToggleRightPanel() {
    if (!rightPanelAvailable || !sessionKey) return
    togglePanel(sessionKey)
  }

  function getActiveBotPermissions(botId: string): readonly string[] | undefined {
    const detailed = queryClient.getQueryData<BotsBot>(botKeys.detail(teamId, botId))
    return detailed?.current_user_permissions ?? rawBotById.get(botId)?.current_user_permissions
  }

  // Bot settings open over the transcript without changing the global settings hash.
  const botSettingsOpen = useLayoutStore((state) => Boolean(
    activeBotId && state.botSettingsSubpageByBot[activeBotId],
  ))
  const UpgradeWelcome = edition.slots.upgradeWelcome
  const welcome = useUpgradeWelcome(
    UpgradeWelcome ? scope : '',
    {
      blocked: Boolean(hash || activeTarget || pendingExit || feedbackOpen || botSettingsOpen
        || createBotOpen || (!botsQuery.isPending && bots.length === 0) || (pathname !== '/' && !routeHandle)),
      workspaceOpen,
      searchStr,
      searchOpen,
    },
  )

  const welcomeBot = welcome.open
    ? resolvedRouteBot ?? botById.get(selection?.botId ?? readDraftBot(scope) ?? lastRuntimeBotId ?? '') ?? bots[0]
    : undefined

  // 1.0 put the bot in the URL and kept the selected conversation in the tab.
  // An explicit session link or a new-chat draft (pending 1.0 or already migrated
  // into 1.5's composer underneath the welcome modal) takes precedence.
  const draftScope = usePreferencesScope({ teamId })
  const hasWelcomeComposerDraft = useHasComposerDraft(welcomeBot?.id ?? '', 'primary', null, draftScope)
  const pendingWelcomeDraft = usePendingLegacyDraft(welcomeBot?.id ?? '', null, { scope: draftScope })
  const welcomeDraft = hasWelcomeComposerDraft || Boolean(pendingWelcomeDraft)
  const enterBot = pathname === '/' && !welcomeDraft
  const lastChat = welcomeBot && !routeSessionId && (enterBot || resolvedRouteBot)
    ? legacyUpgrade().readActiveChat(scope, welcomeBot.id)
    : undefined
  const resumeChat = lastChat ? teamSessionsQuery.items.find(({ id, session }) =>
    id === lastChat.sessionId && canSelectMain(session, welcomeBot, lastChat.userId),
  ) : undefined

  useAppShortcuts({
    enabled: !welcome.open,
    pathname,
    getHash: () => router.state.location.hash,
    handlers: {
      toggleSidebar: () => {
        if (isWide) {
          toggleSidebar()
        } else {
          setCompactSidebarOpen(!compactSidebarOpen)
        }
      },
      openSearch: () => {
        toggleSearch()
      },
      openSettings: () => {
        const parsed = parseSettingsHash(router.state.location.hash)
        if (parsed && parsed.section !== 'feedback') {
          if (settingsPages) backOrSettingsOverlay(router, null)
          else closeSettingsOverlay(router, { replace: true })
        } else {
          handleOpenSettings()
        }
      },
      newChatSession: () => {
        handleNewSession()
      },
      focusChatInput: () => {
        const input = document.querySelector<HTMLTextAreaElement>(
          'main textarea:not([disabled]):not([readonly])',
        )
        if (!input) return false
        input.focus()
        return true
      },
      saveActiveFile: () => {
        const saveEvent = new CustomEvent('memoh:save-active-file', { cancelable: true })
        window.dispatchEvent(saveEvent)
        return saveEvent.defaultPrevented
      },
      closeCurrentWorkspaceTab: () => {
        if (!rightPanelAvailable || !sessionKey) return false
        const store = useLayoutStore.getState()
        const panelVisible = isWide
          ? Boolean(store.panelOpenBySession[sessionKey])
          : workspaceOpen
        if (!panelVisible) return false
        const activeId = store.activePanelTabBySession[sessionKey]
        const tabs = store.panelTabsBySession[sessionKey] ?? []
        const activeTab = tabs.find((tab) => tab.id === activeId)
        if (!activeTab || activeTab.kind === 'overview') return false
        const closeEvent = new CustomEvent('memoh:close-workspace-tab', {
          cancelable: true,
          detail: { tabId: activeTab.id },
        })
        window.dispatchEvent(closeEvent)
        if (!closeEvent.defaultPrevented) {
          store.closePanelTab(sessionKey, activeTab.id)
        }
        return true
      },
      nextWorkspaceTab: () => {
        if (!rightPanelAvailable || !sessionKey) return false
        const store = useLayoutStore.getState()
        const tabs = store.panelTabsBySession[sessionKey] ?? []
        if (tabs.length < 2) return false
        const currentId = store.activePanelTabBySession[sessionKey]
        const idx = tabs.findIndex((tab) => tab.id === currentId)
        const nextTab = tabs[(idx + 1 + tabs.length) % tabs.length]
        if (!nextTab) return false
        store.setActivePanelTab(sessionKey, nextTab.id)
        if (isWide) {
          store.setPanelOpen(sessionKey, true)
        } else {
          openWorkspace()
        }
        return true
      },
      previousWorkspaceTab: () => {
        if (!rightPanelAvailable || !sessionKey) return false
        const store = useLayoutStore.getState()
        const tabs = store.panelTabsBySession[sessionKey] ?? []
        if (tabs.length < 2) return false
        const currentId = store.activePanelTabBySession[sessionKey]
        const idx = tabs.findIndex((tab) => tab.id === currentId)
        const prevTab = tabs[(idx <= 0 ? tabs.length - 1 : idx - 1)]
        if (!prevTab) return false
        store.setActivePanelTab(sessionKey, prevTab.id)
        if (isWide) {
          store.setPanelOpen(sessionKey, true)
        } else {
          openWorkspace()
        }
        return true
      },
      showSessions: () => {
        if (isWide) {
          useLayoutStore.getState().setSidebarOpen(true)
        } else {
          setCompactSidebarOpen(true)
        }
        return true
      },
      showSchedule: () => {
        if (!rightPanelAvailable || !activeBotId || !sessionKey) return false
        handleOpenBotSettings(activeBotId, 'schedules')
        return true
      },
      showSupermarket: () => {
        openSettingsOverlay(router, 'supermarket', undefined, { replace: !isMobile })
        return true
      },
      newTerminal: () => {
        if (!rightPanelAvailable || !activeBotId || !sessionKey) return false
        if (!allowsBotPermission(getActiveBotPermissions(activeBotId), 'workspace_exec')) {
          return false
        }
        openPanelTab(sessionKey, {
          kind: 'terminal',
          botId: activeBotId,
          title: m.bots_tabs_terminal(),
        })
        if (!isWide) {
          openWorkspace()
        }
        return true
      },
      newBrowser: () => {
        if (!rightPanelAvailable || !activeBotId || !sessionKey) return false
        if (!canManageBotPermissions(getActiveBotPermissions(activeBotId))) {
          return false
        }
        openPanelTab(sessionKey, {
          kind: 'browser',
          botId: activeBotId,
          title: m.bots_desktop_browser(),
        })
        if (!isWide) {
          openWorkspace()
        }
        return true
      },
      showFiles: () => {
        if (!rightPanelAvailable || !activeBotId || !sessionKey) return false
        if (!allowsBotPermission(getActiveBotPermissions(activeBotId), 'workspace_read')) {
          return false
        }
        openPanelTab(sessionKey, {
          kind: 'files',
          botId: activeBotId,
          title: m.chat_files(),
        })
        if (!isWide) {
          openWorkspace()
        }
        return true
      },
      closeOverlay: () => {
        if (
          settingsOpen
          || searchOpen
          || createBotOpen
          || (!isMobile && botSettingsOpen)
          || feedbackOpen
          || pendingExit !== null
          || hasOpenTransientOverlay()
        ) {
          return false
        }
        if (isMobile) {
          return dismissMobileLayer()
        }
        if (workspaceOpen) {
          closeWorkspace()
          return true
        }
        if (compactSidebarOpen) {
          setCompactSidebarOpen(false)
          return true
        }
        return false
      },
    },
  })

  const HeaderBadge = edition.slots.headerBadge
  const SupportDialogSlot = edition.slots.supportDialog

  const compactHeaderLeading = !isWide ? (
    isMobile ? (
      <MobileTopBarButton
        data-upgrade-sidebar=""
        data-mobile-layer-trigger
        label={m.sidebar_home()}
        className="ml-[var(--desktop-traffic-light-inset,0px)]"
        onClick={() => setCompactSidebarOpen(true)}
      >
        <ChevronLeft size={24} strokeWidth={1.9} aria-hidden="true" />
      </MobileTopBarButton>
    ) : (
      <div className="ml-[var(--desktop-traffic-light-inset,0px)] flex items-center">
        <IconButton
          data-upgrade-sidebar="" label={m.settings_keyboard_commands_toggleSidebar_label()}
          size="lg"
          tip={false}
          onClick={() => setCompactSidebarOpen(true)}
        >
          <PanelLeft size={18} strokeWidth={1.65} aria-hidden="true" />
        </IconButton>
      </div>
    )
  ) : undefined

  const headerTrailing = isWide ? (
    HeaderBadge ? <HeaderBadge /> : undefined
  ) : (
    <>
      {HeaderBadge && <HeaderBadge />}
      {isMobile && activeBotId && <NewSessionButton mobile onClick={handleNewSession} />}
      {rightPanelAvailable && (
        isMobile ? (
          <MobileTopBarButton data-mobile-layer-trigger data-upgrade-workspace="" label={m.settings_keyboard_scopes_workspace()} onClick={() => openWorkspace()}>
            <PanelRight size={20} strokeWidth={1.75} aria-hidden="true" />
          </MobileTopBarButton>
        ) : (
          <IconButton
            data-upgrade-workspace="" label={m.settings_keyboard_scopes_workspace()}
            size="lg"
            tip={false}
            onClick={() => openWorkspace()}
          >
            <PanelRight size={18} strokeWidth={1.65} aria-hidden="true" />
          </IconButton>
        )
      )}
    </>
  )

  const viewedSession = useRef<string | null>(null)
  const covered = welcome.open || settingsOpen || searchOpen || createBotOpen || (!isMobile && botSettingsOpen)
    || compactLayerOpen
  const isSwitchingChat = Boolean(activeOptimistic)
  const content = (
    <SessionViewer value={covered ? null : viewedSession}>
      <div
        inert={isSwitchingChat || undefined}
        aria-busy={isSwitchingChat || undefined}
        onKeyDownCapture={isSwitchingChat ? blockSwitchingInteraction : undefined}
        onSubmitCapture={isSwitchingChat ? blockSwitchingInteraction : undefined}
        onClickCapture={isSwitchingChat ? blockSwitchingInteraction : undefined}
        className="flex min-h-0 min-w-0 flex-1 flex-col"
      >
        <ChatPage
          routeHandle={routeHandle}
          routeSessionId={routeSessionId}
          teamId={teamId}
          initialDraftBotId={lastRouteBotId ?? lastRuntimeBotId}
          reserveLeadingNav={isWide && (!sidebarOpen || (sidebarCompact && hasMacChrome))}
          reserveTrailingNav={isWide && rightPanelAvailable && !rightPanelOpen}
          headerLeading={compactHeaderLeading}
          headerTrailing={headerTrailing}
          onOpenFile={handleOpenFile}
          onOpenBrowserPreview={handleOpenBrowserPreview}
          onOpenBotSettings={handleOpenBotSettings}
          onOpenSubSession={handleOpenSubSession}
          onRequestCreateBot={() => setCreateBotOpen(true)}
        />
        {children}
      </div>
    </SessionViewer>
  )

  const sidebarActiveBotId = activeOptimistic ? activeOptimistic.botId : activeBotId
  const sidebarActiveSessionId = activeOptimistic
    ? (activeOptimistic.sessionId
      ?? (activeOptimistic.botId ? (primarySessionIdByBot[activeOptimistic.botId] ?? null) : null))
    : activeSessionId
  const sidebarActiveSidebarBotId =
    sidebarActiveBotId
    && (!sidebarActiveSessionId || sidebarActiveSessionId === primarySessionIdByBot[sidebarActiveBotId])
      ? sidebarActiveBotId
      : null

  const sidebarProps = {
    bots,
    sessions: teamSessionsQuery,
    activeBotId: sidebarActiveBotId,
    activeSidebarBotId: sidebarActiveSidebarBotId,
    activeSessionId: sidebarActiveSessionId,
    primarySessionIdByBot,
    unreadByBot,
    latestPreviewByBot,
    unreadSessionIds,
    runningSessionIds,
    pendingSessionIds,
    teamId,
    edition,
    onSelectBot: handleSelectBot,
    onOpenBotSettings: handleOpenBotSettings,
    onSelectSession: handleSelectSession,
    onNewSession: handleNewSession,
    onSessionDeleted: handleSessionDeleted,
    onOpenSearch: () => setSearchOpen(true),
    onRequestCreateBot: () => setCreateBotOpen(true),
    onOpenSettings: handleOpenSettings,
    onLogout: () => setExit({ action: 'logout', hasFiles: hasUnsavedFiles() }),
  }

  return (
    <>
      <FileEditGuard value={{ hasChanges: hasUnsavedFiles, hasOpenPath, confirmDiscard }}>
        <div
          {...workbenchTarget}
          className="fixed inset-x-0 top-[var(--app-viewport-top,0px)] h-[var(--app-viewport-height,100dvh)] overflow-clip"
        >
          <div
            className={cn(
              'h-full motion-safe:transition-[opacity,scale] motion-safe:duration-[450ms] motion-safe:ease-out',
              entering ? 'scale-[1.15] opacity-0' : 'scale-100 opacity-100',
            )}
          >
            {!isMobile ? (
              <WideShell
                isWide={isWide}
                sidebarProps={sidebarProps}
                activeBotId={activeBotId}
                activeSessionId={activeSessionId}
                sessionKey={sessionKey}
                rightPanelAvailable={rightPanelAvailable}
                rightPanelOpen={rightPanelOpen}
                teamId={teamId}
                onToggleRightPanel={handleToggleRightPanel}
                onCloseOverlayRightPanel={closeWorkspace}
                onBotDeleted={handleBotDeleted}
              >
                {content}
              </WideShell>
            ) : (
              <CompactShell
                sidebarProps={sidebarProps}
                activeBotId={activeBotId}
                fallbackBotId={selection?.botId ?? lastRouteBotId ?? lastRuntimeBotId}
                activeSessionId={activeSessionId}
                sessionKey={sessionKey}
                rightPanelAvailable={rightPanelAvailable}
                teamId={teamId}
                workspaceOpen={workspaceOpen}
                preview={workspaceOpen ? workspace?.preview : undefined}
                onCloseWorkspace={closeWorkspace}
                sidebarOpen={compactSidebarOpen}
                onSidebarOpenChange={setCompactSidebarOpen}
                onBotDeleted={handleBotDeleted}
              >
                {content}
              </CompactShell>
            )}
          </div>
        </div>
        <SettingsOverlay
          edition={edition}
          supportDialog={SupportDialogSlot && <SupportDialogSlot deferAnnouncements={welcome.deferAnnouncements} />}
        />
      </FileEditGuard>
      {UpgradeWelcome && welcomeBot && (
        <UpgradeWelcome
          key={scope}
          bot={welcomeBot}
          resumeTitle={resumeChat && (resumeChat.session.title?.trim() || m.chat_untitledSession())}
          onEnter={(mode) => {
            welcome.markSeen()
            if (mode === 'resume') {
              if (!resumeChat) return
              if (!isWide) setTabletSidebarOpen(false)
              handleSelectSession(welcomeBot.id, resumeChat.id)
              return
            }
            if (!enterBot) return
            if (!isWide) setTabletSidebarOpen(false)
            handleSelectBot(welcomeBot.id)
          }}
          onDismiss={welcome.dismiss}
        />
      )}
      <AttentionNotificationBridge
        teamId={teamId}
        sessions={teamSessionsQuery.items}
        viewedSession={viewedSession}
        onNavigateToSession={openSession}
      />

      <ConfirmDialog
        open={pendingExit !== null}
        onOpenChange={(open) => {
          if (!open && !logoutMutation.isPending) clearPendingExit()
        }}
        title={isLogout ? m.auth_logout() : feedbackSwitch ? (supportActions().switchLabel?.(m) ?? (supportActions().switchTitle?.(m) ?? m.common_confirm())) : (supportActions().switchTitle?.(m) ?? m.common_confirm())}
        description={exitDescription}
        cancelLabel={m.common_cancel()}
        confirmLabel={isLogout ? m.auth_logout() : m.chat_unsaved_dontSave()}
        size="sm"
        cancelDisabled={logoutMutation.isPending}
        loading={logoutMutation.isPending}
        onConfirm={handleConfirmExit}
      />

      <SearchDialog
        key={teamId}
        botById={botById}
        sessions={teamSessionsQuery}
        open={searchOpen}
        onOpenChange={setSearchOpen}
        onSelectSession={(botId, sessionId) => {
          setTabletSidebarOpen(false)
          handleSelectSession(botId, sessionId)
        }}
      />

      <CreateBotDialog
        bots={bots}
        open={createBotOpen}
        usePlatformDefault={edition.authProvider.supportsPlatformAccount}
        onOpenChange={setCreateBotOpen}
        onCreated={handleBotCreated}
        teamId={teamId}
      />
    </>
  )
}
