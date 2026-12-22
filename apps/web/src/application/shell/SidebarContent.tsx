import { ComposeIcon } from '@memohai/icon/ui'
import { IconButton, ScrollArea, cn } from '@memohai/ui'
import { Plus, Search } from 'lucide-react'
import type { ReactNode } from 'react'
import { useKeyboardShortcuts, type BotSummary, type TeamSessionsQuery } from '@/data'
import { activeEdition, type Edition } from '@/editions'
import { BotGroupList } from '@/modules/bots'
import { SessionList } from '@/modules/chat/session-list'
import { useMessages } from '@/infra/i18n'
import { SidebarUpdateChip } from './SidebarUpdateChip'
import { BrandAccountMenu } from './UserAccountMenu'
import './sidebar-resize.css'

export interface SidebarContentProps {
  readonly bots: readonly BotSummary[]
  readonly sessions: TeamSessionsQuery
  readonly activeBotId: string | null
  readonly activeSidebarBotId?: string | null
  readonly activeSessionId: string | null
  readonly primarySessionIdByBot?: Readonly<Record<string, string>>
  readonly unreadByBot?: Record<string, number>
  readonly latestPreviewByBot?: Record<string, string>
  readonly unreadSessionIds?: ReadonlySet<string>
  readonly runningSessionIds?: ReadonlySet<string>
  readonly pendingSessionIds?: ReadonlySet<string>
  readonly teamId?: string
  readonly compact?: boolean
  readonly mobile?: boolean
  readonly headerVisible?: boolean
  readonly drawerActions?: boolean
  readonly trailingHeaderAction?: ReactNode
  readonly onSelectBot: (botId: string) => void
  readonly onOpenBotSettings?: (botId: string) => void
  readonly onSelectSession: (botId: string, sessionId: string, scheduleId?: string) => void
  readonly onNewSession: () => void
  readonly onSessionDeleted?: (botId: string, sessionId: string) => void
  readonly onOpenSearch: () => void
  readonly onRequestCreateBot: () => void
  readonly onOpenSettings: (section?: string) => void
  readonly onLogout: () => void
  readonly edition?: Edition
}

