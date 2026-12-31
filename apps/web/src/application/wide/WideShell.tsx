import { IconButton, PUSH_DRAWER_DEFAULTS, PushDrawerShell, cn } from '@memohai/ui'
import { PanelLeft, X } from 'lucide-react'
import { useSyncExternalStore, type CSSProperties, type ReactNode } from 'react'
import { useLayoutStore } from '@/application/layout'
import {
  SidebarContent,
  type SidebarContentProps,
} from '@/application/shell'
import { UserAccountMenuActionScope } from '@/application/shell/UserAccountMenu'
import { useKeyboardShortcuts } from '@/data'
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
}

function clampInt(value: number, min: number, max: number): number {
  if (max <= min) return Math.round(max)
  return Math.min(max, Math.max(min, Math.round(value)))
}

function resolveWideDrawerLayout(params: {
  readonly viewportWidth: number
  readonly sidebarOpen: boolean
  readonly sidebarWidth: number
  readonly compactWidth: number
  readonly isCompactLeft: boolean
}): WideDrawerLayout {
  const {
    viewportWidth,
    sidebarOpen,
    sidebarWidth,
    compactWidth,
    isCompactLeft,
  } = params
  const leftDefaults = PUSH_DRAWER_DEFAULTS.left
  const budget = Math.max(0, Math.floor(viewportWidth) - MIN_CENTER_CHAT_WIDTH)

  const desiredLeft = isCompactLeft
    ? compactWidth
    : clampInt(sidebarWidth, leftDefaults.minWidth, leftDefaults.maxWidth)

  if (!sidebarOpen) {
    return {
      leftWidth: desiredLeft,
      leftMinWidth: leftDefaults.minWidth,
      leftMaxWidth: leftDefaults.maxWidth,
    }
  }

  const leftMax = Math.min(leftDefaults.maxWidth, budget)
  const leftWidth = isCompactLeft ? compactWidth : Math.min(desiredLeft, leftMax)
  const leftMinWidth = isCompactLeft ? leftDefaults.minWidth : Math.min(leftDefaults.minWidth, leftWidth)
  return {
    leftWidth,
    leftMinWidth,
    leftMaxWidth: Math.max(leftMinWidth, leftMax),
  }
}

export interface WideShellProps {
  /** When false (tablet 768px–1023px), drawers render as slide-over overlays while preserving mounted state. */
  readonly isWide?: boolean
  readonly sidebarProps: Omit<
    SidebarContentProps,
    'headerVisible' | 'drawerActions' | 'trailingHeaderAction'
  >
  readonly children: ReactNode
}

export function WideShell({
  isWide = true,
  sidebarProps,
  children,
}: WideShellProps) {
  const m = useMessages()
  const { sidebarHint } = useKeyboardShortcuts()
  const viewportWidth = useViewportWidth()
  const sidebarOpen = useLayoutStore((state) => state.sidebarOpen)
  const tabletSidebarOpen = useLayoutStore((state) => state.tabletSidebarOpen)
  const sidebarWidth = useLayoutStore((state) => state.sidebarWidth)
  const toggleSidebar = useLayoutStore((state) => state.toggleSidebar)
  const setTabletSidebarOpen = useLayoutStore((state) => state.setTabletSidebarOpen)
  const setSidebarWidth = useLayoutStore((state) => state.setSidebarWidth)

  const hasMacChrome = getBrowserHost().getRuntimeConfig().capabilities.nativeWindowChrome
  const compactWidth = hasMacChrome ? MAC_COMPACT_RAIL_WIDTH : PUSH_DRAWER_DEFAULTS.left.compactWidth
  const isCompactLeft = sidebarWidth === PUSH_DRAWER_DEFAULTS.left.compactWidth
  const handleSidebarWidthChange = (next: number) => {
    setSidebarWidth(next === compactWidth ? PUSH_DRAWER_DEFAULTS.left.compactWidth : next)
  }

  const drawerLayout = resolveWideDrawerLayout({
    viewportWidth,
    sidebarOpen: isWide && sidebarOpen,
    sidebarWidth,
    compactWidth,
    isCompactLeft,
  })

  const closeTabletSidebar = () => setTabletSidebarOpen(false)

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
    onOpenSettings(section) {
      closeTabletSidebar()
      sidebarProps.onOpenSettings(section)
    },
    onLogout() {
      closeTabletSidebar()
      sidebarProps.onLogout()
    },
  }

  return (
    <div className="relative flex h-full w-full overflow-hidden bg-page text-ink">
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
        inert={(!isWide && tabletSidebarOpen) || undefined}
        className={cn(
          'relative flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden',
          isWide && 'peer-data-[open=true]/sidebar:[--desktop-header-leading-inset:0px] peer-data-[open=true]/sidebar:[--desktop-header-leading-nav:0px] peer-data-[open=true]/sidebar:peer-data-[compact=true]/sidebar:[--desktop-header-leading-nav:var(--desktop-compact-toggle-reserve,0px)]',
        )}
      >
        {children}
      </div>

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
    </div>
  )
}
