import {
  IconButton,
  MobileSheetDismissContext,
  cn,
  useIsMobileViewport,
} from '@memohai/ui'
import { X } from 'lucide-react'
import { useEffect, useLayoutEffect, useRef, useState, type ReactNode, type RefObject } from 'react'
import { buildLayoutSessionKey, useLayoutStore } from '@/application/layout'
import {
  RightPanelHost,
  SidebarContent,
  type SidebarContentProps,
} from '@/application/shell'
import { UserAccountMenuActionScope } from '@/application/shell/UserAccountMenu'
import { useWorkspaceSessionKey } from '@/data'
import { useMessages } from '@/infra/i18n'
import { useMobileBackHandler } from '@/infra/mobile-back-stack'
import type { WorkspacePreview } from '@/shared/routing/mobile-layer'
import { MobileHome } from './MobileHome'
import { MobileNavPager } from './MobileNavPager'

function useDrawerFocus(open: boolean, panel: RefObject<HTMLElement | null>) {
  useLayoutEffect(() => {
    if (!open || !panel.current) return
    const trigger = document.activeElement
    const drawer = panel.current
    drawer.focus({ preventScroll: true })
    return () => {
      // React removes inert from the underlying page during this same commit.
      queueMicrotask(() => {
        const active = document.activeElement
        if (active !== document.body && !drawer.contains(active)) return
        if (trigger instanceof HTMLElement && trigger.isConnected) trigger.focus({ preventScroll: true })
      })
    }
  }, [open, panel])
}

interface MobileRightWorkspaceSheetProps {
  readonly preview?: WorkspacePreview
  readonly open: boolean
  readonly ariaLabel: string
  readonly onClose: () => void
  readonly activeBotId: string | null
  readonly activeSessionId: string | null
  readonly sessionKey: string
  readonly keepMounted: boolean
  readonly teamId?: string
  readonly onOpenSessionInMain: (botId: string, sessionId: string, scheduleId?: string) => void
  readonly onBotDeleted?: (botId: string) => void
}

// Keep the active workspace mounted so terminal and browser sessions survive closing.
function MobileRightWorkspaceSheet({
  open,
  preview,
  ariaLabel,
  onClose,
  activeBotId,
  activeSessionId,
  sessionKey,
  keepMounted,
  teamId,
  onOpenSessionInMain,
  onBotDeleted,
}: MobileRightWorkspaceSheetProps) {
  const sheetRef = useRef<HTMLDivElement>(null)
  useDrawerFocus(open, sheetRef)
  const drawerState = open ? 'open' : 'closed'
  return (
    <div
      ref={sheetRef}
      tabIndex={-1}
      role={open ? 'dialog' : undefined}
      aria-modal={open || undefined}
      aria-label={ariaLabel}
      aria-hidden={!open || undefined}
      inert={!open || undefined}
      data-mobile-back-managed="true"
      className="ui-mobile-fade surface-neutral-scope absolute inset-0 z-40 flex flex-col bg-page text-ink aria-hidden:pointer-events-none aria-hidden:opacity-0"
    >
      <MobileSheetDismissContext.Provider value={onClose}>
        {/* Inspecting another Bot must not disconnect the current workspace's live tabs. */}
        {(activeBotId || keepMounted) && (
          <div className={preview || !activeBotId ? 'hidden' : 'contents'}>
            <RightPanelHost
              botId={activeBotId ?? ''}
              sessionId={activeBotId ? activeSessionId : null}
              sessionKey={activeBotId ? sessionKey : ''}
              teamId={teamId}
              drawerState={preview || !activeBotId ? 'closed' : drawerState}
              onOpenSessionInMain={onOpenSessionInMain}
              onBotDeleted={onBotDeleted}
            />
          </div>
        )}
        {preview && (
          <RightPanelHost
            key={preview.botId}
            botId={preview.botId}
            sessionId={preview.sessionId}
            sessionKey={buildLayoutSessionKey(preview.botId, preview.sessionId)}
            teamId={teamId}
            drawerState={drawerState}
            onOpenSessionInMain={onOpenSessionInMain}
            onBotDeleted={onBotDeleted}
          />
        )}
      </MobileSheetDismissContext.Provider>
    </div>
  )
}

