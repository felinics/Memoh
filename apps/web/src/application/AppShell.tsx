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
import { useRouter, useRouterState } from '@tanstack/react-router'
import { ChevronLeft, PanelLeft } from 'lucide-react'
import { startTransition, useEffect, useLayoutEffect, useRef, useState, type ReactNode } from 'react'
import { useCurrentTeamId, useSessionPreferences, useTeamSessionsQuery, useWorkspaceSessionKey } from '@/data'
import { activeEdition, type Edition } from '@/editions'
import { getBrowserHost } from '@/infra/browser-host'
import { useMessages } from '@/infra/i18n'
import { dismissMobileLayer, hasOpenTransientOverlay, useMobileBackHandler } from '@/infra/mobile-back-stack'
import { SessionViewer } from '@/modules/chat'
import { NewSessionButton } from '@/modules/chat/session-list/NewSessionButton'
import { ChatPage } from '@/pages/chat'
import { SettingsOverlay } from '@/pages/settings'
import {
  backOrSettingsOverlay,
  buildSessionPath,
  closeSettingsOverlay,
  consumeAppEntryAnimation,
  isWorkbenchPathname,
  openSettingsOverlay,
  parseSettingsHash,
  useSettingsPages,
} from '@/shared/routing'
import { canGoBackInApp } from '@/shared/routing/mobile-layer'
import { useConfirmedLogout } from '@/shared/routing/use-confirmed-logout'
import { useTargetOrchestrator } from '@/shared/targets'
import { CompactShell } from './compact'
import { useIsWideViewport, useLayoutStore } from './layout'
import { AttentionNotificationBridge } from './notifications/useAttentionNotifications'
import { SearchDialog } from './search'
import { useAppShortcuts } from './shortcuts'
import { WideShell } from './wide'
import { WorkspaceAccess } from './WorkspaceAccess'

declare module '@tanstack/react-router' {
  interface HistoryState {
    mobileHome?: boolean
  }
}

function sessionFromPath(pathname: string): string {
  const part = /^\/@[^/]+\/([^/]+)\/?$/.exec(pathname)?.[1]
  if (!part) return ''
  try {
    return decodeURIComponent(part).trim()
  } catch {
    return part.trim()
  }
}

export interface AppShellProps {
  readonly edition?: Edition
  readonly children: ReactNode
}

export function AppShell({ edition = activeEdition, children }: AppShellProps) {
  const scope = useWorkspaceSessionKey()
  // The router publishes a requested URL before it verifies the destination's membership.
  const leavingWorkspace = useRouterState({ select: ({ location, status }) => {
    const owner = location.state.chatSelection?.scope
    return status === 'pending' && (!isWorkbenchPathname(location.pathname) || Boolean(owner && owner !== scope)
      || new URLSearchParams(location.searchStr).has('team_id'))
  } })
  const shell = leavingWorkspace ? null : <ActiveAppShell key={scope} edition={edition} scope={scope}>{children}</ActiveAppShell>
  return edition.authProvider.supportsMultiTeam ? <WorkspaceAccess>{shell}</WorkspaceAccess> : shell
}

