import { IconButton, PUSH_DRAWER_DEFAULTS, PushDrawerShell, cn, prefersReducedMotion } from '@memohai/ui'
import { PanelLeft, PanelRight, X } from 'lucide-react'
import { useEffect, useState, useSyncExternalStore, type CSSProperties, type ReactNode } from 'react'
import { useLayoutStore } from '@/application/layout'
import {
  RightPanelHost,
  SidebarContent,
  type SidebarContentProps,
} from '@/application/shell'
import { UserAccountMenuActionScope } from '@/application/shell/UserAccountMenu'
import { useKeyboardShortcuts, useWorkspaceSessionKey } from '@/data'
import { getBrowserHost } from '@/infra/browser-host'
import { useMessages } from '@/infra/i18n'
import { useMobileBackHandler } from '@/infra/mobile-back-stack'

/** macOS compact rail adds 28px (+14px per side, matching `--desktop-rail-compact-extra`)
 *  so the {x:16, y:20} 60px-wide macOS 26 traffic lights (x:16..76px) are centered inside
 *  the 92px rail and share the 46px vertical centerline with all compact rail icons. */
const MAC_COMPACT_RAIL_WIDTH = PUSH_DRAWER_DEFAULTS.left.compactWidth + 28
const MIN_CENTER_CHAT_WIDTH = 360

function subscribeViewportWidth(onStoreChange: () => void): () => void {
  if (typeof window === 'undefined') return () => {}
  window.addEventListener('resize', onStoreChange)
  return () => {
    window.removeEventListener('resize', onStoreChange)
  }
}

function getViewportWidthSnapshot(): number {
  return typeof window === 'undefined' ? 1440 : window.innerWidth
}

function getViewportWidthServerSnapshot(): number {
  return 1440
}

function useViewportWidth(): number {
  return useSyncExternalStore(
    subscribeViewportWidth,
    getViewportWidthSnapshot,
    getViewportWidthServerSnapshot,
  )
}

interface WideDrawerLayout {
  readonly leftWidth: number
  readonly leftMinWidth: number
  readonly leftMaxWidth: number
  readonly rightWidth: number
  readonly rightMinWidth: number
  readonly rightMaxWidth: number
}

function clampInt(value: number, min: number, max: number): number {
  if (max <= min) return Math.round(max)
  return Math.min(max, Math.max(min, Math.round(value)))
}

