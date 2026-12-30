import { ChevronRight } from 'lucide-react'
import { useState } from 'react'
import {
  Badge,
  Button,
  CalloutBanner,
  CodePanel,
  Dialog,
  DialogBody,
  DialogContent,
  DialogHeader,
  DialogTitle,
  ExpandableSettingsRow,
  InlineLoadingRow,
  Select,
  SettingsRow,
  SettingsSection,
  TablePaginationBar,
  TargetScope,
  type SelectOption,
} from '@memohai/ui'
import { useBotCompactionLogsQuery } from '@/data'
import { useLocale, useMessages, type Messages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError } from '@/shared/feedback/toast-error'
import { formatDateTime } from '@/shared/format'

const PAGE_SIZE = 20
const POLL_INTERVAL_MS = 15_000

type StatusFilter = 'all' | 'ok' | 'pending' | 'error'

function statusBadgeMeta(
  status: string | undefined,
  m: Messages,
): {
  variant: 'ok' | 'accent' | 'danger'
  label: string
} {
  if (status === 'ok') return { variant: 'ok', label: m.bots_compaction_statusOk() }
  if (status === 'pending') return { variant: 'accent', label: m.bots_compaction_statusPending() }
  return { variant: 'danger', label: m.bots_compaction_statusError() }
}

function formatDuration(startedAt?: string, completedAt?: string | null): string {
  if (!startedAt || !completedAt) return '—'
  const ms = new Date(completedAt).getTime() - new Date(startedAt).getTime()
  if (!Number.isFinite(ms) || ms < 0) return '—'
  if (ms < 1000) return `${Math.round(ms)}ms`
  return `${(ms / 1000).toFixed(1)}s`
}

export interface CompactionLogsSectionProps {
  readonly botId: string
  readonly teamId?: string
}

