import { Button } from '@memohai/ui'
import type { TeamSessionsQuery } from '@/data'
import { useMessages } from '@/infra/i18n'

interface SessionListFooterProps {
  sessions: TeamSessionsQuery
  filterBotId?: string | null
  emptyLabel?: string
  hasHiddenRows: boolean
  showMoreRows: () => void
}

export function SessionListFooter({ sessions, filterBotId, emptyLabel, hasHiddenRows, showMoreRows }: SessionListFooterProps) {
  const m = useMessages()
  const hasMore = filterBotId ? sessions.hasMoreForBot(filterBotId) : sessions.hasMore
  const showMore = hasHiddenRows || hasMore
  if (!sessions.isError && !sessions.isLoading && !showMore) {
    return emptyLabel ? <div className="px-2.5 py-3 text-[13px] text-ink-3">{emptyLabel}</div> : null
  }

  return (
    <div className="flex flex-col items-center gap-1 px-1 py-1 text-center text-[13px] text-ink-3">
      {sessions.isError && (
        <div role="alert">
          {m.chat_sessionsLoadFailed()}
          <Button variant="ghost" size="xs" onClick={sessions.retryFailed}>
            {m.common_retry()}
          </Button>
        </div>
      )}
      {sessions.isLoading ? m.common_loading() : showMore && (
        <Button
          type="button"
          variant="ghost"
          size="xs"
          className="w-full text-ink-3 hover:text-ink max-md:min-h-11"
          onClick={() => {
            if (!hasHiddenRows) sessions.loadMore(filterBotId || undefined)
            showMoreRows()
          }}
        >
          {m.chat_showMoreSessions()}
        </Button>
      )}
    </div>
  )
}