function resolveWideDrawerLayout(params: {
  readonly viewportWidth: number
  readonly sidebarOpen: boolean
  readonly rightPanelOpen: boolean
  readonly sidebarWidth: number
  readonly compactWidth: number
  readonly isCompactLeft: boolean
  readonly panelWidth: number
}): WideDrawerLayout {
  const {
    viewportWidth,
    sidebarOpen,
    rightPanelOpen,
    sidebarWidth,
    compactWidth,
    isCompactLeft,
    panelWidth,
  } = params
  const leftDefaults = PUSH_DRAWER_DEFAULTS.left
  const rightDefaults = PUSH_DRAWER_DEFAULTS.right
  const budget = Math.max(0, Math.floor(viewportWidth) - MIN_CENTER_CHAT_WIDTH)

  const desiredLeft = isCompactLeft
    ? compactWidth
    : clampInt(sidebarWidth, leftDefaults.minWidth, leftDefaults.maxWidth)
  const desiredRight = clampInt(panelWidth, rightDefaults.minWidth, rightDefaults.maxWidth)

  if (!sidebarOpen && !rightPanelOpen) {
    return {
      leftWidth: desiredLeft,
      leftMinWidth: leftDefaults.minWidth,
      leftMaxWidth: leftDefaults.maxWidth,
      rightWidth: desiredRight,
      rightMinWidth: rightDefaults.minWidth,
      rightMaxWidth: rightDefaults.maxWidth,
    }
  }

  if (sidebarOpen && !rightPanelOpen) {
    const leftMax = Math.min(leftDefaults.maxWidth, budget)
    const leftWidth = isCompactLeft ? compactWidth : Math.min(desiredLeft, leftMax)
    const leftMinWidth = isCompactLeft ? leftDefaults.minWidth : Math.min(leftDefaults.minWidth, leftWidth)
    return {
      leftWidth,
      leftMinWidth,
      leftMaxWidth: Math.max(leftMinWidth, leftMax),
      rightWidth: desiredRight,
      rightMinWidth: rightDefaults.minWidth,
      rightMaxWidth: rightDefaults.maxWidth,
    }
  }

  if (!sidebarOpen && rightPanelOpen) {
    const rightMax = Math.min(rightDefaults.maxWidth, budget)
    const rightWidth = Math.min(desiredRight, rightMax)
    const rightMinWidth = Math.min(rightDefaults.minWidth, rightWidth)
    return {
      leftWidth: desiredLeft,
      leftMinWidth: leftDefaults.minWidth,
      leftMaxWidth: leftDefaults.maxWidth,
      rightWidth,
      rightMinWidth,
      rightMaxWidth: Math.max(rightMinWidth, rightMax),
    }
  }

  // Both drawers are open: clamp rendered widths so center chat retains at least
  // MIN_CENTER_CHAT_WIDTH without overwriting persisted preferences for larger viewports.
  if (isCompactLeft) {
    const rightBudget = Math.max(0, budget - compactWidth)
    const rightMax = Math.min(rightDefaults.maxWidth, rightBudget)
    const rightWidth = Math.min(desiredRight, rightMax)
    const rightMinWidth = Math.min(rightDefaults.minWidth, rightWidth)
    const leftMaxWidth = Math.min(leftDefaults.maxWidth, Math.max(leftDefaults.minWidth, budget - rightWidth))
    return {
      leftWidth: compactWidth,
      leftMinWidth: leftDefaults.minWidth,
      leftMaxWidth,
      rightWidth,
      rightMinWidth,
      rightMaxWidth: Math.max(rightMinWidth, rightMax),
    }
  }

  let leftWidth = desiredLeft
  let rightWidth = desiredRight
  if (leftWidth + rightWidth > budget) {
    const minSum = leftDefaults.minWidth + rightDefaults.minWidth
    if (budget >= minSum) {
      const surplus = budget - minSum
      const leftOver = Math.max(0, desiredLeft - leftDefaults.minWidth)
      const rightOver = Math.max(0, desiredRight - rightDefaults.minWidth)
      const totalOver = leftOver + rightOver
      const leftExtra = totalOver > 0 ? Math.floor((surplus * leftOver) / totalOver) : 0
      leftWidth = Math.min(desiredLeft, leftDefaults.minWidth + leftExtra)
      rightWidth = clampInt(budget - leftWidth, rightDefaults.minWidth, desiredRight)
      leftWidth = Math.min(desiredLeft, budget - rightWidth)
    } else {
      leftWidth = Math.floor((budget * leftDefaults.minWidth) / minSum)
      rightWidth = Math.max(0, budget - leftWidth)
    }
  }

  const leftMinWidth = Math.min(leftDefaults.minWidth, leftWidth)
  const rightMinWidth = Math.min(rightDefaults.minWidth, rightWidth)
  const leftMaxWidth = Math.max(leftWidth, Math.min(leftDefaults.maxWidth, budget - rightWidth))
  const rightMaxWidth = Math.max(rightWidth, Math.min(rightDefaults.maxWidth, budget - leftWidth))

  return {
    leftWidth,
    leftMinWidth,
    leftMaxWidth,
    rightWidth,
    rightMinWidth,
    rightMaxWidth,
  }
}

