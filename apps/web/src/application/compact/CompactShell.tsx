import {
  IconButton,
  cn,
  useIsMobileViewport,
} from '@memohai/ui'
import { X } from 'lucide-react'
import { useLayoutEffect, useRef, useState, type ReactNode, type RefObject } from 'react'
import {
  SidebarContent,
  type SidebarContentProps,
} from '@/application/shell'
import { UserAccountMenuActionScope } from '@/application/shell/UserAccountMenu'
import { useMessages } from '@/infra/i18n'
import { useMobileBackHandler } from '@/infra/mobile-back-stack'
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

export interface CompactShellProps {
  readonly sidebarProps: Omit<
    SidebarContentProps,
    'headerVisible' | 'drawerActions' | 'trailingHeaderAction' | 'mobile'
  >
  readonly activeSessionId: string | null
  readonly teamId?: string
  readonly sidebarOpen: boolean
  readonly onSidebarOpenChange: (open: boolean) => void
  readonly children: ReactNode
}

export function CompactShell({
  sidebarProps,
  activeSessionId,
  teamId,
  sidebarOpen,
  onSidebarOpenChange,
  children,
}: CompactShellProps) {
  const m = useMessages()
  const isMobile = useIsMobileViewport()
  const [mainPageEl, setMainPageEl] = useState<HTMLDivElement | null>(null)
  const closeSidebar = () => onSidebarOpenChange(false)
  const leftDrawer = useRef<HTMLElement>(null)
  useDrawerFocus(!isMobile && sidebarOpen, leftDrawer)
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
    <div className={cn('relative flex h-full w-full flex-col overflow-hidden bg-page text-ink', isMobile && 'touch-pan-y touch-pinch-zoom')}>
      {isMobile && (
        <MobileNavPager
          open={sidebarOpen}
          onOpenChange={onSidebarOpenChange}
          mainPageEl={mainPageEl}
          ariaLabel={m.chat_mobileNav_title()}
        >
          <MobileHome
            sessions={sidebarProps.sessions}
            activeBotId={sidebarProps.activeBotId}
            activeSessionId={activeSessionId}
            runningSessionIds={sidebarProps.runningSessionIds}
            teamId={teamId}
            edition={sidebarProps.edition}
            onCloseNav={closeSidebar}
            onSelectSession={sidebarProps.onSelectSession}
            onNewSession={sidebarProps.onNewSession}
            onSessionDeleted={sidebarProps.onSessionDeleted}
            onOpenSearch={sidebarProps.onOpenSearch}
            onOpenSettings={sidebarProps.onOpenSettings}
            onLogout={sidebarProps.onLogout}
          />
        </MobileNavPager>
      )}

      <div
        ref={setMainPageEl}
        inert={sidebarOpen}
        data-mobile-main-page={isMobile ? '' : undefined}
        className={cn(
          'relative flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden bg-page',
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
    </div>
  )
}