function ActiveAppShell({ edition = activeEdition, children, scope }: AppShellProps & { scope: string }) {
  const m = useMessages()
  const router = useRouter()
  const { teamId } = useCurrentTeamId()
  const isMobile = useIsMobileViewport()
  const settingsPages = useSettingsPages()
  const isWide = useIsWideViewport() && !isMobile
  const logoutMutation = useConfirmedLogout()
  const pathname = useRouterState({ select: ({ location }) => location.pathname })
  const settingsOpen = useRouterState({ select: ({ location }) => Boolean(parseSettingsHash(location.hash)) })
  const mobileHome = useRouterState({ select: ({ location }) => location.state.mobileHome === true })

  const sidebarOpen = useLayoutStore((state) => state.sidebarOpen)
  const sidebarCompact = useLayoutStore((state) => state.sidebarWidth === PUSH_DRAWER_DEFAULTS.left.compactWidth)
  const hasMacChrome = getBrowserHost().getRuntimeConfig().capabilities.nativeWindowChrome
  const tabletSidebarOpen = useLayoutStore((state) => state.tabletSidebarOpen)
  const compactSidebarOpen = isMobile ? mobileHome : tabletSidebarOpen
  const searchOpen = useLayoutStore((state) => state.searchOpen)
  const toggleSidebar = useLayoutStore((state) => state.toggleSidebar)
  const setTabletSidebarOpen = useLayoutStore((state) => state.setTabletSidebarOpen)
  const setSearchOpen = useLayoutStore((state) => state.setSearchOpen)
  const toggleSearch = useLayoutStore((state) => state.toggleSearch)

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

  useMobileBackHandler((source) => {
    if (source !== 'shortcut' || !router.history.canGoBack()) return false
    router.history.back()
    return true
  }, true, -1)

  // Settings and mobile home share the transcript underneath. A promoted draft or
  // an archived conversation supersedes older copies of that history entry.
  useLayoutEffect(() => router.subscribe('onBeforeNavigate', ({ fromLocation: from, toLocation: to }) => {
    if (!from || from.state.__TSR_index === to.state.__TSR_index) return
    const origin = from.state.chatOrigin ?? from.state.__TSR_key
    if (!origin || origin !== (to.state.chatOrigin ?? to.state.__TSR_key)) return
    if (from.pathname === to.pathname) return
    const { search, hash, state } = router.history.location
    const next = { ...state, chatOrigin: origin, chatSelection: from.state.chatSelection }
    router.history.replace(from.pathname + search + hash, next, { ignoreBlocker: true })
  }), [router])

  const { pinned } = useSessionPreferences(teamId ? { scope: { teamId } } : undefined)
  const teamSessionsQuery = useTeamSessionsQuery({ pinned, teamId })
  const routeSessionId = sessionFromPath(pathname)
  // A direct URL has no workspace in its path. Bind the committed visit only;
  // the access gate can still redirect or switch teams while a URL is pending.
  const visit = useRouterState({ select: ({ resolvedLocation }) => resolvedLocation?.state.__TSR_key })
  useLayoutEffect(() => {
    const { history } = router
    const { href, state, pathname: currentPath } = history.location
    if (!scope || !visit || state.__TSR_key !== visit || pathname !== currentPath || state.chatSelection) return
    history.replace(href, {
      ...state,
      chatSelection: { scope, botId: 'default', sessionId: routeSessionId || null },
    })
  }, [router, scope, visit, pathname, routeSessionId])

  const runningSessionIds = new Set<string>()
  for (const { id, session } of teamSessionsQuery.items) {
    if (session.turnOpen) runningSessionIds.add(id)
  }

  const [entering, setEntering] = useState(() => consumeAppEntryAnimation())
  useEffect(() => {
    if (!entering) return
    let raf2 = 0
    const raf1 = requestAnimationFrame(() => {
      raf2 = requestAnimationFrame(() => setEntering(false))
    })
    return () => {
      cancelAnimationFrame(raf1)
      cancelAnimationFrame(raf2)
    }
  }, [entering])

  const [logoutOpen, setLogoutOpen] = useState(false)
  async function handleConfirmLogout() {
    if (!logoutOpen || logoutMutation.isPending) return
    if (!await logoutMutation.confirm()) return
    setLogoutOpen(false)
    router.history.replace(edition.authProvider.loginPath)
  }

  useEffect(() => {
    if (!isMobile && !compactSidebarOpen) return
    return router.history.block({
      enableBeforeUnload: false,
      blockerFn: ({ action }) => action === 'BACK' && dismissMobileLayer('browser'),
    })
  }, [isMobile, compactSidebarOpen, router])

  const workbenchTarget = useUiPageTarget(pathname === '/' ? 'workbench' : undefined)
  const activeTarget = useTargetOrchestrator()?.activeTarget
  useTargetPendingBarrier(!isMobile && !(isWide ? sidebarOpen : tabletSidebarOpen), 'chat.sessions.new')
  useEffect(() => {
    if (activeTarget !== 'chat.sessions.new') return
    const layout = useLayoutStore.getState()
    if (isWide) layout.setSidebarOpen(true)
    else if (!isMobile) layout.setTabletSidebarOpen(true)
  }, [activeTarget, isMobile, isWide])

  function navigateToChat(sessionId: string | null) {
    const path = sessionId ? buildSessionPath('default', sessionId) : '/'
    const { history } = router
    const current = history.location
    const { mobileHome, mobileLayer } = current.state
    if (sessionId === (sessionFromPath(current.pathname) || null)) {
      if (isMobile && mobileHome) setCompactSidebarOpen(false)
      return
    }
    if (document.activeElement instanceof HTMLElement && document.activeElement.closest('main')) {
      document.activeElement.blur()
    }
    startTransition(() => {
      const state = { chatSelection: { scope, botId: 'default', sessionId } }
      if (mobileHome || mobileLayer?.kind === 'chat-switcher') history.replace(path, state)
      else history.push(path, state)
    })
  }

  function handleSelectSession(_botId: string, sessionId: string) {
    navigateToChat(sessionId)
  }
  function handleNewSession() {
    navigateToChat(null)
  }
  function handleSessionDeleted(botId: string, deletedSessionId: string) {
    const { pathname, hash, state } = router.history.location
    if (sessionFromPath(pathname) !== deletedSessionId || (state.chatSelection && state.chatSelection.scope !== scope)) return
    router.history.replace('/' + hash, {
      ...state,
      chatOrigin: state.chatOrigin ?? state.__TSR_key,
      chatSelection: { scope, botId, sessionId: null },
    })
  }
  function handleOpenSettings(section?: string) {
    openSettingsOverlay(router, section, undefined, { replace: !settingsPages })
  }

  useAppShortcuts({
    pathname,
    getHash: () => router.state.location.hash,
    handlers: {
      toggleSidebar: () => isWide ? toggleSidebar() : setCompactSidebarOpen(!compactSidebarOpen),
      openSearch: toggleSearch,
      openSettings: () => {
        if (!settingsOpen) handleOpenSettings()
        else if (settingsPages) backOrSettingsOverlay(router, null)
        else closeSettingsOverlay(router, { replace: true })
      },
      newChatSession: handleNewSession,
      focusChatInput: () => {
        const input = document.querySelector<HTMLTextAreaElement>('main textarea:not([disabled]):not([readonly])')
        if (!input) return false
        input.focus()
        return true
      },
      showSessions: () => {
        if (isWide) useLayoutStore.getState().setSidebarOpen(true)
        else setCompactSidebarOpen(true)
        return true
      },
      closeOverlay: () => {
        if (settingsOpen || searchOpen || logoutOpen || hasOpenTransientOverlay()) return false
        if (isMobile) return dismissMobileLayer('shortcut')
        if (!compactSidebarOpen) return false
        setCompactSidebarOpen(false)
        return true
      },
    },
  })

  const compactHeaderLeading = !isWide ? (
    isMobile ? (
      <MobileTopBarButton
        data-mobile-layer-trigger
        label={m.sidebar_home()}
        className="ml-[var(--desktop-traffic-light-inset,0px)]"
        onClick={() => setCompactSidebarOpen(true)}
      >
        <ChevronLeft size={24} strokeWidth={1.9} aria-hidden="true" />
      </MobileTopBarButton>
    ) : (
      <div className="ml-[var(--desktop-traffic-light-inset,0px)] flex items-center">
        <IconButton label={m.settings_keyboard_commands_toggleSidebar_label()} size="lg" tip={false} onClick={() => setCompactSidebarOpen(true)}>
          <PanelLeft size={18} strokeWidth={1.65} aria-hidden="true" />
        </IconButton>
      </div>
    )
  ) : undefined

  const viewedSession = useRef<string | null>(null)
  const covered = settingsOpen || searchOpen || (!isWide && compactSidebarOpen)
  const content = (
    <SessionViewer value={covered ? null : viewedSession}>
      <ChatPage
        routeSessionId={routeSessionId}
        sessions={teamSessionsQuery}
        onSelectSession={(id) => handleSelectSession('default', id)}
        onNewSession={handleNewSession}
        onSessionDeleted={handleSessionDeleted}
        reserveLeadingNav={isWide && (!sidebarOpen || (sidebarCompact && hasMacChrome))}
        headerLeading={compactHeaderLeading}
        headerTrailing={isMobile && routeSessionId ? <NewSessionButton mobile onClick={handleNewSession} /> : undefined}
      />
      {children}
    </SessionViewer>
  )
  const sidebarProps = {
    sessions: teamSessionsQuery,
    activeBotId: routeSessionId ? 'default' : null,
    activeSessionId: routeSessionId || null,
    runningSessionIds,
    teamId,
    edition,
    onSelectSession: handleSelectSession,
    onNewSession: handleNewSession,
    onSessionDeleted: handleSessionDeleted,
    onOpenSearch: () => setSearchOpen(true),
    onOpenSettings: handleOpenSettings,
    onLogout: () => setLogoutOpen(true),
  }
  return (
    <>
      <div {...workbenchTarget} className="fixed inset-x-0 top-[var(--app-viewport-top,0px)] h-[var(--app-viewport-height,100dvh)] overflow-clip">
        <div className={cn(
          'h-full motion-safe:transition-[opacity,scale] motion-safe:duration-[450ms] motion-safe:ease-out',
          entering ? 'scale-[1.15] opacity-0' : 'scale-100 opacity-100',
        )}>
          {isMobile ? (
            <CompactShell
              sidebarProps={sidebarProps}
              activeSessionId={sidebarProps.activeSessionId}
              teamId={teamId}
              sidebarOpen={compactSidebarOpen}
              onSidebarOpenChange={setCompactSidebarOpen}
            >
              {content}
            </CompactShell>
          ) : <WideShell isWide={isWide} sidebarProps={sidebarProps}>{content}</WideShell>}
        </div>
      </div>
      <SettingsOverlay edition={edition} />
      <AttentionNotificationBridge viewedSession={viewedSession} onNavigateToSession={handleSelectSession} />
      <ConfirmDialog
        open={logoutOpen}
        onOpenChange={(open) => { if (!open && !logoutMutation.isPending) setLogoutOpen(false) }}
        title={m.auth_logout()}
        description={m.auth_logoutConfirm()}
        cancelLabel={m.common_cancel()}
        confirmLabel={m.auth_logout()}
        size="sm"
        cancelDisabled={logoutMutation.isPending}
        loading={logoutMutation.isPending}
        onConfirm={handleConfirmLogout}
      />
      <SearchDialog
        key={teamId}
        sessions={teamSessionsQuery}
        open={searchOpen}
        onOpenChange={setSearchOpen}
        onSelectSession={(botId, sessionId) => {
          setTabletSidebarOpen(false)
          handleSelectSession(botId, sessionId)
        }}
      />
    </>
  )
}
