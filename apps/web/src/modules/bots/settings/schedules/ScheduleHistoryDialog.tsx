import { useRef, useState } from 'react'
import { useQueryClient } from '@tanstack/react-query'
import { useRouter } from '@tanstack/react-router'
import { ChevronRight, CircleAlert, MessageSquare, RefreshCw } from 'lucide-react'
import {
  Badge,
  Button,
  CalloutBanner,
  CodePanel,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogTitle,
  EmptyState,
  ExpandableSettingsRow,
  IconButton,
  InlineLoadingRow,
  SegmentedControl,
  SegmentedItem,
  GroupedCard,
  SettingsSection,
  Spinner,
} from '@memohai/ui'
import {
  QUERY_KEY_HEADS,
  useBotQuery,
  useBotScheduleLogsQuery,
  useCurrentTeamId,
  useScheduleSessionsQuery,
} from '@/data'
import { useLocale, useMessages, type Messages } from '@/infra/i18n'
import { useRetainedValue } from '@/shared'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError } from '@/shared/feedback/toast-error'
import { formatCalendarTime, formatDateTime } from '@/shared/format'
import { lookupErrorMessage } from '@/shared/i18n/error-messages'
import { buildSessionPath } from '@/shared/routing'
import type { ScheduleRecordLike } from './schedule-runtime'

type HistoryTab = 'sessions' | 'logs'

const SESSIONS_PAGE_SIZE = 20
// The run API caps each page at 100. The link and dialog share the same page.
export const LINKED_RUN_PAGE_SIZE = 100

function formatDuration(startedAt?: string, completedAt?: string | null): string {
  if (!startedAt || !completedAt) return '—'
  const ms = new Date(completedAt).getTime() - new Date(startedAt).getTime()
  if (!Number.isFinite(ms) || ms < 0) return '—'
  if (ms < 1000) return `${Math.round(ms)}ms`
  return `${(ms / 1000).toFixed(1)}s`
}

function logStatusBadge(
  status: string | undefined,
  m: Messages,
): {
  variant: 'ok' | 'danger' | 'accent' | 'neutral'
  label: string
} {
  if (status === 'ok' || status === 'success') {
    return { variant: 'ok', label: m.bots_compaction_statusOk() }
  }
  if (status === 'running' || status === 'pending') {
    return { variant: 'accent', label: m.bots_compaction_statusPending() }
  }
  if (status === 'error' || status === 'failed') {
    return { variant: 'danger', label: m.bots_compaction_statusError() }
  }
  return { variant: 'neutral', label: status || m.common_status() }
}

function formatScheduleErrorCode(code: string | undefined, m: Messages): string {
  const trimmed = code?.trim() ?? ''
  if (!trimmed) return ''
  switch (trimmed.replace(/\./g, '_')) {
    case 'schedule_execution_timeout':
      return m.errors_schedule_execution_timeout()
    case 'schedule_model_conflict':
      return m.errors_schedule_model_conflict()
    case 'schedule_model_required':
      return m.errors_schedule_model_required()
    case 'schedule_model_unusable':
      return m.errors_schedule_model_unusable()
    case 'schedule_not_found':
      return m.errors_schedule_not_found()
    case 'schedule_run_target_conflict':
      return m.errors_schedule_run_target_conflict()
    case 'schedule_session_mode_unsupported':
      return m.errors_schedule_session_mode_unsupported()
    case 'internal':
      return m.errors_internal()
    default:
      return lookupErrorMessage(trimmed, undefined, undefined, m) ?? m.bots_schedule_sessions_failed()
  }
}

interface ScheduleSessionItemLike {
  readonly log_id?: string
  readonly session_id?: string
  readonly title?: string
  readonly status?: string
  readonly error_code?: string
  readonly started_at?: string
  readonly completed_at?: string | null
}

function sessionItemKey(item: ScheduleSessionItemLike): string {
  return item.log_id || `${item.session_id ?? ''}:${item.started_at ?? ''}`
}

function mergeSessionPages(
  prior: readonly ScheduleSessionItemLike[],
  current: readonly ScheduleSessionItemLike[],
): readonly ScheduleSessionItemLike[] {
  if (prior.length === 0) return current
  if (current.length === 0) return prior
  const seen = new Set(prior.map(sessionItemKey))
  const merged = [...prior]
  for (const item of current) {
    const key = sessionItemKey(item)
    if (!seen.has(key)) {
      seen.add(key)
      merged.push(item)
    }
  }
  return merged
}