export function CompactionLogsSection({ botId, teamId }: CompactionLogsSectionProps) {
  const m = useMessages()
  const { locale } = useLocale()
  const [logsOpen, setLogsOpen] = useState(false)
  const [statusFilter, setStatusFilter] = useState<StatusFilter>('all')
  const [currentPage, setCurrentPage] = useState(1)

  const [prevBotId, setPrevBotId] = useState(botId)
  if (botId !== prevBotId) {
    setPrevBotId(botId)
    setLogsOpen(false)
    setStatusFilter('all')
    setCurrentPage(1)
  }

  // Lightweight summary fetch so the settings row reflects recent compaction activity.
  const summaryQuery = useBotCompactionLogsQuery(
    botId,
    { limit: 1, offset: 0 },
    { teamId },
  )

  const offset = (currentPage - 1) * PAGE_SIZE
  const dialogQuery = useBotCompactionLogsQuery(
    botId,
    { limit: PAGE_SIZE, offset },
    {
      enabled: logsOpen,
      teamId,
      refetchInterval: logsOpen ? POLL_INTERVAL_MS : false,
      refetchIntervalInBackground: false,
    },
  )

  const summaryItems = summaryQuery.data?.items ?? []
  const summaryTotal = summaryQuery.data?.total_count ?? 0
  const latestLog = summaryItems[0]

  const summaryDescription = (() => {
    if (summaryQuery.isLoading) return m.common_loading()
    if (summaryTotal === 0 || !latestLog) return m.bots_compaction_empty()
    const latestTime = formatDateTime(latestLog.started_at, { locale, fallback: '' })
    const latestStatus = statusBadgeMeta(latestLog.status, m).label
    return latestTime
      ? `${summaryTotal}, ${latestStatus}, ${latestTime}`
      : `${summaryTotal}, ${latestStatus}`
  })()

  const logs = dialogQuery.data?.items ?? []
  const totalCount = dialogQuery.data?.total_count ?? 0
  const filteredLogs =
    statusFilter === 'all' ? logs : logs.filter((item) => item.status === statusFilter)

  const filterOptions: SelectOption<StatusFilter>[] = [
    { value: 'all', label: m.bots_compaction_filterAll() },
    { value: 'ok', label: m.bots_compaction_statusOk() },
    { value: 'pending', label: m.bots_compaction_statusPending() },
    { value: 'error', label: m.bots_compaction_statusError() },
  ]

  return (
    <TargetScope prefix="bot.advanced">
      <SettingsSection
        title={m.bots_tabs_compaction()}
        target="compaction"
        copyLinkLabel={m.v15_workspace_copyLink()}
        copiedLabel={m.v15_workspace_copied()}
      >
        <SettingsRow
          onClick={() => setLogsOpen(true)}
          label={m.bots_compaction_title()}
          description={summaryDescription}
        >
          <ChevronRight size={14} strokeWidth={1.75} className="text-ink-3" aria-hidden />
        </SettingsRow>
      </SettingsSection>

      <Dialog open={logsOpen} onOpenChange={setLogsOpen}>
        <DialogContent size="3xl" showClose>
          <DialogHeader>
            <DialogTitle>{m.bots_compaction_title()}</DialogTitle>
          </DialogHeader>

          <DialogBody>
            <SettingsSection>
              {totalCount > 0 && (
                <SettingsRow label={m.common_status()}>
                  <Select<StatusFilter>
                    label={m.common_status()}
                    value={statusFilter}
                    options={filterOptions}
                    onValueChange={setStatusFilter}
                  />
                </SettingsRow>
              )}

              {dialogQuery.isLoading && logs.length === 0 ? (
                <InlineLoadingRow size="md" surface="card-row">
                  {m.common_loading()}
                </InlineLoadingRow>
              ) : dialogQuery.isError && logs.length === 0 ? (
                <div className="p-3.5">
                  <CalloutBanner
                    tone="danger"
                    title={m.bots_compaction_loadFailed()}
                    description={
                      formatLocalizedApiError(
                        dialogQuery.error,
                        m.bots_compaction_loadFailed(),
                        { m },
                      ).message
                    }
                    details={<ErrorCorrelation error={dialogQuery.error} compact />}
                    action={
                      <Button
                        variant="secondary"
                        size="xs"
                        onClick={() => {
                          void dialogQuery.refetch()
                        }}
                      >
                        {m.common_retry()}
                      </Button>
                    }
                  />
                </div>
              ) : filteredLogs.length === 0 ? (
                <SettingsRow
                  label={m.bots_compaction_empty()}
                  description={totalCount === 0 ? m.bots_compaction_emptyHint() : m.bots_compaction_filterEmpty()}
                />
              ) : (
                filteredLogs.map((log, index) => {
                  const badge = statusBadgeMeta(log.status, m)
                  const startedText = formatDateTime(log.started_at, {
                    locale,
                    fallback: '—',
                  })
                  const durationText = formatDuration(log.started_at, log.completed_at)
                  const usageJson =
                    log.usage !== undefined && log.usage !== null
                      ? JSON.stringify(log.usage, null, 2)
                      : ''
                  const hasDetail = Boolean(log.error_message || usageJson || log.summary)

                  return (
                    <ExpandableSettingsRow
                      key={log.id || index}
                      leading={
                        <Badge variant={badge.variant} size="xs">
                          {badge.label}
                        </Badge>
                      }
                      label={
                        <span className="tabular-nums">
                          {startedText}
                        </span>
                      }
                      description={
                        (log.error_message || log.summary) && (
                          <span className="line-clamp-1">{log.error_message || log.summary}</span>
                        )
                      }
                      trailing={
                        <span className="text-[13px] text-ink-2 tabular-nums">
                          {durationText}
                        </span>
                      }
                    >
                      <div className="space-y-3">
                        {log.error_message && (
                          <CalloutBanner
                            tone="danger"
                            description={<span className="wrap-anywhere whitespace-pre-wrap">{log.error_message}</span>}
                            details={<ErrorCorrelation error={log} compact />}
                          />
                        )}

                        {log.summary && (
                          <CodePanel
                            title={m.common_details()}
                            code={log.summary}
                            maxHeight="max-h-52"
                          />
                        )}

                        {usageJson && (
                          <CodePanel
                            title={m.usage_title()}
                            code={usageJson}
                            maxHeight="max-h-56"
                          />
                        )}

                        {!hasDetail && (
                          <p className="text-[12.5px] text-ink-3">{m.common_noData()}</p>
                        )}
                      </div>
                    </ExpandableSettingsRow>
                  )
                })
              )}
            </SettingsSection>
            {totalCount > PAGE_SIZE && (
              <TablePaginationBar
                mode="offset"
                page={currentPage}
                pageSize={PAGE_SIZE}
                total={totalCount}
                onPageChange={setCurrentPage}
              />
            )}
          </DialogBody>
        </DialogContent>
      </Dialog>
    </TargetScope>
  )
}
