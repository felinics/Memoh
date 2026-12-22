import { CalendarClock } from 'lucide-react'
import { useState } from 'react'
import { IconButton } from '@memohai/ui'
import { useBotScheduleDetailQuery, useBotSettingsQuery, useScheduleSessionsQuery } from '@/data'
import { useMessages } from '@/infra/i18n'
import { ScheduleHistoryDialog, LINKED_RUN_PAGE_SIZE } from './ScheduleHistoryDialog'
import { resolveSystemTimezone } from './schedule-runtime'

interface ScheduleRunLinkProps {
  teamId: string
  botId: string
  sessionId: string
  scheduleId: string
  botTimezone?: string
}

export function ScheduleRunLink({ teamId, botId, sessionId, scheduleId, botTimezone }: ScheduleRunLinkProps) {
  const m = useMessages()
  const [open, setOpen] = useState(false)
  // A schedule parameter is only a hint. A run that opened a new session has
  // exactly one corresponding log. Never present another task from a stale link.
  const runs = useScheduleSessionsQuery(botId, scheduleId, { limit: LINKED_RUN_PAGE_SIZE }, {
    teamId, verifyOnOpen: true,
  })
  const items = runs.data?.items
  const matches = runs.isSuccess && runs.isFetchedAfterMount && Array.isArray(items)
    ? items.filter((item) => item?.session_id === sessionId)
    : []
  const logId = matches.length === 1 ? matches[0]?.log_id : undefined
  const valid = typeof logId === 'string' && Boolean(logId.trim())
  const detail = useBotScheduleDetailQuery(botId, scheduleId, { enabled: valid, teamId })
  const settings = useBotSettingsQuery(botId, undefined, { enabled: open && valid, teamId })
  const schedule = detail.data
  if (!valid || !detail.isSuccess || !detail.isFetchedAfterMount || schedule?.id !== scheduleId
    || schedule.bot_id !== botId || typeof schedule.name !== 'string') return null

  const label = [m.bots_schedule_title(), schedule.name.trim(), m.bots_tabs_history()].filter(Boolean).join(' / ')
  return (
    <>
      <IconButton
        data-schedule-origin
        className="max-md:size-11"
        size="lg"
        label={label}
        title={label}
        onClick={() => setOpen(true)}
      >
        <CalendarClock size={18} strokeWidth={1.65} aria-hidden="true" />
      </IconButton>
      {open && (
        <ScheduleHistoryDialog
          botId={botId}
          teamId={teamId}
          schedule={schedule}
          initialLogId={logId}
          effectiveTimezone={settings.data?.effective_timezone?.trim() || botTimezone?.trim() || resolveSystemTimezone()}
          open={open}
          onOpenChange={setOpen}
        />
      )}
    </>
  )
}