export interface ScheduleHistoryDialogProps {
  readonly botId: string
  readonly teamId?: string
  readonly schedule: ScheduleRecordLike | null
  readonly initialLogId?: string
  readonly effectiveTimezone: string
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly onOpenSession?: (sessionId: string, scheduleId: string) => void
}

export function ScheduleHistoryDialog({
  botId,
  teamId,
  schedule,
  effectiveTimezone,
  initialLogId,
  open,
  onOpenChange,
  onOpenSession,
}: ScheduleHistoryDialogProps) {
  const m = useMessages()
  const { locale } = useLocale()
  const router = useRouter({ warn: false })
  const queryClient = useQueryClient()
  const { teamId: activeTeamId } = useCurrentTeamId()
  const resolvedTeamId = teamId ?? activeTeamId
  const botQuery = useBotQuery(botId, { enabled: open && Boolean(botId), teamId })

  const displaySchedule = useRetainedValue(schedule, open)
  const scheduleId = displaySchedule?.id ?? ''
  const scheduleName = displaySchedule?.name?.trim() || m.bots_schedule_title()

  const [tab, setTab] = useState<HistoryTab>('sessions')
  const [cursor, setCursor] = useState<string | undefined>(undefined)
  const [priorSessions, setPriorSessions] = useState<readonly ScheduleSessionItemLike[]>([])

  const resetKey = open ? `${resolvedTeamId}:${botId}:${scheduleId}` : 'closed'
  const [prevResetKey, setPrevResetKey] = useState('closed')
  if (resetKey !== prevResetKey) {
    setPrevResetKey(resetKey)
    if (open) {
      setTab('sessions')
      setCursor(undefined)
      setPriorSessions([])
    }
  }

  const positioned = useRef(false)
  const sessionsQuery = useScheduleSessionsQuery(
    botId,
    scheduleId,
    cursor ? { limit: SESSIONS_PAGE_SIZE, cursor } : { limit: initialLogId ? LINKED_RUN_PAGE_SIZE : SESSIONS_PAGE_SIZE },
    { enabled: open && Boolean(scheduleId), teamId },
  )

  const logsQuery = useBotScheduleLogsQuery(botId, scheduleId || undefined, {
    enabled: open && Boolean(scheduleId),
    teamId,
  })

  const pinnedSession = displaySchedule?.run_target === 'existing_session'
    ? displaySchedule.target_session_id?.trim()
    : undefined

  const pageSessions = sessionsQuery.data?.items ?? []
  const sessions = cursor ? mergeSessionPages(priorSessions, pageSessions) : pageSessions
  const nextCursor = sessionsQuery.data?.next_cursor ?? ''
  const isLoadingMoreSessions = Boolean(cursor) && sessionsQuery.isFetching
  const loadMoreFailed = Boolean(cursor) && sessionsQuery.isError && sessions.length > 0
  const logs = logsQuery.data?.items ?? []

  function handleOpenRunSession(sessionId: string) {
    const sid = sessionId.trim()
    if (!sid) return
    const handle = botQuery.data?.name?.trim() || botId
    onOpenChange(false)
    if (onOpenSession) onOpenSession(sid, scheduleId)
    else router?.history.push(buildSessionPath(handle, sid) + '?' + new URLSearchParams({ schedule: scheduleId }))
  }

  function handleLoadMoreSessions() {
    if (!nextCursor || sessionsQuery.isFetching) return
    setPriorSessions(sessions)
    setCursor(nextCursor)
  }

  async function handleRefresh() {
    if (tab === 'sessions') {
      const wasPaginated = Boolean(cursor)
      setPriorSessions([])
      setCursor(undefined)
      await queryClient.invalidateQueries({
        queryKey: [QUERY_KEY_HEADS.schedules, 'sessions', resolvedTeamId, botId, scheduleId],
      })
      if (!wasPaginated) {
        await sessionsQuery.refetch()
      }
    } else {
      await logsQuery.refetch()
    }
  }

  const isRefreshing = tab === 'sessions' ? sessionsQuery.isFetching : logsQuery.isFetching

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent size="3xl" showClose>
        <DialogHeader>
          <DialogTitle>{scheduleName}</DialogTitle>
          <DialogDescription>
            {m.bots_tabs_history()} ({effectiveTimezone})
          </DialogDescription>
        </DialogHeader>

        <div className="mt-3 flex flex-wrap items-center justify-between gap-2">
          <SegmentedControl label={m.bots_tabs_history()} size="sm">
            <SegmentedItem active={tab === 'sessions'} onClick={() => setTab('sessions')}>
              {m.bots_schedule_history_tabRuns()}
            </SegmentedItem>
            <SegmentedItem active={tab === 'logs'} onClick={() => setTab('logs')}>
              {m.bots_dependencies_progress_log()}
            </SegmentedItem>
          </SegmentedControl>

          <div className="flex items-center gap-2">
            {pinnedSession && (
              <IconButton
                label={m.bots_schedule_sessions_openPinned()}
                size="sm"
                onClick={() => handleOpenRunSession(pinnedSession)}
              >
                <MessageSquare size={15} strokeWidth={1.75} aria-hidden="true" />
              </IconButton>
            )}
            <Button
              variant="secondary"
              size="xs"
              disabled={isRefreshing}
              loading={isRefreshing && (tab === 'sessions' ? sessions.length > 0 && !isLoadingMoreSessions : logs.length > 0)}
              leadingIcon={<RefreshCw size={12.5} strokeWidth={1.75} aria-hidden="true" />}
              onClick={() => {
                void handleRefresh()
              }}
            >
              {m.common_refresh()}
            </Button>
          </div>
        </div>

        <DialogBody divided>
          {tab === 'sessions' ? (
            sessionsQuery.isLoading && sessions.length === 0 ? (
              <InlineLoadingRow surface="tab" size="md">
                {m.common_loading()}
              </InlineLoadingRow>
            ) : sessionsQuery.isError && sessions.length === 0 ? (
              <CalloutBanner
                tone="danger"
                title={m.bots_schedule_loadFailed()}
                description={
                  formatLocalizedApiError(sessionsQuery.error, m.bots_schedule_loadFailed(), { m })
                    .message
                }
                details={<ErrorCorrelation error={sessionsQuery.error} compact />}
                action={
                  <Button
                    variant="secondary"
                    size="xs"
                    onClick={() => {
                      void sessionsQuery.refetch()
                    }}
                  >
                    {m.common_retry()}
                  </Button>
                }
              />
            ) : sessions.length === 0 ? (
              <EmptyState title={m.bots_schedule_sessions_empty()} size="sm" />
            ) : (
              <div className="space-y-3">
                <GroupedCard bordered dividerInset="0.875rem 0" className="bg-transparent">
                  {sessions.map((run, index) => {
                    const isRunning = !run.completed_at || run.status === 'running'
                    const badge = logStatusBadge(isRunning ? 'running' : run.status, m)
                    const runLabel = run.title?.trim() || scheduleName
                    const startedText = formatCalendarTime(run.started_at, {
                      locale,
                      timeZone: effectiveTimezone,
                      hour12: false,
                    })
                    const localizedRunError = formatScheduleErrorCode(run.error_code, m)
                    const subParts = [
                      !run.session_id ? m.bots_schedule_sessions_notStarted() : undefined,
                      localizedRunError || undefined,
                    ].filter(Boolean)

                    const runSessionId = run.session_id?.trim() ?? ''
                    const rowContent = (
                      <>
                        <div className="min-w-0 flex-1">
                          <div className="truncate font-medium text-ink">{runLabel}</div>
                          {subParts.length > 0 && (
                            <div className="truncate text-[12px] text-ink-3">
                              {subParts.join(', ')}
                            </div>
                          )}
                        </div>
                        <div className="flex shrink-0 items-center gap-2">
                          {isRunning ? (
                            <Spinner size="xs" />
                          ) : run.status === 'error' ? (
                            <CircleAlert
                              size={14}
                              strokeWidth={1.75}
                              className="text-danger"
                              aria-label={m.bots_schedule_sessions_failed()}
                            />
                          ) : null}
                          <Badge variant={badge.variant} size="xs">
                            {badge.label}
                          </Badge>
                          <span className="text-[12px] text-ink-3 tabular-nums">
                            {startedText || '—'}
                          </span>
                          {runSessionId && (
                            <ChevronRight
                              size={14}
                              strokeWidth={1.65}
                              className="shrink-0 text-ink-3"
                              aria-hidden="true"
                            />
                          )}
                        </div>
                      </>
                    )

                    if (runSessionId) {
                      return (
                        <button
                          key={run.log_id || `${runSessionId}-${index}`}
                          type="button"
                          aria-current={initialLogId && run.log_id === initialLogId ? true : undefined}
                          ref={initialLogId && run.log_id === initialLogId ? (row) => {
                            if (!row || positioned.current) return
                            positioned.current = true
                            row.scrollIntoView({ block: 'center' })
                          } : undefined}
                          onClick={() => handleOpenRunSession(runSessionId)}
                          className="relative flex min-h-11 w-full cursor-pointer items-center gap-3 px-3.5 py-2.5 text-left text-[13.5px] outline-none aria-current:bg-hover-soft"
                        >
                          {rowContent}
                        </button>
                      )
                    }

                    return (
                      <div
                        key={run.log_id || `run-${index}`}
                        className="relative flex min-h-11 items-center gap-3 px-3.5 py-2.5 text-[13.5px]"
                      >
                        {rowContent}
                      </div>
                    )
                  })}
                </GroupedCard>

                {loadMoreFailed && (
                  <CalloutBanner
                    tone="danger"
                    title={m.bots_schedule_loadFailed()}
                    description={
                      formatLocalizedApiError(sessionsQuery.error, m.bots_schedule_loadFailed(), {
                        m,
                      }).message
                    }
                    details={<ErrorCorrelation error={sessionsQuery.error} compact />}
                    action={
                      <Button
                        variant="secondary"
                        size="xs"
                        onClick={() => {
                          void sessionsQuery.refetch()
                        }}
                      >
                        {m.common_retry()}
                      </Button>
                    }
                  />
                )}

                {(nextCursor || isLoadingMoreSessions) && !loadMoreFailed && (
                  <div className="flex justify-center">
                    <Button
                      variant="secondary"
                      size="xs"
                      loading={sessionsQuery.isFetching}
                      disabled={sessionsQuery.isFetching}
                      onClick={handleLoadMoreSessions}
                    >
                      {m.chat_showMoreSessions()}
                    </Button>
                  </div>
                )}
              </div>
            )
          ) : logsQuery.isLoading && logs.length === 0 ? (
            <InlineLoadingRow surface="tab" size="md">
              {m.common_loading()}
            </InlineLoadingRow>
          ) : logsQuery.isError && logs.length === 0 ? (
            <CalloutBanner
              tone="danger"
              title={m.bots_schedule_loadFailed()}
              description={
                formatLocalizedApiError(logsQuery.error, m.bots_schedule_loadFailed(), { m }).message
              }
              details={<ErrorCorrelation error={logsQuery.error} compact />}
              action={
                <Button
                  variant="secondary"
                  size="xs"
                  onClick={() => {
                    void logsQuery.refetch()
                  }}
                >
                  {m.common_retry()}
                </Button>
              }
            />
          ) : logs.length === 0 ? (
            <EmptyState title={m.bots_schedule_sessions_empty()} size="sm" />
          ) : (
            <SettingsSection bordered>
              {logs.map((log, index) => {
                const badge = logStatusBadge(log.completed_at ? log.status : 'running', m)
                const startedText = formatDateTime(log.started_at, {
                  locale,
                  timeZone: effectiveTimezone,
                  fallback: '—',
                })
                const durationText = formatDuration(log.started_at, log.completed_at)
                const errorText =
                  log.error_message?.trim() || formatScheduleErrorCode(log.error_code, m)
                const resultText = log.result_text?.trim() || ''
                const usageJson =
                  log.usage !== undefined && log.usage !== null
                    ? JSON.stringify(log.usage, null, 2)
                    : ''

                return (
                  <ExpandableSettingsRow
                    key={log.id || index}
                    first={index === 0}
                    leading={
                      <Badge variant={badge.variant} size="xs">
                        {badge.label}
                      </Badge>
                    }
                    label={
                      <span className="font-mono text-[12.5px] tabular-nums">{startedText}</span>
                    }
                    description={
                      errorText ? (
                        <span className="text-danger">{errorText}</span>
                      ) : (
                        resultText || undefined
                      )
                    }
                    trailing={
                      <span className="font-mono text-[12px] text-ink-3 tabular-nums">
                        {durationText}
                      </span>
                    }
                  >
                    <div className="space-y-3">
                      {errorText && (
                        <CalloutBanner
                          tone="danger"
                          description={<span className="font-mono text-[12px] whitespace-pre-wrap text-ink">{errorText}</span>}
                          details={<ErrorCorrelation error={log} compact />}
                        />
                      )}
                      {resultText && (
                        <CodePanel
                          title={m.common_details()}
                          code={resultText}
                          maxHeight="max-h-56"
                        />
                      )}
                      {usageJson && (
                        <CodePanel
                          title={m.usage_title()}
                          code={usageJson}
                          maxHeight="max-h-56"
                        />
                      )}
                      {!errorText && !resultText && !usageJson && (
                        <p className="text-[12.5px] text-ink-3">{m.common_noData()}</p>
                      )}
                    </div>
                  </ExpandableSettingsRow>
                )
              })}
            </SettingsSection>
          )}
        </DialogBody>
      </DialogContent>
    </Dialog>
  )
}
