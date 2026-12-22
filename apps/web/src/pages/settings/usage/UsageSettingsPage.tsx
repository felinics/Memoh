import {
  Button,
  CalloutBanner,
  DateRangePicker,
  EmptyState,
  FieldStack,
  InlineLoadingRow,
  MetricReadout,
  Pagination,
  Select,
  SettingsRow,
  SettingsSection,
  Spinner,
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
  TargetScope,
  cn,
  useIsMobileViewport,
  useTargetHost,
  type DateRangePreset,
  type DateRangeValue,
} from '@memohai/ui'
import { useState } from 'react'
import {
  apiErrorStatus,
  canUseBotList,
  useBotTokenUsageQuery,
  useBotTokenUsageRecordsQuery,
  useBotsQuery,
  useCurrentTeamId,
  type BotTokenUsageSessionType,
} from '@/data'
import { DataChart, type DataChartProps } from '@/embeds/charts'
import { useLocale, useMessages, type Messages } from '@/infra/i18n'
import { canManageBotPermissions } from '@/modules/bots/shared/permissions'
import { useChatRuntimeStore } from '@/modules/chat'
import { BotSelect } from '@/shared/bot-select'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError } from '@/shared/feedback/toast-error'
import { externalAgentDisplayName, formatDateTimeShort } from '@/shared/format'
import { afterUsageDay, recentUsageDays, usageDays } from '@/shared/format/usage-dates'
import { settings, useNativePanel, type NativeGroup, type SettingsOption } from '@/shared/settings/native-panel'
import { activeEdition } from '@/editions'

const RECORDS_PAGE_SIZE = 20
const ALL_VALUE = 'all'

type SessionTypeOption = typeof ALL_VALUE | BotTokenUsageSessionType
type ModelChartType = 'pie' | 'bar'

const USAGE_BUCKET_TYPES: readonly BotTokenUsageSessionType[] = [
  'chat',
  'discuss',
  'acp_agent',
  'schedule',
  'memory',
]

interface DailyTokenRow {
  readonly day?: string
  readonly input_tokens?: number
  readonly output_tokens?: number
  readonly cache_read_tokens?: number
  readonly reasoning_tokens?: number
}

interface ModelTokenRow {
  readonly model_id?: string
  readonly model_name?: string
  readonly model_slug?: string
  readonly provider_name?: string
  readonly input_tokens?: number
  readonly output_tokens?: number
}

interface UsageRecordRow {
  readonly id?: string
  readonly created_at?: string
  readonly session_type?: string
  readonly harness?: string
  readonly model_name?: string
  readonly model_slug?: string
  readonly provider_name?: string
  readonly input_tokens?: number
  readonly output_tokens?: number
}

export interface UsageSettingsPageProps {
  readonly teamId?: string
}

function isAccessDenied(error: unknown): boolean {
  const status = apiErrorStatus(error)
  return status === 401 || status === 403 || status === 404
}

function buildDayMap(rows: readonly DailyTokenRow[] | undefined): Map<string, DailyTokenRow> {
  const map = new Map<string, DailyTokenRow>()
  for (const row of rows ?? []) {
    if (row.day) map.set(row.day, row)
  }
  return map
}

