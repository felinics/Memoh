import { ComposeIcon } from '@memohai/icon/ui'
import { touchFeedback, ScrollArea } from '@memohai/ui'
import { ChevronRight, Plus, Search } from 'lucide-react'
import { BrandAccountMenu } from '@/application/shell/UserAccountMenu'
import type { BotSummary, TeamSessionsQuery } from '@/data'
import { activeEdition, type Edition } from '@/editions'
import { useMessages } from '@/infra/i18n'
import { BotGroupList } from '@/modules/bots'
import { SessionList } from '@/modules/chat/session-list'

export interface MobileHomeProps {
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
  readonly edition?: Edition
  readonly onCloseNav: () => void
  readonly onSelectBot: (botId: string) => void
  readonly onOpenBotSettings?: (botId: string) => void
  readonly onSelectSession: (botId: string, sessionId: string) => void
  readonly onNewSession: () => void
  readonly onSessionDeleted?: (botId: string, sessionId: string) => void
  readonly onOpenSearch: () => void
  readonly onRequestCreateBot: () => void
  readonly onOpenSettings: () => void
  readonly onLogout: () => void
}

/**
 * Full-width 1.5 Mobile Home peer (left page of `MobileNavPager`):
 * - Aligns directly with 1.5's real workspace hierarchy: `BotGroupList` (Bots & custom groups)
 *   above `SessionList` (`Pinned` + cross-bot `Sessions` with group/sort controls & long-press sheets).
 * - Bot workspace capabilities (Files, Schedule, Overview, Terminal, Browser, Bot Settings)
 *   stay unified in the right workspace sheet rather than duplicating partial shortcuts here.
 * - Clean 3-control bottom thumb dock: Search, Account (Settings/Usage/Members/Support/Logout), New Chat.
 */
export function MobileHome({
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
  edition = activeEdition,
  onCloseNav,
  onSelectBot,
  onOpenBotSettings,
  onSelectSession,
  onNewSession,
  onSessionDeleted,
  onOpenSearch,
  onRequestCreateBot,
  onOpenSettings,
  onLogout,
}: MobileHomeProps) {
  const m = useMessages()

  const hasActiveBot = Boolean(activeBotId ?? bots[0]?.id)

  return (
    <div className="relative flex h-full min-h-0 w-full flex-col overflow-hidden bg-page text-ink">
      <header className="flex shrink-0 items-center justify-between gap-2 px-4 pt-[calc(var(--safe-top)+8px)] pb-2">
        <div className="min-w-0 flex-1">
          <span className="text-[19px] font-semibold tracking-[-0.02em] text-ink">
            Memoh
          </span>
        </div>

        <div className="flex shrink-0 items-center gap-2">
          <button
            {...touchFeedback}
            type="button"
            aria-label={m.bots_createBot()}
            onClick={onRequestCreateBot}
            className="flex size-(--phone-hit-target) items-center justify-center rounded-full border border-card-border bg-surface text-ink outline-none transition-colors duration-100 select-none pointer-fine:active:bg-press-layer focus-visible:ring-2 focus-visible:ring-accent"
          >
            <Plus size={18} strokeWidth={1.9} aria-hidden="true" />
          </button>
          <button
            {...touchFeedback}
            type="button"
            aria-label={m.settings_backToChat()}
            onClick={onCloseNav}
            className="flex size-(--phone-hit-target) items-center justify-center rounded-full border border-card-border bg-surface text-ink outline-none transition-colors duration-100 select-none pointer-fine:active:bg-press-layer focus-visible:ring-2 focus-visible:ring-accent"
          >
            <ChevronRight size={18} strokeWidth={1.9} aria-hidden="true" />
          </button>
        </div>
      </header>

      <ScrollArea
        overscroll="y"
        className="min-h-0 w-full flex-1"
        viewportClassName="w-full min-w-0 px-3 py-1"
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

      <div className="flex shrink-0 items-center gap-2 px-3.5 pt-2 pb-[calc(max(var(--safe-bottom),10px)+4px)]">
        <button
          {...touchFeedback}
          type="button"
          onClick={onOpenSearch}
          className="flex h-11 min-w-0 flex-1 items-center gap-2 rounded-full border border-card-border bg-surface px-3.5 text-left text-[15px] font-normal text-ink-3 outline-none transition-colors duration-100 select-none pointer-fine:active:bg-press-layer focus-visible:ring-2 focus-visible:ring-accent"
        >
          <Search size={18} strokeWidth={1.9} className="shrink-0" aria-hidden="true" />
          <span className="truncate">{m.chat_searchSessions()}</span>
        </button>

        <div className="shrink-0">
          <BrandAccountMenu
            teamId={teamId}
            edition={edition}
            singleCircle
            className="size-11"
            onOpenSettings={onOpenSettings}
            onLogout={onLogout}
          />
        </div>

        <button
          {...touchFeedback}
          type="button"
          aria-label={m.chat_newChat()}
          disabled={!hasActiveBot}
          onClick={onNewSession}
          className="flex size-11 shrink-0 items-center justify-center rounded-full bg-ink text-page outline-none transition-transform duration-100 select-none active:scale-[0.95] focus-visible:ring-2 focus-visible:ring-accent disabled:pointer-events-none disabled:opacity-40"
        >
          <ComposeIcon size={18} strokeWidth={1.9} aria-hidden="true" />
        </button>
      </div>
    </div>
  )
}