export interface CompactShellProps {
  readonly sidebarProps: Omit<
    SidebarContentProps,
    'headerVisible' | 'drawerActions' | 'trailingHeaderAction' | 'mobile'
  >
  readonly activeBotId: string | null
  readonly fallbackBotId?: string | null
  readonly activeSessionId: string | null
  readonly sessionKey: string
  readonly rightPanelAvailable: boolean
  readonly teamId?: string
  readonly workspaceOpen: boolean
  readonly preview?: WorkspacePreview
  readonly onCloseWorkspace: () => void
  readonly sidebarOpen: boolean
  readonly onSidebarOpenChange: (open: boolean) => void
  readonly onBotDeleted?: (botId: string) => void
  readonly children: ReactNode
}

export function CompactShell({
  sidebarProps,
  activeBotId,
  fallbackBotId = null,
  activeSessionId,
  sessionKey,
  rightPanelAvailable,
  teamId,
  workspaceOpen,
  preview,
  onCloseWorkspace,
  sidebarOpen,
  onSidebarOpenChange,
  onBotDeleted,
  children,
}: CompactShellProps) {
  const m = useMessages()
  const isMobile = useIsMobileViewport()
  const workspaceScope = useWorkspaceSessionKey()
  const panelScopeKey = workspaceScope ? `${workspaceScope}:${teamId ?? ''}` : ''
  const [mountedPanelScope, setMountedPanelScope] = useState(() =>
    panelScopeKey && activeBotId ? panelScopeKey : '',
  )
  const nextMountedPanelScope = !panelScopeKey
    ? ''
    : activeBotId
      ? panelScopeKey
      : mountedPanelScope === panelScopeKey
        ? mountedPanelScope
        : ''
  if (nextMountedPanelScope !== mountedPanelScope) {
    setMountedPanelScope(nextMountedPanelScope)
  }
  const keepRightPanelMounted = Boolean(nextMountedPanelScope)
  const effectiveTabletWorkspaceOpen = rightPanelAvailable && Boolean(activeBotId) && workspaceOpen

  useEffect(() => {
    if (typeof window === 'undefined') return
    return useLayoutStore.subscribe((state, prev) => {
      if (state.panelTabsBySession === prev.panelTabsBySession) return
      const liveTerminalIds = new Set<string>()
      for (const tabs of Object.values(state.panelTabsBySession)) {
        for (const tab of tabs) {
          if (tab.kind === 'terminal') liveTerminalIds.add(tab.id)
        }
      }
      const removed: string[] = []
      for (const tabs of Object.values(prev.panelTabsBySession)) {
        for (const tab of tabs) {
          if (tab.kind === 'terminal' && !liveTerminalIds.has(tab.id)) {
            removed.push(tab.id)
          }
        }
      }
      if (removed.length > 0) {
        window.dispatchEvent(
          new CustomEvent('memoh:evict-workspace-terminals', { detail: { tabIds: removed } }),
        )
      }
    })
  }, [])

  const [mainPageEl, setMainPageEl] = useState<HTMLDivElement | null>(null)
  const closeSidebar = () => onSidebarOpenChange(false)
  const leftDrawer = useRef<HTMLElement>(null)
  const rightDrawer = useRef<HTMLElement>(null)
  useDrawerFocus(!isMobile && sidebarOpen, leftDrawer)
  useDrawerFocus(!isMobile && effectiveTabletWorkspaceOpen, rightDrawer)

  useMobileBackHandler(
    (source) => {
      if (source === 'browser') return 'history'
      onCloseWorkspace()
      return true
    },
    workspaceOpen,
    18,
  )

  useMobileBackHandler(
    (source) => {
      if (isMobile && source === 'browser') return 'history'
      closeSidebar()
      return true
    },
    sidebarOpen,
    10,
  )

  const wrappedSidebarProps: Omit<
    SidebarContentProps,
    'headerVisible' | 'drawerActions' | 'trailingHeaderAction' | 'mobile'
  > = {
    ...sidebarProps,
    onSelectBot(botId) {
      closeSidebar()
      sidebarProps.onSelectBot(botId)
    },
    onOpenBotSettings: sidebarProps.onOpenBotSettings
      ? (botId) => {
          closeSidebar()
          sidebarProps.onOpenBotSettings?.(botId)
        }
      : undefined,
    onSelectSession(botId, sessionId) {
      closeSidebar()
      sidebarProps.onSelectSession(botId, sessionId)
    },
    onNewSession() {
      closeSidebar()
      sidebarProps.onNewSession()
    },
    onOpenSearch() {
      closeSidebar()
      sidebarProps.onOpenSearch()
    },
    onRequestCreateBot() {
      closeSidebar()
      sidebarProps.onRequestCreateBot()
    },
    onOpenSettings(section) {
      closeSidebar()
      sidebarProps.onOpenSettings(section)
    },
    onLogout() {
      closeSidebar()
      sidebarProps.onLogout()
    },
  }

  return (
    <div className={cn('relative flex h-full w-full flex-col min-h-0 min-w-0 overflow-clip bg-page text-ink', isMobile && 'touch-pan-y touch-pinch-zoom')}>
      {isMobile && (
        <MobileNavPager
          open={sidebarOpen}
          onOpenChange={onSidebarOpenChange}
          mainPageEl={mainPageEl}
          covered={workspaceOpen}
          ariaLabel={m.chat_mobileNav_title()}
        >
          <MobileHome
            bots={sidebarProps.bots}
            sessions={sidebarProps.sessions}
            activeBotId={sidebarProps.activeBotId ?? fallbackBotId}
            activeSidebarBotId={sidebarProps.activeSidebarBotId}
            activeSessionId={activeSessionId}
            primarySessionIdByBot={sidebarProps.primarySessionIdByBot}
            unreadByBot={sidebarProps.unreadByBot}
            latestPreviewByBot={sidebarProps.latestPreviewByBot}
            unreadSessionIds={sidebarProps.unreadSessionIds}
            runningSessionIds={sidebarProps.runningSessionIds}
            pendingSessionIds={sidebarProps.pendingSessionIds}
            teamId={teamId}
            edition={sidebarProps.edition}
            onCloseNav={closeSidebar}
            onSelectBot={sidebarProps.onSelectBot}
            onOpenBotSettings={sidebarProps.onOpenBotSettings}
            onSelectSession={sidebarProps.onSelectSession}
            onNewSession={sidebarProps.onNewSession}
            onSessionDeleted={sidebarProps.onSessionDeleted}
            onOpenSearch={sidebarProps.onOpenSearch}
            onRequestCreateBot={sidebarProps.onRequestCreateBot}
            onOpenSettings={sidebarProps.onOpenSettings}
            onLogout={sidebarProps.onLogout}
          />
        </MobileNavPager>
      )}

      <div
        ref={setMainPageEl}
        inert={sidebarOpen || workspaceOpen}
        data-mobile-main-page={isMobile ? (workspaceOpen ? 'covered' : '') : undefined}
        className={cn(
          'relative flex min-h-0 min-w-0 flex-1 flex-col overflow-clip bg-page',
          isMobile && 'will-change-transform',
        )}
      >
        {children}
      </div>

      {/* Tablet (768px-1023px) slide-over left drawer */}
      {!isMobile && (
        <div
          aria-hidden={!sidebarOpen || undefined}
          className={cn(
            'fixed inset-0 z-40 transition-opacity duration-200',
            sidebarOpen
              ? 'pointer-events-auto opacity-100'
              : 'pointer-events-none opacity-0',
          )}
        >
          <div
            aria-hidden="true"
            onClick={closeSidebar}
            className="absolute inset-0 bg-scrim"
          />
          <aside
            ref={leftDrawer}
            tabIndex={-1}
            role="dialog"
            aria-modal={sidebarOpen || undefined}
            aria-label={m.sidebar_home()}
            inert={!sidebarOpen || undefined}
            className={cn(
              'relative z-10 flex h-full w-[min(308px,86vw)] flex-col border-r border-line bg-rail text-sidebar-ink transition-transform duration-200',
              sidebarOpen ? 'translate-x-0' : '-translate-x-full',
            )}
          >
            <UserAccountMenuActionScope onAfterSelect={closeSidebar}>
              <SidebarContent
                {...wrappedSidebarProps}
                headerVisible={sidebarOpen}
                trailingHeaderAction={
                  <IconButton
                    label={m.common_close()}
                    size="lg"
                    tip={false}
                    onClick={closeSidebar}
                  >
                    <X size={18} strokeWidth={1.65} aria-hidden="true" />
                  </IconButton>
                }
              />
            </UserAccountMenuActionScope>
          </aside>
        </div>
      )}

      {/* Right workspace overlay sheet — kept mounted across bot switches so live terminals survive */}
      {isMobile ? (
        <MobileRightWorkspaceSheet
          open={workspaceOpen}
          preview={preview}
          ariaLabel={m.settings_keyboard_scopes_workspace()}
          onClose={onCloseWorkspace}
          activeBotId={activeBotId}
          activeSessionId={activeSessionId}
          sessionKey={sessionKey}
          keepMounted={keepRightPanelMounted}
          teamId={teamId}
          onOpenSessionInMain={sidebarProps.onSelectSession}
          onBotDeleted={onBotDeleted}
        />
      ) : ((rightPanelAvailable && activeBotId) || keepRightPanelMounted) && (
        <div
          aria-hidden={!effectiveTabletWorkspaceOpen || undefined}
          className={cn(
            'fixed inset-0 z-40 flex justify-end overflow-clip transition-opacity duration-200',
            effectiveTabletWorkspaceOpen
              ? 'pointer-events-auto opacity-100'
              : 'pointer-events-none opacity-0',
          )}
        >
          <div
            aria-hidden="true"
            onClick={onCloseWorkspace}
            className="absolute inset-0 bg-scrim"
          />
          <aside
            ref={rightDrawer}
            tabIndex={-1}
            role="dialog"
            aria-modal={effectiveTabletWorkspaceOpen || undefined}
            aria-label={m.settings_keyboard_scopes_workspace()}
            inert={!effectiveTabletWorkspaceOpen || undefined}
            className={cn(
              'surface-neutral-scope relative z-10 flex h-full w-[min(480px,100vw)] flex-col border-l border-line bg-page text-ink transition-transform duration-200',
              effectiveTabletWorkspaceOpen ? 'translate-x-0' : 'translate-x-full',
            )}
          >
            <div className="absolute top-[9px] right-2 z-20">
              <IconButton
                label={m.common_close()}
                size="lg"
                tip={false}
                onClick={onCloseWorkspace}
              >
                <X size={18} strokeWidth={1.65} aria-hidden="true" />
              </IconButton>
            </div>
            <RightPanelHost
              botId={rightPanelAvailable && activeBotId ? activeBotId : ''}
              sessionId={rightPanelAvailable && activeBotId ? activeSessionId : null}
              sessionKey={rightPanelAvailable && activeBotId ? sessionKey : ''}
              teamId={teamId}
              drawerState={effectiveTabletWorkspaceOpen ? 'open' : 'closed'}
              onOpenSessionInMain={sidebarProps.onSelectSession}
              onBotDeleted={onBotDeleted}
            />
          </aside>
        </div>
      )}
    </div>
  )
}
