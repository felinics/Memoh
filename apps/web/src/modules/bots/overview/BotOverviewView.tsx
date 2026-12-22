import { useState, type ReactNode } from 'react'
import { ChevronRight, Monitor, Play, RotateCw, type LucideIcon } from 'lucide-react'
import {
  Button,
  CalloutBanner,
  ExpandableSettingsRow,
  RowLabel,
  SettingsRow,
  SettingsSection,
  Skeleton,
  StatusDot,
  TargetScope,
  useTargetAvailability,
  useTargetGate,
  cn,
  useIsMobileViewport,
  useTargetPendingBarrier,
} from '@memohai/ui'
import {
  apiErrorStatus,
  useBotChannelsQuery,
  useBotQuery,
  useBotTokenUsageQuery,
  useContainerMetricsQuery,
  useContainerQuery,
  useModelsQuery,
  useBotSettingsQuery,
  useServerCapabilitiesQuery,
  useStartContainerMutation,
  useStopContainerMutation,
} from '@/data'
import { DataChart } from '@/embeds/charts'
import { useMessages } from '@/infra/i18n'
import { formatLocalIsoDate } from '@/shared/format'
import { toastApiError } from '@/shared/feedback/toast-error'
import { ChannelIcon } from '@/shared/icons'
import { useTargetOrchestrator } from '@/shared/targets'
import { formatChannelPlatformLabel, formatContainerStatusLabel } from '../settings/labels'
import type { BotSettingsSectionId } from '../settings/types'
import { resolveContainerLiveState } from '../shared/container-state'
import { BotChecksPanel } from './BotChecksPanel'
import { workspaceExtensions } from '@/data/edition-extensions'
import {
  buildLast30Days,
  canManageBotPermissions,
  formatCompactCount,
  resolveBotStatusMeta,
  resolveBotWorkspaceBackend,
} from './overview-helpers'

export interface BotOverviewViewProps {
  readonly active: boolean
  readonly botId: string
  readonly tools: readonly { label: string; Icon: LucideIcon; open: () => void }[]
  readonly teamId?: string
  readonly onNavigateSettings?: (section: BotSettingsSectionId) => void
  readonly desktopPreview?: (running: boolean | undefined) => ReactNode
  readonly onOpenDesktop?: () => void
  readonly onOpenChannelSession?: (platform: string, sessionId: string, title?: string) => void
  readonly className?: string
}

const RUNTIME_POLL_MS = 10_000

function readOptionalChannelSessionId(channel: unknown): string | undefined {
  if (!channel || typeof channel !== 'object') return undefined
  const raw = (channel as { session_id?: unknown }).session_id
  if (typeof raw !== 'string') return undefined
  const trimmed = raw.trim()
  return trimmed || undefined
}

interface DailyTokenUsageRow {
  readonly day?: string
  readonly input_tokens?: number
  readonly output_tokens?: number
  readonly cache_read_tokens?: number
}

function buildDayMap(rows: readonly DailyTokenUsageRow[] | undefined): Map<string, DailyTokenUsageRow> {
  const map = new Map<string, DailyTokenUsageRow>()
  for (const row of rows ?? []) {
    if (row.day) map.set(row.day, row)
  }
  return map
}

function formatShortDay(day: string): string {
  return day.slice(5)
}

function OverviewMetrics({ items }: {
  readonly items: readonly { key: string; label: string; value: string }[]
}) {
  return (
    <span className="grid w-full auto-cols-[minmax(max-content,1fr)] grid-flow-col gap-2">
      {items.map(({ key, label, value }) => (
        <span key={key} className="flex min-w-0 flex-col gap-0.5">
          <span className="text-[12px] text-ink-2">{label}</span>
          <span className="text-[14px] font-medium text-ink tabular-nums">{value}</span>
        </span>
      ))}
    </span>
  )
}