export function SidebarContent({
  bots,
  sessions,
  activeBotId,
  activeSidebarBotId,
  activeSessionId,
  primarySessionIdByBot,
  unreadByBot,
  latestPreviewByBot,
  unreadSessionIds,
  runningSessionIds,
  pendingSessionIds,
  teamId,
  mobile = false,
  compact = false,
  headerVisible = true,
  drawerActions = false,
  trailingHeaderAction,
  onSelectBot,
  onOpenBotSettings,
  onSelectSession,
  onNewSession,
  onSessionDeleted,
  onOpenSearch,
  onRequestCreateBot,
  onOpenSettings,
  onLogout,
  edition = activeEdition,
}: SidebarContentProps) {
  const m = useMessages()
  const { searchHint } = useKeyboardShortcuts()
  const SidebarUsage = edition.slots.sidebarUsage

  if (mobile) {
    return (
      <div className="relative flex h-full min-h-0 w-full min-w-0 flex-col overflow-hidden bg-rail text-sidebar-ink">
        <div className="shrink-0 pt-[var(--safe-top)]">
          <div className="flex h-[var(--phone-bar-height,52px)] items-center justify-between gap-2 pr-4 pl-[calc(16px+var(--desktop-traffic-light-inset,0px))] [-webkit-app-region:drag]">
            <div className="min-w-0 flex-1 [-webkit-app-region:no-drag]">
              <span className="text-[20px] font-semibold tracking-[-0.02em] text-ink">
                Memoh
              </span>
            </div>
            <button
              type="button"
              aria-label={m.bots_createBot()}
              onClick={onRequestCreateBot}
              className="-mr-1.5 inline-flex size-11 shrink-0 items-center justify-center rounded-full text-ink outline-none transition-colors duration-100 select-none [-webkit-app-region:no-drag] active:bg-hover focus-visible:bg-hover"
            >
              <Plus size={21} strokeWidth={1.75} aria-hidden="true" />
            </button>
          </div>
        </div>

        <ScrollArea
          className="min-h-0 w-full min-w-0 flex-1"
          viewportClassName="w-full min-w-0 px-2.5 pb-[calc(148px+var(--safe-bottom))]"
          contentClassName="w-full min-w-0"
        >
          <BotGroupList
            activeBotId={activeSidebarBotId !== undefined ? activeSidebarBotId : activeBotId}
            unreadByBot={unreadByBot}
            latestPreviewByBot={latestPreviewByBot}
            onSelectBot={onSelectBot}
            onOpenBotSettings={onOpenBotSettings}
            onRequestCreateBot={onRequestCreateBot}
          />

          <SessionList
            key={teamId}
            className="mt-5"
            bots={bots}
            activeBotId={activeBotId}
            activeSessionId={activeSessionId}
            primarySessionIdByBot={primarySessionIdByBot}
            unreadSessionIds={unreadSessionIds}
            runningSessionIds={runningSessionIds}
            pendingSessionIds={pendingSessionIds}
            sessions={sessions}
            teamId={teamId}
            onSelectSession={onSelectSession}
            onNewSession={onNewSession}
            onSessionDeleted={onSessionDeleted}
          />
        </ScrollArea>

        <div className="pointer-events-none absolute inset-x-0 bottom-0 z-10 bg-[linear-gradient(to_top,var(--rail)_72%,color-mix(in_srgb,var(--rail)_85%,transparent)_86%,transparent_100%)] px-3 pt-7 pb-[calc(max(var(--safe-bottom),12px)+2px)]">
          <div className="pointer-events-auto flex flex-col gap-2.5">
            <div className="flex items-center gap-2">
              <button
                type="button"
                onClick={onOpenSearch}
                className="flex h-11 min-w-0 flex-1 items-center gap-2.5 rounded-full border border-card-border bg-surface px-4 text-left text-[15px] text-ink-3 outline-none transition-colors duration-100 select-none active:bg-press-layer focus-visible:ring-2 focus-visible:ring-accent"
              >
                <Search size={18} strokeWidth={1.75} className="shrink-0" aria-hidden="true" />
                <span className="truncate">{m.common_search()}</span>
              </button>
              <button
                type="button"
                aria-label={m.chat_newChat()}
                onClick={onNewSession}
                className="grid size-11 shrink-0 place-items-center rounded-full bg-send-neutral text-send-neutral-ink outline-none transition-transform duration-100 select-none active:scale-[0.95] focus-visible:ring-2 focus-visible:ring-accent"
              >
                <ComposeIcon size={18} strokeWidth={1.8} aria-hidden="true" />
              </button>
            </div>

            <div className="flex items-center gap-2">
              <div className="flex min-w-0 flex-1 items-center">
                <BrandAccountMenu
                  teamId={teamId}
                  edition={edition}
                  avatarSize={36}
                  side="top"
                  align="start"
                  sideOffset={8}
                  onOpenSettings={onOpenSettings}
                  onLogout={onLogout}
                />
              </div>
              <SidebarUpdateChip />
            </div>
          </div>
        </div>
      </div>
    )
  }

  return (
    <div className="sidebar-content relative flex h-full min-h-0 w-full min-w-0 flex-col overflow-hidden bg-rail text-sidebar-ink">
      <div inert={compact} className="sidebar-header relative flex h-[54px] shrink-0 items-center justify-between gap-1 pr-[9px] pl-[calc(9px+var(--desktop-traffic-light-inset,0px))] [-webkit-app-region:drag]">
        <span aria-hidden="true" className="h-9 w-9 shrink-0 [-webkit-app-region:no-drag]" />
        <div
          className={cn(
            'flex shrink-0 items-center gap-0.5 [-webkit-app-region:no-drag]',
            drawerActions
              ? 'ui-drawer-actions'
              : cn(
                  'transition-opacity duration-150',
                  headerVisible ? 'opacity-100' : 'opacity-0',
                ),
            !headerVisible && 'pointer-events-none',
          )}
        >
          <IconButton
            label={m.common_search()}
            shortcut={searchHint}
            size="lg"
            tabIndex={headerVisible ? 0 : -1}
            onClick={onOpenSearch}
          >
            <Search size={18} strokeWidth={1.65} aria-hidden="true" />
          </IconButton>
          <IconButton
            label={m.bots_createBot()}
            size="lg"
            tabIndex={headerVisible ? 0 : -1}
            onClick={onRequestCreateBot}
          >
            <Plus size={18} strokeWidth={1.65} aria-hidden="true" />
          </IconButton>
          {trailingHeaderAction}
        </div>
      </div>

      <ScrollArea
        className="min-h-0 w-full min-w-0 flex-1"
        viewportClassName="sidebar-scroll w-full min-w-0 px-2 pb-16"
        contentClassName="w-full min-w-0"
      >
        <BotGroupList
          compact={compact}
          activeBotId={activeSidebarBotId !== undefined ? activeSidebarBotId : activeBotId}
          unreadByBot={unreadByBot}
          latestPreviewByBot={latestPreviewByBot}
          onSelectBot={onSelectBot}
          onOpenBotSettings={onOpenBotSettings}
          onRequestCreateBot={onRequestCreateBot}
        />

        <div className="sidebar-fold" inert={compact}>
          <div className="min-h-0 overflow-clip">
            <SessionList
              key={teamId}
              className="mt-5"
              bots={bots}
              activeBotId={activeBotId}
              activeSessionId={activeSessionId}
              primarySessionIdByBot={primarySessionIdByBot}
              unreadSessionIds={unreadSessionIds}
              runningSessionIds={runningSessionIds}
              pendingSessionIds={pendingSessionIds}
              sessions={sessions}
              teamId={teamId}
              onSelectSession={onSelectSession}
              onNewSession={onNewSession}
              onSessionDeleted={onSessionDeleted}
            />
          </div>
        </div>
      </ScrollArea>

      {/* The push drawer pane extends 1px past the visible edge to accommodate its divider. */}
      <div className="sidebar-footer relative shrink-0 bg-rail p-2.5 [.ui-drawer-pane_&]:pl-[11px]">
        <div
          aria-hidden="true"
          className="pointer-events-none absolute inset-x-0 -top-4 h-4 bg-[linear-gradient(to_top,var(--rail),transparent)]"
        />
        {drawerActions && (
          <div className="sidebar-rail-actions" inert={!compact}>
            <IconButton label={m.chat_newChat()} onClick={onNewSession}>
              <ComposeIcon size={18} strokeWidth={1.65} aria-hidden="true" />
            </IconButton>
            <IconButton label={m.common_search()} shortcut={searchHint} onClick={onOpenSearch}>
              <Search size={18} strokeWidth={1.65} aria-hidden="true" />
            </IconButton>
          </div>
        )}
        <div className="sidebar-account flex min-w-0 items-center gap-2">
          <BrandAccountMenu
            singleCircle={compact}
            teamId={teamId}
            edition={edition}
            avatarSize={20}
            className="sidebar-account-trigger h-[34px] min-w-0 flex-1 gap-[7px] rounded-[9px] px-[7px] hover:bg-rail-selected enabled:active:bg-ink/15 data-[popup-open]:bg-press"
            side={compact ? 'right' : 'top'}
            align={compact ? 'end' : 'start'}
            sideOffset={6}
            onOpenSettings={onOpenSettings}
            onLogout={onLogout}
          />
          <SidebarUpdateChip compact={compact} className="sidebar-update-chip" />
          {SidebarUsage && (
            <div className="sidebar-usage" inert={compact}>
              <SidebarUsage onOpenSettings={onOpenSettings} />
            </div>
          )}
        </div>
      </div>
    </div>
  )
}