function formatCompactNumber(n: number): string {
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(1)}M`
  if (n >= 1_000) return `${(n / 1_000).toFixed(1)}K`
  return String(n)
}

function formatShortDay(day: string): string {
  return day.slice(5)
}

function formatPercentAxis(value: number): string {
  return `${value}%`
}

function formatPercentValue(value: number): string {
  return `${value.toFixed(1)}%`
}

function resolveHarnessLabel(harness: string | undefined, unknownLabel: string): string {
  switch (harness) {
    case 'model':
      return 'Memoh'
    case 'acp_agent':
      return 'ACP'
    default:
      return externalAgentDisplayName(harness, unknownLabel)
  }
}

function resolveRecordProviderLabel(name: string | undefined, unknownLabel: string): string {
  return !name || name.toLowerCase() === 'unknown' ? unknownLabel : name
}

function resolveRecordModelLabel(record: UsageRecordRow, unknownLabel: string): string {
  const label = record.model_name || record.model_slug
  return !label || label.toLowerCase() === 'unknown' ? unknownLabel : label
}

function formatModelLabel(item: ModelTokenRow, unknownLabel: string): string {
  const name = item.model_name || item.model_slug || unknownLabel
  return item.provider_name ? `${name} (${item.provider_name})` : name
}

function formatRecordCostValue(micros: number | undefined): string {
  if (micros === undefined || !Number.isFinite(micros) || micros < 0) return '-'
  return activeEdition.usage?.formatCostValue?.(micros) ?? '-'
}

function formatRecordCost(micros: number | undefined, m: Messages): string {
  return activeEdition.usage?.formatCost?.(micros, m) ?? '-'
}

function UsageChart({ height = '18.75rem', ...props }: DataChartProps) {
  const [ready, setReady] = useState(typeof IntersectionObserver === 'undefined')
  if (ready) return <DataChart {...props} height={height} />

  function observePlaceholder(node: HTMLDivElement | null) {
    if (!node) return
    // The modal clips its contents. Start drawing half a chart before it scrolls into view.
    const observer = new IntersectionObserver((entries) => {
      if (entries.some((entry) => entry.isIntersecting)) setReady(true)
    }, {
      root: node.closest('[data-target-scroll-container]'),
      rootMargin: '150px 0px',
    })
    observer.observe(node)
    return () => observer.disconnect()
  }

  return <div ref={observePlaceholder} style={{ height }} />
}

export function UsageSettingsPage({ teamId }: UsageSettingsPageProps = {}) {
  const m = useMessages()
  const { locale } = useLocale()
  const isMobile = useIsMobileViewport()
  const native = useNativePanel()
  const UsagePanel = activeEdition.usage?.nativePanel
  const PeriodUsageSection = activeEdition.usage?.periodSection
  const SandboxMetricsSection = activeEdition.usage?.metricsSection
  const { teamId: activeTeamId } = useCurrentTeamId()
  const resolvedTeamId = teamId ?? activeTeamId

  const activeChatBotId = useChatRuntimeStore((state) => state.activeBotId)

  const [prevTeamId, setPrevTeamId] = useState(resolvedTeamId)
  const [manualBotId, setManualBotId] = useState('')
  const [dateRange, setDateRange] = useState<DateRangeValue>(() => recentUsageDays(7))
  const [selectedSessionType, setSelectedSessionType] = useState<SessionTypeOption>(ALL_VALUE)
  const [selectedModelId, setSelectedModelId] = useState<string>(ALL_VALUE)
  const [selectedModelLabel, setSelectedModelLabel] = useState<string>('')
  const [modelChartType, setModelChartType] = useState<ModelChartType>('pie')
  const [pageState, setPageState] = useState<{ readonly key: string; readonly page: number }>({
    key: '',
    page: 1,
  })

  if (resolvedTeamId !== prevTeamId) {
    setPrevTeamId(resolvedTeamId)
    setManualBotId('')
    setSelectedModelId(ALL_VALUE)
    setSelectedModelLabel('')
    setPageState({ key: '', page: 1 })
  }

  const botsQuery = useBotsQuery({ teamId: resolvedTeamId, verifyOnOpen: true })
  // Per-bot records require management
  // on the bot, even when a different role grants access to the workspace.
  const bots = canUseBotList(botsQuery) ? botsQuery.data : undefined
  const botList = (bots?.items ?? []).filter((bot) =>
    canManageBotPermissions(bot.current_user_permissions),
  )
  const botsLoadFailed = Boolean(botsQuery.error) && !bots
  const isBotsInitialLoading = !botsLoadFailed && botsQuery.isFetching && !bots
  const botsLoadFailedMessage = botsQuery.error
    ? formatLocalizedApiError(botsQuery.error, m.usage_loadFailed(), { prefixFallback: true, m })
        .message || m.usage_loadFailed()
    : m.usage_loadFailed()

  const defaultBotId =
    activeChatBotId && botList.some((bot) => bot.id === activeChatBotId)
      ? activeChatBotId
      : (botList[0]?.id ?? '')

  const selectedBotId =
    manualBotId && botList.some((bot) => bot.id === manualBotId)
      ? manualBotId
      : defaultBotId

  const fallbackRange = recentUsageDays(7)
  const dateFrom = dateRange.start ?? fallbackRange.start ?? ''
  const dateEndInclusive = dateRange.end ?? dateFrom
  const dateTo = afterUsageDay(dateEndInclusive)

  const modelIdFilter = selectedModelId === ALL_VALUE ? undefined : selectedModelId
  const sessionTypeFilter: BotTokenUsageSessionType | undefined =
    selectedSessionType === ALL_VALUE ? undefined : selectedSessionType

  const filterKey = `${resolvedTeamId}|${selectedBotId}|${dateFrom}|${dateTo}|${selectedModelId}|${selectedSessionType}`
  const recordsPageNumber = pageState.key === filterKey ? pageState.page : 1

  const usageQuery = useBotTokenUsageQuery(
    selectedBotId,
    {
      from: dateFrom,
      to: dateTo,
      model_id: modelIdFilter,
      session_type: sessionTypeFilter,
    },
    {
      enabled: Boolean(selectedBotId && dateFrom && dateTo),
      teamId: resolvedTeamId,
    },
  )

  const recordsQuery = useBotTokenUsageRecordsQuery(
    selectedBotId,
    {
      from: dateFrom,
      to: dateTo,
      model_id: modelIdFilter,
      session_type: sessionTypeFilter,
      limit: RECORDS_PAGE_SIZE,
      offset: (recordsPageNumber - 1) * RECORDS_PAGE_SIZE,
    },
    {
      enabled: Boolean(selectedBotId && dateFrom && dateTo),
      teamId: resolvedTeamId,
    },
  )

  // Both endpoints require the same permission. A failed background refresh
  // can still carry previously cached data after a grant was revoked.
  const accessError = [usageQuery.error, recordsQuery.error].find(isAccessDenied)
  const usageError = accessError ?? usageQuery.error
  const usageData = accessError || usageQuery.isPlaceholderData ? undefined : usageQuery.data
  const usageLoadFailed = Boolean(usageError) && !usageData
  const isUsageInitialLoading = !usageLoadFailed && usageQuery.isFetching && !usageData
  const usageLoadFailedMessage = usageError
    ? formatLocalizedApiError(usageError, m.usage_loadFailed(), { prefixFallback: true, m })
        .message || m.usage_loadFailed()
    : m.usage_loadFailed()

  const hasFreshRecordsData = Boolean(recordsQuery.data) && !recordsQuery.isPlaceholderData
  const recordsData =
    accessError || (recordsQuery.isError && recordsQuery.isPlaceholderData) ? undefined : recordsQuery.data
  const recordsList: readonly UsageRecordRow[] = recordsData?.items ?? []
  const recordsLoadFailed = Boolean(recordsQuery.error) && !hasFreshRecordsData
  const isRecordsInitialLoading = !recordsLoadFailed && recordsQuery.isFetching && !recordsData
  const recordsLoadFailedMessage = recordsQuery.error
    ? formatLocalizedApiError(recordsQuery.error, m.usage_loadFailed(), { prefixFallback: true, m })
        .message || m.usage_loadFailed()
    : m.usage_loadFailed()

  const recordsTotal = recordsData?.total ?? 0
  const recordsTotalPages = Math.max(1, Math.ceil(recordsTotal / RECORDS_PAGE_SIZE))
  const recordsPaginationSummary =
    recordsTotal > 0
      ? `${(recordsPageNumber - 1) * RECORDS_PAGE_SIZE + 1}-${Math.min(recordsPageNumber * RECORDS_PAGE_SIZE, recordsTotal)} / ${recordsTotal}`
      : ''

  const unknownLabel = m.usage_unknown()
  const byModelData: readonly ModelTokenRow[] = usageData?.by_model ?? []
  const modelOptions = byModelData.filter((item): item is ModelTokenRow & { readonly model_id: string } =>
    Boolean(item.model_id),
  )

  const modelSelectOptions: SettingsOption[] = [
    { value: ALL_VALUE, label: m.usage_allModels() },
    ...modelOptions.map((item) => ({
      value: item.model_id,
      label: formatModelLabel(item, unknownLabel),
    })),
  ]

  if (
    selectedModelId !== ALL_VALUE
    && !modelSelectOptions.some((opt) => opt.value === selectedModelId)
  ) {
    modelSelectOptions.push({
      value: selectedModelId,
      label: selectedModelLabel || selectedModelId,
    })
  }

  const sessionTypeOptions: readonly { value: SessionTypeOption; label: string }[] = [
    { value: ALL_VALUE, label: m.usage_allTypes() },
    { value: 'chat', label: m.usage_chat() },
    { value: 'discuss', label: m.usage_discuss() },
    { value: 'acp_agent', label: m.usage_acpAgent() },
    { value: 'schedule', label: m.usage_schedule() },
    { value: 'memory', label: m.usage_memory() },
  ]

  const datePresets: readonly DateRangePreset[] = [
    { label: m.usage_last7Days(), range: recentUsageDays(7) },
    { label: m.usage_last30Days(), range: recentUsageDays(30) },
    { label: m.usage_last90Days(), range: recentUsageDays(90) },
  ]

  const dayMaps: Record<BotTokenUsageSessionType, Map<string, DailyTokenRow>> = {
    chat: buildDayMap(usageData?.chat),
    discuss: buildDayMap(usageData?.discuss),
    acp_agent: buildDayMap(usageData?.acp_agent),
    schedule: buildDayMap(usageData?.schedule),
    memory: buildDayMap(usageData?.memory),
  }

  const activeTypes: readonly BotTokenUsageSessionType[] = sessionTypeFilter
    ? [sessionTypeFilter]
    : USAGE_BUCKET_TYPES

  const allDays = usageDays(dateFrom, dateTo)

  // Several charts share one empty state. Keep its identity while focus is visible.
  const host = useTargetHost()
  const activeTarget = host?.activeTarget ?? host?.highlightedTarget
  const chartTarget = ['daily-tokens', 'cache-breakdown', 'cache-hit-rate', 'model-distribution']
    .find((key) => activeTarget === 'settings.usage.' + key)
  const hasData =
    (usageData?.chat?.length ?? 0) > 0
    || (usageData?.discuss?.length ?? 0) > 0
    || (usageData?.acp_agent?.length ?? 0) > 0
    || (usageData?.schedule?.length ?? 0) > 0
    || (usageData?.memory?.length ?? 0) > 0
    || byModelData.length > 0

  let totalInputTokens = 0
  let totalOutputTokens = 0
  let totalCacheReadTokens = 0
  let totalReasoningTokens = 0
  for (const day of allDays) {
    for (const tp of activeTypes) {
      const row = dayMaps[tp].get(day)
      if (!row) continue
      totalInputTokens += row.input_tokens ?? 0
      totalOutputTokens += row.output_tokens ?? 0
      totalCacheReadTokens += row.cache_read_tokens ?? 0
      totalReasoningTokens += row.reasoning_tokens ?? 0
    }
  }
  const avgCacheHitRate =
    totalInputTokens > 0 ? `${((totalCacheReadTokens / totalInputTokens) * 100).toFixed(1)}%` : '-'

  function sumDayField(
    day: string,
    field: 'input_tokens' | 'output_tokens' | 'cache_read_tokens',
  ): number {
    let total = 0
    for (const tp of activeTypes) {
      total += dayMaps[tp].get(day)?.[field] ?? 0
    }
    return total
  }

  const modelNames = byModelData.map((item) => formatModelLabel(item, unknownLabel))
  const modelPieItems = byModelData.map((item) => ({
    name: formatModelLabel(item, unknownLabel),
    value: (item.input_tokens ?? 0) + (item.output_tokens ?? 0),
  }))
  const modelBarSeries = [
    { name: m.usage_inputTokens(), data: byModelData.map((item) => item.input_tokens ?? 0) },
    { name: m.usage_outputTokens(), data: byModelData.map((item) => item.output_tokens ?? 0) },
  ]
  const dailyTokensSeries = [
    { name: m.usage_totalInput(), data: allDays.map((day) => sumDayField(day, 'input_tokens')) },
    { name: m.usage_totalOutput(), data: allDays.map((day) => sumDayField(day, 'output_tokens')) },
  ]
  const cacheBreakdownSeries = [
    {
      name: m.usage_cacheRead(),
      data: allDays.map((day) => sumDayField(day, 'cache_read_tokens')),
    },
    {
      name: m.usage_noCache(),
      data: allDays.map((day) =>
        Math.max(0, sumDayField(day, 'input_tokens') - sumDayField(day, 'cache_read_tokens')),
      ),
    },
  ]
  const cacheHitRateSeries = [
    {
      name: m.usage_cacheHitRate(),
      data: allDays.map((day) => {
        const dayInput = sumDayField(day, 'input_tokens')
        const dayCacheRead = sumDayField(day, 'cache_read_tokens')
        return dayInput > 0 ? Number(((dayCacheRead / dayInput) * 100).toFixed(1)) : 0
      }),
    },
  ]

  function handleBotChange(nextBotId: string) {
    setManualBotId(nextBotId)
    setSelectedModelId(ALL_VALUE)
    setSelectedModelLabel('')
    setPageState({ key: '', page: 1 })
  }

  function handleDateRangeChange(nextRange: DateRangeValue | undefined) {
    if (!nextRange?.start || !nextRange?.end) return
    const [start, end] =
      nextRange.start <= nextRange.end
        ? [nextRange.start, nextRange.end]
        : [nextRange.end, nextRange.start]
    setDateRange({ start, end })
    setPageState({ key: '', page: 1 })
  }

  function handleSessionTypeChange(nextType: SessionTypeOption) {
    setSelectedSessionType(nextType)
    setPageState({ key: '', page: 1 })
  }

  function handleModelChange(nextModelId: string) {
    setSelectedModelId(nextModelId)
    if (nextModelId === ALL_VALUE) {
      setSelectedModelLabel('')
    } else {
      const matched = modelOptions.find((item) => item.model_id === nextModelId)
      if (matched) {
        setSelectedModelLabel(formatModelLabel(matched, unknownLabel))
      }
    }
    setPageState({ key: '', page: 1 })
  }

  function handleRecordsPageChange(nextPage: number) {
    const clamped = Math.max(1, Math.min(nextPage, recordsTotalPages))
    setPageState({ key: filterKey, page: clamped })
  }

  function handleRetryUsage() {
    void usageQuery.refetch()
    void recordsQuery.refetch()
  }

  if (native && UsagePanel) {
    const groups: NativeGroup[] = []
    function section(target: string, group: NativeGroup) {
      groups.push({ ...group, target: `settings.usage.${target}` })
    }
    if (selectedBotId) {
      section('filters', settings.group(m.usage_filters(),
        settings.choice('bot', m.usage_selectBot(), selectedBotId,
          botList.flatMap(bot => bot.id ? [{ value: bot.id, label: bot.display_name?.trim() || bot.id }] : []),
          handleBotChange),
        settings.dates('dates', m.usage_timeRange(), dateRange, datePresets, handleDateRangeChange),
        settings.choice('session', m.usage_sessionType(), selectedSessionType, sessionTypeOptions, handleSessionTypeChange),
        settings.choice('model', m.usage_filterByModel(), selectedModelId, modelSelectOptions, handleModelChange)))
    }
    const loading = isUsageInitialLoading || (!selectedBotId && isBotsInitialLoading)
    if (!loading && !selectedBotId) {
      groups.push(settings.group(undefined, botsLoadFailed
        ? settings.action('retryBots', m.common_retry(), () => void botsQuery.refetch(),
          { disabled: botsQuery.isFetching, description: botsLoadFailedMessage })
        : settings.info(bots?.items?.length ? m.usage_manageBotsOnly() : m.runtimes_noBotAccess())))
    } else if (usageLoadFailed) {
      groups.push(settings.group(undefined, settings.info(usageLoadFailedMessage),
        settings.action('retryUsage', m.common_retry(), handleRetryUsage, { disabled: usageQuery.isFetching })))
    } else if (!loading) {
      groups.push(settings.group(undefined,
        settings.info(m.usage_totalInputTokens(), undefined, { value: formatCompactNumber(totalInputTokens) }),
        settings.info(m.usage_totalOutputTokens(), undefined, { value: formatCompactNumber(totalOutputTokens) }),
        settings.info(m.usage_avgCacheHitRate(), undefined, { value: avgCacheHitRate }),
        settings.info(m.usage_totalReasoningTokens(), undefined, { value: formatCompactNumber(totalReasoningTokens) })))
      if (!hasData || (!byModelData.length && chartTarget === 'model-distribution')) {
        section(chartTarget ?? 'model-distribution', settings.group(undefined, settings.info(m.usage_noData())))
      }
      if (byModelData.length) {
        section('model-distribution', settings.group(undefined,
          settings.choice('chart', m.usage_modelDistribution(), modelChartType, [
            { value: 'pie', label: m.usage_chartPie() }, { value: 'bar', label: m.usage_chartBar() },
          ] as const, setModelChartType),
          settings.chart(modelChartType, m.usage_modelDistribution(), modelNames, modelChartType === 'bar'
            ? modelBarSeries : [{ name: m.usage_tokens(), data: modelPieItems.map(item => item.value) }])))
      }
      if (hasData && allDays.length) {
        section('daily-tokens', settings.group(m.usage_dailyTokens(),
          settings.chart('bar', m.usage_dailyTokens(), allDays, dailyTokensSeries)))
        section('cache-breakdown', settings.group(m.usage_cacheBreakdown(),
          settings.chart('bar', m.usage_cacheBreakdown(), allDays, cacheBreakdownSeries)))
        section('cache-hit-rate', settings.group(m.usage_cacheHitRate(),
          settings.chart('line', m.usage_cacheHitRate(), allDays, cacheHitRateSeries, true)))
      }
      const recordsBusy = isRecordsInitialLoading || recordsQuery.isPlaceholderData
      const records = recordsLoadFailed
        ? [settings.action('retryRecords', m.common_retry(), () => void recordsQuery.refetch(),
          { disabled: recordsQuery.isFetching, description: recordsLoadFailedMessage })]
        : recordsBusy ? [settings.info(m.common_loading())]
          : !recordsList.length ? [settings.info(m.usage_noRecords())]
            : recordsList.map(record => settings.info(resolveRecordModelLabel(record, unknownLabel), [
                record.created_at ? `${formatDateTimeShort(record.created_at, { locale, timeZone: 'UTC' })} UTC` : '—',
                record.session_type === 'memory' ? m.usage_memory() : resolveHarnessLabel(record.harness, unknownLabel),
                resolveRecordProviderLabel(record.provider_name, unknownLabel),
                `${m.usage_colInputTokens()} ${formatCompactNumber(record.input_tokens ?? 0)}`,
                `${m.usage_colOutputTokens()} ${formatCompactNumber(record.output_tokens ?? 0)}`,
              ].join(', '), { value: formatRecordCost(activeEdition.usage?.recordCost?.(record), m) }))
      section('records', settings.group(!recordsBusy && recordsPaginationSummary ? `${m.usage_records()} (${recordsPaginationSummary})` : m.usage_records(),
        ...records,
        !recordsBusy && recordsTotalPages > 1 && settings.action('prev', m.usage_pagination_prevPage(),
          () => handleRecordsPageChange(recordsPageNumber - 1), { disabled: recordsPageNumber === 1 }),
        !recordsBusy && recordsTotalPages > 1 && settings.action('next', m.usage_pagination_nextPage(),
          () => handleRecordsPageChange(recordsPageNumber + 1), { disabled: recordsPageNumber >= recordsTotalPages })))
    }
    return <UsagePanel teamId={resolvedTeamId} groups={groups} loading={loading} />
  }

  return (
    <div className="flex flex-col gap-6">
      {SandboxMetricsSection && <SandboxMetricsSection teamId={resolvedTeamId} />}

      {PeriodUsageSection && <PeriodUsageSection teamId={resolvedTeamId} />}

      <TargetScope prefix="settings.usage">
        <div className="flex flex-col gap-6">
        {selectedBotId && (
          <SettingsSection title={m.usage_filters()} target="filters">
            <div className="grid grid-cols-1 gap-4 p-3.5 md:grid-cols-2 max-md:p-4">
              <FieldStack label={m.usage_selectBot()}>
                <BotSelect
                  value={selectedBotId}
                  onValueChange={handleBotChange}
                  bots={botList}
                  teamId={resolvedTeamId}
                  placeholder={m.usage_selectBotPlaceholder()}
                  aria-label={m.usage_selectBot()}
                />
              </FieldStack>

              <FieldStack label={m.usage_timeRange()}>
                <DateRangePicker
                  value={dateRange}
                  onValueChange={handleDateRangeChange}
                  presets={datePresets}
                  locale={locale}
                  clearable={false}
                  placeholder={m.usage_customRangePlaceholder()}
                  aria-label={m.usage_timeRange()}
                />
              </FieldStack>

              <FieldStack label={m.usage_sessionType()}>
                <Select<SessionTypeOption>
                  variant="field"
                  label={m.usage_sessionType()}
                  value={selectedSessionType}
                  options={sessionTypeOptions}
                  onValueChange={handleSessionTypeChange}
                />
              </FieldStack>

              <FieldStack label={m.usage_filterByModel()}>
                <Select<string>
                  variant="field"
                  label={m.usage_filterByModel()}
                  value={selectedModelId}
                  options={modelSelectOptions}
                  onValueChange={handleModelChange}
                />
              </FieldStack>
            </div>
          </SettingsSection>
        )}

        {isUsageInitialLoading || (!selectedBotId && isBotsInitialLoading) ? (
          <div className="flex items-center justify-center py-16">
            <Spinner size="xl" className="text-ink-3" />
          </div>
        ) : !selectedBotId && botsLoadFailed ? (
          <CalloutBanner
            tone="danger"
            title={botsLoadFailedMessage}
            details={<ErrorCorrelation error={botsQuery.error} compact />}
            action={
              <Button
                variant="secondary"
                size="sm"
                loading={botsQuery.isFetching}
                onClick={() => {
                  void botsQuery.refetch()
                }}
              >
                {m.common_retry()}
              </Button>
            }
          />
        ) : !selectedBotId ? (
          <EmptyState
            bordered
            size="sm"
            title={bots?.items?.length ? m.usage_manageBotsOnly() : m.runtimes_noBotAccess()}
          />
        ) : usageLoadFailed ? (
          <CalloutBanner
            tone="danger"
            title={usageLoadFailedMessage}
            details={<ErrorCorrelation error={usageError} compact />}
            action={
              <Button
                variant="secondary"
                size="sm"
                loading={usageQuery.isFetching}
                onClick={handleRetryUsage}
              >
                {m.common_retry()}
              </Button>
            }
          />
        ) : (
          <>
            <section className="space-y-2">
              <h3 className="px-3.5 text-[12.5px] font-medium text-ink-3">{m.usage_overview()}</h3>
              <div className="grid grid-cols-2 gap-3 md:grid-cols-4">
                <MetricReadout
                  label={m.usage_totalInputTokens()}
                  value={formatCompactNumber(totalInputTokens)}
                />
                <MetricReadout
                  label={m.usage_totalOutputTokens()}
                  value={formatCompactNumber(totalOutputTokens)}
                />
                <MetricReadout
                  label={m.usage_avgCacheHitRate()}
                  value={avgCacheHitRate}
                />
                <MetricReadout
                  label={m.usage_totalReasoningTokens()}
                  value={formatCompactNumber(totalReasoningTokens)}
                />
              </div>
            </section>

            {hasData ? (
              <>
                {byModelData.length === 0 && chartTarget === 'model-distribution' && (
                  <SettingsSection unframed target={chartTarget}>
                    <EmptyState bordered size="sm" title={m.usage_noData()} />
                  </SettingsSection>
                )}
                {byModelData.length > 0 && (
                  <SettingsSection
                    title={m.usage_modelDistribution()}
                    target="model-distribution"
                    action={
                      <Select<ModelChartType>
                        label={m.usage_modelDistribution()}
                        value={modelChartType}
                        options={[
                          { value: 'pie', label: m.usage_chartPie() },
                          { value: 'bar', label: m.usage_chartBar() },
                        ]}
                        onValueChange={setModelChartType}
                        width="w-28"
                      />
                    }
                  >
                    <div className="p-3.5">
                      {modelChartType === 'bar' ? (
                        <UsageChart
                          type="bar"
                          stacked
                          legend="top"
                          categories={modelNames}
                          series={modelBarSeries}
                          xAxisLabelRotate={30}
                          valueFormatter={formatCompactNumber}
                        />
                      ) : (
                        <UsageChart
                          type="pie"
                          pieItems={modelPieItems}
                          tooltipValueLabel={m.usage_tokens()}
                          valueFormatter={formatCompactNumber}
                        />
                      )}
                    </div>
                  </SettingsSection>
                )}

                <SettingsSection title={m.usage_dailyTokens()} target="daily-tokens">
                  <div className="p-3.5">
                    <UsageChart
                      type="bar"
                      stacked
                      categories={allDays}
                      series={dailyTokensSeries}
                      xAxisLabelFormatter={formatShortDay}
                      valueFormatter={formatCompactNumber}
                    />
                  </div>
                </SettingsSection>

                <SettingsSection title={m.usage_cacheBreakdown()} target="cache-breakdown">
                  <div className="p-3.5">
                    <UsageChart
                      type="bar"
                      stacked
                      categories={allDays}
                      series={cacheBreakdownSeries}
                      xAxisLabelFormatter={formatShortDay}
                      valueFormatter={formatCompactNumber}
                    />
                  </div>
                </SettingsSection>

                <SettingsSection title={m.usage_cacheHitRate()} target="cache-hit-rate">
                  <div className="p-3.5">
                    <UsageChart
                      type="line"
                      legend="none"
                      categories={allDays}
                      series={cacheHitRateSeries}
                      yAxisMax={100}
                      xAxisLabelFormatter={formatShortDay}
                      yAxisLabelFormatter={formatPercentAxis}
                      valueFormatter={formatPercentValue}
                    />
                  </div>
                </SettingsSection>
              </>
            ) : (
              <SettingsSection unframed target={chartTarget}>
                <EmptyState bordered size="sm" title={m.usage_noData()} />
              </SettingsSection>
            )}

            <SettingsSection
              title={m.usage_records()}
              target="records"
              action={
                recordsPaginationSummary ? (
                  <span className="text-[12px] text-ink-3 tabular-nums">
                    {recordsPaginationSummary}
                  </span>
                ) : undefined
              }
            >
              {isMobile ? (
                isRecordsInitialLoading ? (
                  <InlineLoadingRow surface="card-row" size="md">
                    {m.common_loading()}
                  </InlineLoadingRow>
                ) : recordsLoadFailed ? (
                  <SettingsRow>
                    <div className="flex w-full flex-col items-center gap-3 text-center text-[13.5px] text-ink-3">
                      <span>{recordsLoadFailedMessage}</span>
                      <ErrorCorrelation error={recordsQuery.error} compact />
                      <Button
                        variant="secondary"
                        size="sm"
                        loading={recordsQuery.isFetching}
                        onClick={() => {
                          void recordsQuery.refetch()
                        }}
                      >
                        {m.common_retry()}
                      </Button>
                    </div>
                  </SettingsRow>
                ) : recordsList.length === 0 ? (
                  <SettingsRow>
                    <span className="w-full text-center text-[13.5px] text-ink-3">
                      {m.usage_noRecords()}
                    </span>
                  </SettingsRow>
                ) : (
                  recordsList.map((record, idx) => (
                    <SettingsRow
                      key={record.id ?? String(idx)}
                      summary
                      className={cn(
                        'transition-opacity',
                        recordsQuery.isFetching && 'opacity-60',
                      )}
                    >
                      <div className="min-w-0 flex-1">
                        <div className="flex items-baseline justify-between gap-3">
                          <span className="min-w-0 truncate text-[14px] font-medium text-ink">
                            {resolveRecordModelLabel(record, unknownLabel)}
                          </span>
                          <span className="shrink-0 text-[13.5px] font-medium text-ink tabular-nums">
                            {activeEdition.usage?.formatCost && formatRecordCost(activeEdition.usage?.recordCost?.(record), m)}
                          </span>
                        </div>
                        <div className="mt-1 flex flex-wrap items-center justify-between gap-x-3 gap-y-0.5 text-[12px] text-ink-3 tabular-nums">
                          <span className="min-w-0 truncate">
                            {[
                              record.created_at
                                ? `${formatDateTimeShort(record.created_at, { locale, timeZone: 'UTC' })} UTC`
                                : '—',
                              record.session_type === 'memory'
                                ? m.usage_memory()
                                : resolveHarnessLabel(record.harness, unknownLabel),
                              resolveRecordProviderLabel(record.provider_name, unknownLabel),
                            ].join(', ')}
                          </span>
                          <span className="inline-flex shrink-0 items-center gap-x-2.5">
                            <span>{`${m.usage_colInputTokens()} ${formatCompactNumber(record.input_tokens ?? 0)}`}</span>
                            <span>{`${m.usage_colOutputTokens()} ${formatCompactNumber(record.output_tokens ?? 0)}`}</span>
                          </span>
                        </div>
                      </div>
                    </SettingsRow>
                  ))
                )
              ) : (
                <Table containerClassName="rounded-none inset-ring-0 bg-transparent">
                  <TableHeader>
                    <TableRow>
                      <TableHead className="pl-3.5 pr-2">{m.usage_colTime()}</TableHead>
                      <TableHead className="px-2">{m.usage_colHarness()}</TableHead>
                      <TableHead className="px-2">{m.usage_colModel()}</TableHead>
                      <TableHead className="px-2">{m.usage_colProvider()}</TableHead>
                      <TableHead align="right" className="px-2">{m.usage_colInputTokens()}</TableHead>
                      <TableHead align="right" className="px-2">{m.usage_colOutputTokens()}</TableHead>
                      {activeEdition.usage?.showCost && <TableHead align="right" className="pl-2 pr-3.5">{activeEdition.usage.costLabel?.(m)}</TableHead>}
                    </TableRow>
                  </TableHeader>
                  <TableBody>
                    {isRecordsInitialLoading ? (
                      <TableRow>
                        <TableCell colSpan={activeEdition.usage?.showCost ? 7 : 6} className="p-0">
                          <div className="flex h-56 items-center justify-center">
                            <Spinner size="xl" className="text-ink-3" />
                          </div>
                        </TableCell>
                      </TableRow>
                    ) : recordsLoadFailed || recordsList.length === 0 ? (
                      <TableRow>
                        <TableCell colSpan={activeEdition.usage?.showCost ? 7 : 6} className="p-0">
                          <div className="flex h-56 items-center justify-center text-ink-3">
                            {recordsLoadFailed ? (
                              <div className="flex flex-col items-center gap-3 px-4 text-center">
                                <span>{recordsLoadFailedMessage}</span>
                                <ErrorCorrelation error={recordsQuery.error} compact />
                                <Button
                                  variant="secondary"
                                  size="sm"
                                  loading={recordsQuery.isFetching}
                                  onClick={() => {
                                    void recordsQuery.refetch()
                                  }}
                                >
                                  {m.common_retry()}
                                </Button>
                              </div>
                            ) : (
                              <span>{m.usage_noRecords()}</span>
                            )}
                          </div>
                        </TableCell>
                      </TableRow>
                    ) : (
                      recordsList.map((record, idx) => {
                        const modelLabel = resolveRecordModelLabel(record, unknownLabel)
                        const providerLabel = resolveRecordProviderLabel(record.provider_name, unknownLabel)
                        return (
                          <TableRow
                            key={record.id ?? String(idx)}
                            className={cn(
                              'transition-opacity',
                              recordsQuery.isFetching && 'opacity-60',
                            )}
                          >
                            <TableCell className="pl-3.5 pr-2 text-[13px] whitespace-nowrap text-ink-3">
                              {formatDateTimeShort(record.created_at, { locale, timeZone: 'UTC' })}
                            </TableCell>
                            <TableCell className="px-2 text-[13px] whitespace-nowrap">
                              {record.session_type === 'memory'
                                ? m.usage_memory()
                                : resolveHarnessLabel(record.harness, unknownLabel)}
                            </TableCell>
                            <TableCell className="px-2 text-[13px]">
                              <div className="max-w-[116px] truncate" title={modelLabel}>
                                {modelLabel}
                              </div>
                            </TableCell>
                            <TableCell className="px-2 text-[13px] text-ink-3">
                              <div className="max-w-[88px] truncate" title={providerLabel}>
                                {providerLabel}
                              </div>
                            </TableCell>
                            <TableCell numeric className="px-2 text-[13px] whitespace-nowrap">
                              {formatCompactNumber(record.input_tokens ?? 0)}
                            </TableCell>
                            <TableCell numeric className="px-2 text-[13px] whitespace-nowrap">
                              {formatCompactNumber(record.output_tokens ?? 0)}
                            </TableCell>
                            {activeEdition.usage?.showCost && (
                              <TableCell numeric className="pl-2 pr-3.5 text-[13px] whitespace-nowrap">
                                {formatRecordCostValue(activeEdition.usage?.recordCost?.(record))}
                              </TableCell>
                            )}
                          </TableRow>
                        )
                      })
                    )}
                  </TableBody>
                </Table>
              )}
            </SettingsSection>

            {recordsTotalPages > 1 && (
              <div className="flex justify-end">
                <Pagination
                  mode="offset"
                  page={recordsPageNumber}
                  totalPages={recordsTotalPages}
                  onPageChange={handleRecordsPageChange}
                />
              </div>
            )}
          </>
        )}
        </div>
      </TargetScope>
    </div>
  )
}