export function BotOverviewView({
  active,
  botId,
  tools,
  teamId,
  onNavigateSettings,
  desktopPreview,
  onOpenDesktop,
  onOpenChannelSession,
  className,
}: BotOverviewViewProps) {
  const m = useMessages()
  const isMobile = useIsMobileViewport()
  const mobileTools = isMobile ? tools : []
  const targetOrchestrator = useTargetOrchestrator()
  const [checksOpen, setChecksOpen] = useState(false)
  const [usageOpen, setUsageOpen] = useState(false)
  const [restartingContainer, setRestartingContainer] = useState(false)
  if (targetOrchestrator?.activeTarget === 'bot.usage' && !usageOpen) {
    setUsageOpen(true)
  }

  const ComputerResourcesRow = workspaceExtensions().resources
  const botQuery = useBotQuery(botId, { teamId })
  const bot = botQuery.data
  const botMissing = !bot && apiErrorStatus(botQuery.error) === 404
  const botLoadFailed = !bot && botQuery.isError && !botMissing
  const canManageBot = bot ? canManageBotPermissions(bot.current_user_permissions) : false

  const canQueryBot = !botMissing && !botLoadFailed
  const settingsQuery = useBotSettingsQuery(botId, undefined, { teamId, enabled: canQueryBot })
  const capabilitiesQuery = useServerCapabilitiesQuery({ teamId })
  const usesChatModel = Boolean(
    canManageBot && settingsQuery.data && (settingsQuery.data.chat_runtime ?? 'model') === 'model',
  )
  const defaultModelId = settingsQuery.data?.chat_model_id?.trim()
  const needsModelCheck = Boolean(
    usesChatModel && !defaultModelId &&
    capabilitiesQuery.isSuccess && !capabilitiesQuery.data.defaultChatModel?.trim(),
  )
  const showDefaultModel = Boolean(!isMobile && usesChatModel && defaultModelId)
  const modelsQuery = useModelsQuery({ teamId, enabled: needsModelCheck || showDefaultModel })

  const chatModels = modelsQuery.data?.filter((item) => item.type === 'chat' && item.enable !== false)
  const needsChatModel = needsModelCheck && modelsQuery.isSuccess && chatModels?.length === 0
  const showReminders = needsChatModel && canManageBot
  useTargetAvailability('bot.reminders',
    botQuery.isLoading || settingsQuery.isLoading || capabilitiesQuery.isLoading || modelsQuery.isLoading
      ? undefined
      : showReminders)

  const containerQuery = useContainerQuery(botId, {
    teamId,
    enabled: canQueryBot && canManageBot,
  })
  useTargetPendingBarrier(botQuery.isLoading || settingsQuery.isLoading || containerQuery.isLoading, 'bot')
  const isContainerBot =
    canManageBot && resolveBotWorkspaceBackend(containerQuery.data?.workspace_backend) === 'container'
  const botManageForbidden = !botQuery.isLoading && Boolean(bot) && !canManageBot
  const containerCheckLoading = botQuery.isLoading || containerQuery.isLoading
  useTargetGate(botManageForbidden ? 'bot.usage' : undefined, 'forbidden', { absolute: true })
  useTargetGate(botManageForbidden ? 'bot.computer-resources' : undefined, 'forbidden', { absolute: true })
  useTargetAvailability(
    'bot.computer-resources',
    containerCheckLoading ? undefined : botManageForbidden || isContainerBot,
  )
  useTargetAvailability(
    'bot.overview-container',
    containerCheckLoading ? undefined : isContainerBot || mobileTools.length > 0,
  )

  const preliminaryLive = resolveContainerLiveState(containerQuery.data)
  const shouldPollRuntime =
    isContainerBot &&
    canQueryBot &&
    (preliminaryLive.isRunning || preliminaryLive.isPaused || preliminaryLive.isZombie)

  const metricsQuery = useContainerMetricsQuery(botId, {
    teamId,
    enabled: active && canQueryBot && canManageBot && isContainerBot,
    refetchInterval: shouldPollRuntime ? RUNTIME_POLL_MS : false,
    refetchIntervalInBackground: false,
  })

  const channelsQuery = useBotChannelsQuery(botId, {
    teamId,
    enabled: canQueryBot && canManageBot,
  })

  const usageDays = buildLast30Days()
  const usageFrom = usageDays[0] ?? formatLocalIsoDate(new Date())
  const usageEndDate = new Date()
  usageEndDate.setDate(usageEndDate.getDate() + 1)
  const usageTo = formatLocalIsoDate(usageEndDate)
  const tokenUsageQuery = useBotTokenUsageQuery(
    botId,
    { from: usageFrom, to: usageTo },
    { teamId, enabled: canQueryBot && canManageBot },
  )

  const startContainer = useStartContainerMutation()
  const stopContainer = useStopContainerMutation()

  if (botMissing || botLoadFailed) {
    // BotProfileHeader renders the primary not-found / retry error state above;
    // keep the overview body empty to avoid duplicate error chrome.
    return null
  }

  const statusMeta = resolveBotStatusMeta(bot, m)
  const containerLive = resolveContainerLiveState(
    containerQuery.data,
    metricsQuery.data?.status?.task_running,
    startContainer.isPending || stopContainer.isPending || restartingContainer,
  )

  const containerStatusText = containerQuery.isLoading
    ? '—'
    : containerLive.isZombie
      ? m.bots_container_taskStopped()
      : formatContainerStatusLabel(containerQuery.data?.status, undefined, m)

  const defaultModel = showDefaultModel
    ? chatModels?.find((item) => item.id === defaultModelId || item.model_id === defaultModelId)
    : undefined
  const canStart = Boolean(
    canManageBot && containerQuery.data && !containerLive.isZombie && !containerLive.isRunning,
  )

  // 30-day token usage aggregation
  const chatDayMap = buildDayMap(tokenUsageQuery.data?.chat)
  const scheduleDayMap = buildDayMap(tokenUsageQuery.data?.schedule)

  let totalInput = 0
  let totalOutput = 0
  let totalCacheRead = 0
  for (const day of usageDays) {
    const chatRow = chatDayMap.get(day)
    const scheduleRow = scheduleDayMap.get(day)
    totalInput += (chatRow?.input_tokens ?? 0) + (scheduleRow?.input_tokens ?? 0)
    totalOutput += (chatRow?.output_tokens ?? 0) + (scheduleRow?.output_tokens ?? 0)
    totalCacheRead += (chatRow?.cache_read_tokens ?? 0) + (scheduleRow?.cache_read_tokens ?? 0)
  }
  const totalTokens = totalInput + totalOutput
  const hasUsage = totalTokens > 0
  const cacheHitRate = totalInput > 0 ? `${Math.round((totalCacheRead / totalInput) * 100)}%` : '—'

  const usageStats = [
    { key: 'input', label: m.bots_overview_usageInput(), value: formatCompactCount(totalInput) },
    { key: 'output', label: m.bots_overview_usageOutput(), value: formatCompactCount(totalOutput) },
    { key: 'cache', label: m.bots_overview_usageCacheHit(), value: cacheHitRate },
  ]

  const dailyUsageSeries = [
    {
      name: m.bots_overview_usageInput(),
      data: usageDays.map(
        (day) => (chatDayMap.get(day)?.input_tokens ?? 0) + (scheduleDayMap.get(day)?.input_tokens ?? 0),
      ),
    },
    {
      name: m.bots_overview_usageOutput(),
      data: usageDays.map(
        (day) =>
          (chatDayMap.get(day)?.output_tokens ?? 0) + (scheduleDayMap.get(day)?.output_tokens ?? 0),
      ),
    },
  ]

  const channels = channelsQuery.data?.items ?? []
  const canConnectChannel = !isMobile && channelsQuery.isSuccess && channels.length === 0 && Boolean(onNavigateSettings)

  async function handleRestartContainer() {
    if (!canManageBot) return
    setRestartingContainer(true)
    try {
      await stopContainer.mutateAsync({ botId, teamId })
      await startContainer.mutateAsync({ botId, teamId })
      void containerQuery.refetch()
      void metricsQuery.refetch()
    } catch (error) {
      toastApiError(error)
    } finally {
      setRestartingContainer(false)
    }
  }

  return (
    <TargetScope prefix="bot">
      <div className={cn('@container/pane w-full min-w-0 space-y-5 md:space-y-6', className)}>
        {statusMeta.hasIssue && (
          <CalloutBanner
            tone="danger"
            title={statusMeta.issueTitle}
            description={m.bots_overview_issueHint()}
            onClick={() => setChecksOpen(true)}
          />
        )}

        {isContainerBot && containerLive.isZombie && (
          <CalloutBanner
            tone="warning"
            title={`${m.bots_checks_keys_containerTask()}: ${m.bots_container_taskStopped()}`}
            description={m.bots_container_taskStoppedDesc()}
            action={
              canManageBot ? (
                <div className="flex flex-wrap items-center gap-1.5">
                  <Button
                    type="button"
                    variant="secondary"
                    size="xs"
                    loading={restartingContainer}
                    disabled={containerLive.isBusy}
                    leadingIcon={<RotateCw size={12} aria-hidden="true" />}
                    onClick={() => {
                      void handleRestartContainer()
                    }}
                  >
                    {m.sidebar_updateChip_restart()}
                  </Button>
                  <Button
                    type="button"
                    variant="ghost"
                    size="xs"
                    disabled={containerLive.isBusy}
                    onClick={() => {
                      void stopContainer.mutateAsync({ botId, teamId }).catch((err) => {
                        toastApiError(err)
                      })
                    }}
                  >
                    {m.bots_container_actions_stop()}
                  </Button>
                </div>
              ) : undefined
            }
          />
        )}

        {showReminders && (
          <SettingsSection
            title={m.bots_overview_remindersTitle()}
            target="reminders"
            copyLinkLabel={m.v15_workspace_copyLink()}
            copiedLabel={m.v15_workspace_copied()}
          >
            <SettingsRow
              first
              stack="sm"
              label={m.bots_overview_reminderModelTitle()}
              description={m.bots_overview_reminderModelHint()}
            >
              {(targetOrchestrator || onNavigateSettings) && (
                <Button
                  type="button"
                  variant="secondary"
                  size="sm"
                  className="w-full shrink-0 @[420px]/settings-card:w-auto max-md:h-10"
                  onClick={() => {
                    if (targetOrchestrator) {
                      targetOrchestrator.invokeTarget({ target: 'bot.model.chat-model' })
                      return
                    }
                    onNavigateSettings?.('model')
                  }}
                >
                  {m.bots_overview_reminderAction()}
                </Button>
              )}
            </SettingsRow>
          </SettingsSection>
        )}

        {(isContainerBot || mobileTools.length > 0) && (
          <SettingsSection
            title={m.v15_workspace_computer()}
            target="overview-container"
            copyLinkLabel={m.v15_workspace_copyLink()}
            copiedLabel={m.v15_workspace_copied()}
          >
            {isContainerBot && (
              <SettingsRow
                summary
                label={canManageBot ? m.bots_desktop_desktop() : m.bots_overview_runtimeTitle()}
                description={containerStatusText}
                leading={isMobile && <Monitor size={17} strokeWidth={1.7} className="text-ink-2" aria-hidden />}
                onClick={canStart ? undefined : onOpenDesktop}
              >
                {canStart ? (
                  <Button
                    size="xs"
                    variant="secondary"
                    disabled={containerLive.isBusy}
                    loading={startContainer.isPending}
                    leadingIcon={<Play size={12} aria-hidden />}
                    onClick={() => {
                      void startContainer.mutateAsync({ botId, teamId }).then(() => {
                        void containerQuery.refetch()
                        void metricsQuery.refetch()
                      }).catch(toastApiError)
                    }}
                  >
                    {m.bots_container_actions_start()}
                  </Button>
                ) : canManageBot && desktopPreview?.(containerQuery.isLoading ? undefined : containerLive.isRunning)}
              </SettingsRow>
            )}
            {ComputerResourcesRow && isContainerBot && canManageBot && (
              <ComputerResourcesRow
                target="computer-resources"
                botId={botId}
                teamId={teamId}
                limits={metricsQuery.data?.resource_limits ?? null}
                disabled={containerLive.isBusy || metricsQuery.isPending}
                onRequiresRecreate={onNavigateSettings ? () => onNavigateSettings('container') : undefined}
              />
            )}
            {mobileTools.map(({ label, Icon, open }) => (
              <SettingsRow
                key={label}
                leading={<Icon size={17} strokeWidth={1.7} className="text-ink-2" aria-hidden />}
                label={label}
                onClick={() => open()}
              >
                <ChevronRight size={15} strokeWidth={1.65} className="text-ink-3" aria-hidden />
              </SettingsRow>
            ))}
          </SettingsSection>
        )}

        {canManageBot && (showDefaultModel || canConnectChannel || channels.length > 0) && (
          <SettingsSection title={showDefaultModel ? m.bots_overview_configTitle() : m.bots_tabs_channels()}>
            {showDefaultModel && (
              <SettingsRow
                onClick={onNavigateSettings ? () => onNavigateSettings('model') : undefined}
              >
                <span className="shrink-0">{m.bots_settings_defaultModel()}</span>
                <span className="flex min-w-0 items-center gap-2 text-[13px] text-ink-2">
                  <span className="truncate">
                    {defaultModel?.name || defaultModel?.model_id ||
                      (modelsQuery.isSuccess ? m.common_unavailableOption() : '—')}
                  </span>
                  <ChevronRight size={15} strokeWidth={1.65} className="shrink-0 text-ink-3" aria-hidden />
                </span>
              </SettingsRow>
            )}
            {canConnectChannel && (
              <SettingsRow
                label={m.bots_tabs_channels()}
                onClick={() => onNavigateSettings?.('channels')}
              >
                <span className="flex items-center gap-2 text-[13px] text-ink-2">
                  {m.v15_workspace_connectChannel()}
                  <ChevronRight size={15} strokeWidth={1.65} className="text-ink-3" aria-hidden />
                </span>
              </SettingsRow>
            )}
            {channels.map((channel, index) => {
              const platform = String(channel.channel_type ?? '')
              const platformLabel = formatChannelPlatformLabel(platform, m)
              const identity = channel.external_identity?.trim()
              const title = identity ? `${platformLabel}: ${identity}` : platformLabel
              const sessionId = readOptionalChannelSessionId(channel)
              return (
                <SettingsRow
                  key={channel.id ?? `${platform}-${index}`}
                  onClick={() => {
                    if (sessionId && onOpenChannelSession) {
                      onOpenChannelSession(platform, sessionId, title)
                    } else {
                      onNavigateSettings?.('channels')
                    }
                  }}
                >
                  <ChannelIcon channel={platform} size="1.1em" />
                  <RowLabel text={title} truncate />
                  <StatusDot status={channel.disabled ? 'neutral' : 'ok'} size="xs" />
                  <span className="sr-only">{channel.disabled ? m.common_disabled() : m.mcp_statusConnected()}</span>
                  <ChevronRight size={15} strokeWidth={1.65} className="text-ink-3" aria-hidden />
                </SettingsRow>
              )
            })}
          </SettingsSection>
        )}

        {canManageBot && (
          <SettingsSection title={m.sidebar_usage()} target="usage">
            <ExpandableSettingsRow
              open={usageOpen}
              onOpenChange={setUsageOpen}
              label={m.usage_last30Days()}
              trailing={
                <span className="text-[13px] text-ink-2 tabular-nums">
                  {tokenUsageQuery.isLoading || tokenUsageQuery.isError
                    ? '—'
                    : `${formatCompactCount(totalTokens)} ${m.usage_tokens()}`}
                </span>
              }
            >
              {tokenUsageQuery.isError ? (
                <p className="text-[13px] text-ink-3">{m.common_loadFailed()}</p>
              ) : tokenUsageQuery.isLoading ? (
                <Skeleton className="h-36 w-full rounded-xl" />
              ) : hasUsage ? (
                <div className="space-y-2">
                  <OverviewMetrics items={usageStats} />
                  <DataChart
                    type="bar"
                    stacked
                    categories={usageDays}
                    series={dailyUsageSeries}
                    height={isMobile ? 190 : 176}
                    xAxisLabelFormatter={formatShortDay}
                    valueFormatter={formatCompactCount}
                  />
                </div>
              ) : (
                <p className="text-[13px] text-ink-2">{m.bots_overview_usageNone()}</p>
              )}
            </ExpandableSettingsRow>
          </SettingsSection>
        )}
      </div>

      <BotChecksPanel botId={botId} teamId={teamId} open={checksOpen} onOpenChange={setChecksOpen} />
    </TargetScope>
  )
}