export interface WideShellProps {
  /** When false (tablet 768px–1023px), drawers render as slide-over overlays while preserving mounted state. */
  readonly isWide?: boolean
  readonly sidebarProps: Omit<
    SidebarContentProps,
    'headerVisible' | 'drawerActions' | 'trailingHeaderAction'
  >
  readonly activeBotId: string | null
  readonly activeSessionId: string | null
  readonly sessionKey: string
  readonly rightPanelAvailable: boolean
  readonly rightPanelOpen: boolean
  readonly teamId?: string
  readonly onToggleRightPanel: () => void
  readonly onCloseOverlayRightPanel?: () => void
  readonly onOpenSessionInMain?: (botId: string, sessionId: string, scheduleId?: string) => void
  readonly onBotDeleted?: (botId: string) => void
  readonly children: ReactNode
}

export function WideShell({
  isWide = true,
  sidebarProps,
  activeBotId,
  activeSessionId,
  sessionKey,
  rightPanelAvailable,
  rightPanelOpen,
  teamId,
  onToggleRightPanel,
  onCloseOverlayRightPanel,
  onOpenSessionInMain,
  onBotDeleted,
  children,
}: WideShellProps) {
  const m = useMessages()
  const { sidebarHint } = useKeyboardShortcuts()
  const viewportWidth = useViewportWidth()
  const sidebarOpen = useLayoutStore((state) => state.sidebarOpen)
  const tabletSidebarOpen = useLayoutStore((state) => state.tabletSidebarOpen)
  const sidebarWidth = useLayoutStore((state) => state.sidebarWidth)
  const panelWidth = useLayoutStore((state) => state.panelWidth)
  const toggleSidebar = useLayoutStore((state) => state.toggleSidebar)
  const setTabletSidebarOpen = useLayoutStore((state) => state.setTabletSidebarOpen)
  const setSidebarWidth = useLayoutStore((state) => state.setSidebarWidth)
  const setPanelWidth = useLayoutStore((state) => state.setPanelWidth)

  const hasMacChrome = getBrowserHost().getRuntimeConfig().capabilities.nativeWindowChrome
  const compactWidth = hasMacChrome ? MAC_COMPACT_RAIL_WIDTH : PUSH_DRAWER_DEFAULTS.left.compactWidth
  const isCompactLeft = sidebarWidth === PUSH_DRAWER_DEFAULTS.left.compactWidth
  const handleSidebarWidthChange = (next: number) => {
    setSidebarWidth(next === compactWidth ? PUSH_DRAWER_DEFAULTS.left.compactWidth : next)
  }

  const workspaceScope = useWorkspaceSessionKey()
  const panelScopeKey = workspaceScope ? `${workspaceScope}:${teamId ?? ''}` : ''
  const [mountedPanelScope, setMountedPanelScope] = useState(() =>
    panelScopeKey && rightPanelAvailable && activeBotId ? panelScopeKey : '',
  )
  const nextMountedPanelScope = !panelScopeKey
    ? ''
    : rightPanelAvailable && activeBotId
      ? panelScopeKey
      : mountedPanelScope === panelScopeKey
        ? mountedPanelScope
        : ''
  if (nextMountedPanelScope !== mountedPanelScope) {
    setMountedPanelScope(nextMountedPanelScope)
  }
  const keepRightPanelMounted = Boolean(nextMountedPanelScope)
  const effectiveRightPanelOpen = rightPanelAvailable && rightPanelOpen

  const drawerLayout = resolveWideDrawerLayout({
    viewportWidth,
    sidebarOpen: isWide && sidebarOpen,
    rightPanelOpen: isWide && effectiveRightPanelOpen,
    sidebarWidth,
    compactWidth,
    isCompactLeft,
    panelWidth,
  })

  const [rightDrawerAnimating, setRightDrawerAnimating] = useState(false)
  const [prevRightPanelOpen, setPrevRightPanelOpen] = useState(effectiveRightPanelOpen)

  if (effectiveRightPanelOpen !== prevRightPanelOpen) {
    setPrevRightPanelOpen(effectiveRightPanelOpen)
    if (!isWide || !rightPanelAvailable || prefersReducedMotion()) {
      setRightDrawerAnimating(false)
    } else {
      setRightDrawerAnimating(true)
    }
  }
  if ((!isWide || !rightPanelAvailable) && rightDrawerAnimating) {
    setRightDrawerAnimating(false)
  }

  const closeTabletSidebar = () => setTabletSidebarOpen(false)
  const closeOverlayRightPanel = onCloseOverlayRightPanel ?? onToggleRightPanel

  useMobileBackHandler(
    () => {
      closeOverlayRightPanel()
      return true
    },
    !isWide && effectiveRightPanelOpen,
    18,
  )

  useMobileBackHandler(
    () => {
      closeTabletSidebar()
      return true
    },
    !isWide && tabletSidebarOpen,
    10,
  )

  const overlaySidebarProps: Omit<
    SidebarContentProps,
    'headerVisible' | 'drawerActions' | 'trailingHeaderAction'
  > = {
    ...sidebarProps,
    onSelectBot(botId) {
      closeTabletSidebar()
      sidebarProps.onSelectBot(botId)
    },
    onOpenBotSettings: sidebarProps.onOpenBotSettings
      ? (botId) => {
          closeTabletSidebar()
          sidebarProps.onOpenBotSettings?.(botId)
        }
      : undefined,
    onSelectSession(botId, sessionId, scheduleId) {
      closeTabletSidebar()
      sidebarProps.onSelectSession(botId, sessionId, scheduleId)
    },
    onNewSession() {
      closeTabletSidebar()
      sidebarProps.onNewSession()
    },
    onOpenSearch() {
      closeTabletSidebar()
      sidebarProps.onOpenSearch()
    },
    onRequestCreateBot() {
      closeTabletSidebar()
      sidebarProps.onRequestCreateBot()
    },
    onOpenSettings(section) {
      closeTabletSidebar()
      sidebarProps.onOpenSettings(section)
    },
    onLogout() {
      closeTabletSidebar()
      sidebarProps.onLogout()
    },
  }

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

  return (
    <div className="relative flex h-full w-full min-h-0 min-w-0 overflow-clip bg-page text-ink">
      <PushDrawerShell
        side="left"
        overlay={!isWide}
        onOverlayClose={closeTabletSidebar}
        className={isWide ? 'peer/sidebar' : undefined}
        open={isWide ? sidebarOpen : tabletSidebarOpen}
        width={drawerLayout.leftWidth}
        onWidthChange={handleSidebarWidthChange}
        defaultWidth={PUSH_DRAWER_DEFAULTS.left.defaultWidth}
        compactWidth={compactWidth}
        minWidth={drawerLayout.leftMinWidth}
        maxWidth={drawerLayout.leftMaxWidth}
        topShield={isWide}
        aria-label={m.sidebar_home()}
      >
        {(compact) => (
          <UserAccountMenuActionScope onAfterSelect={isWide ? undefined : closeTabletSidebar}>
            <SidebarContent
              {...(isWide ? sidebarProps : overlaySidebarProps)}
              compact={compact}
              headerVisible={isWide ? sidebarOpen : tabletSidebarOpen}
              drawerActions={isWide}
              trailingHeaderAction={
                !isWide ? (
                  <IconButton
                    label={m.common_close()}
                    size="lg"
                    tip={false}
                    onClick={closeTabletSidebar}
                  >
                    <X size={18} strokeWidth={1.65} aria-hidden="true" />
                  </IconButton>
                ) : undefined
              }
            />
          </UserAccountMenuActionScope>
        )}
      </PushDrawerShell>

      <div
        inert={(!isWide && (tabletSidebarOpen || effectiveRightPanelOpen)) || undefined}
        className={cn(
          'relative flex min-h-0 min-w-0 flex-1 flex-col overflow-clip',
          isWide && 'peer-data-[open=true]/sidebar:[--desktop-header-leading-inset:0px] peer-data-[open=true]/sidebar:[--desktop-header-leading-nav:0px] peer-data-[open=true]/sidebar:peer-data-[compact=true]/sidebar:[--desktop-header-leading-nav:var(--desktop-compact-toggle-reserve,0px)]',
        )}
      >
        {children}
      </div>

      <PushDrawerShell
        side="right"
        overlay={!isWide}
        onOverlayClose={closeOverlayRightPanel}
        available={rightPanelAvailable || keepRightPanelMounted}
        open={effectiveRightPanelOpen}
        width={drawerLayout.rightWidth}
        onWidthChange={setPanelWidth}
        onAnimatingChange={setRightDrawerAnimating}
        defaultWidth={PUSH_DRAWER_DEFAULTS.right.defaultWidth}
        minWidth={drawerLayout.rightMinWidth}
        maxWidth={drawerLayout.rightMaxWidth}
        topShield={isWide && rightPanelAvailable && rightDrawerAnimating}
        className={isWide && !rightPanelAvailable ? 'pointer-events-none w-0! border-l-0! transition-none!' : undefined}
        aria-label={m.settings_keyboard_scopes_workspace()}
      >
        {(rightPanelAvailable && activeBotId) || keepRightPanelMounted ? (
          <>
            {!isWide && (
              <div key="overlay-close" className="absolute top-[9px] right-2 z-20">
                <IconButton
                  label={m.common_close()}
                  size="lg"
                  tip={false}
                  onClick={closeOverlayRightPanel}
                >
                  <X size={18} strokeWidth={1.65} aria-hidden="true" />
                </IconButton>
              </div>
            )}
            <RightPanelHost
              key="right-panel-host"
              botId={rightPanelAvailable && activeBotId ? activeBotId : ''}
              sessionId={rightPanelAvailable && activeBotId ? activeSessionId : null}
              sessionKey={rightPanelAvailable && activeBotId ? sessionKey : ''}
              teamId={teamId}
              drawerState={
                !effectiveRightPanelOpen ? 'closed' : isWide && rightDrawerAnimating ? 'opening' : 'open'
              }
              onOpenSessionInMain={onOpenSessionInMain ?? sidebarProps.onSelectSession}
              onBotDeleted={onBotDeleted}
            />
          </>
        ) : null}
      </PushDrawerShell>

      {/* Rendered after all panes so Electron/Blink's DOM-order DraggableRegion collection
          always punches no-drag cutouts over SidebarContent and TopOverlayHeader drag strips.
          18px icon inset on top & left (9px button offset + 9px inner icon inset) matches the
          18px Bot avatar / Pinned / Sessions left edge and shifts right of macOS traffic lights. */}
      {isWide && (
        <div
          className="absolute top-[9px] left-[calc(9px+var(--desktop-traffic-light-inset,0px))] z-30 grid place-items-center transition-[left] duration-[230ms] ease-[cubic-bezier(0.3,0,0.2,1)] peer-data-[compact=true]/sidebar:left-[var(--desktop-compact-toggle-left,var(--rail-toggle-left))] motion-reduce:transition-none [-webkit-app-region:no-drag]"
          style={{ '--rail-toggle-left': `${(compactWidth - 36) / 2}px` } as CSSProperties}
        >
          <IconButton
            data-upgrade-sidebar="" label={m.settings_keyboard_commands_toggleSidebar_label()}
            shortcut={sidebarHint}
            size="lg"
            className="[-webkit-app-region:no-drag]"
            onClick={toggleSidebar}
          >
            <PanelLeft size={18} strokeWidth={1.65} aria-hidden="true" />
          </IconButton>
        </div>
      )}

      {isWide && rightPanelAvailable && (
        <div className="absolute top-[9px] right-2 z-30 [-webkit-app-region:no-drag]">
          <IconButton
            data-upgrade-workspace="" label={m.settings_keyboard_scopes_workspace()}
            size="lg"
            className="[-webkit-app-region:no-drag]"
            onClick={onToggleRightPanel}
          >
            <PanelRight size={18} strokeWidth={1.65} aria-hidden="true" />
          </IconButton>
        </div>
      )}
    </div>
  )
}
