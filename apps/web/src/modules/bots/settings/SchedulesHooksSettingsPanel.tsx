import { useState } from 'react'
import { History, Pencil, Plus, Trash2 } from 'lucide-react'
import { toast } from 'sonner'
import {
  Badge,
  Button,
  CalloutBanner,
  ConfirmPopover,
  IconButton,
  InlineLoadingRow,
  RowLabel,
  SettingsRow,
  SettingsSection,
  Skeleton,
  Switch,
  TargetScope,
} from '@memohai/ui'
import {
  useBotHooksEventsQuery,
  useBotQuery,
  useBotSchedulesQuery,
  useBotSettingsQuery,
  useDeleteBotScheduleMutation,
  useUpdateBotScheduleMutation,
} from '@/data'
import { useLocale, useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'
import { formatDateTimeShort } from '@/shared/format'
import type { BotSettingsSectionId, BotWorkspaceBackend } from './types'
import { describeCron, nextRuns } from './schedules/cron-pattern'
import {
  emptyHooksConfig,
  formatHooksJson,
  parseHooksConfig,
} from './schedules/hooks-utils'
import { HooksConfigDialog } from './schedules/HooksConfigDialog'
import { useSettingsFile } from './use-settings-file'
import { ScheduleEditorDialog } from './schedules/ScheduleEditorDialog'
import { ScheduleHistoryDialog } from './schedules/ScheduleHistoryDialog'
import {
  resolveCronLocale,
  resolveSystemTimezone,
  scheduleDeleteConfirmMessage,
  scheduleLimitReached,
  type ScheduleRecordLike,
} from './schedules/schedule-runtime'

export interface SchedulesHooksSettingsPanelProps {
  readonly botId: string
  readonly teamId?: string
  readonly workspaceBackend?: BotWorkspaceBackend
  readonly onOpenSession?: (sessionId: string, scheduleId: string) => void
  readonly onNavigateSettings?: (section: BotSettingsSectionId) => void
}

export function SchedulesHooksSettingsPanel({
  botId,
  teamId,
  workspaceBackend = 'container',
  onOpenSession,
  onNavigateSettings,
}: SchedulesHooksSettingsPanelProps) {
  const m = useMessages()
  const { locale } = useLocale()
  const hasContainer = workspaceBackend !== 'remote'

  const botQuery = useBotQuery(botId, { teamId })
  const settingsQuery = useBotSettingsQuery(botId, undefined, { teamId })
  const schedulesQuery = useBotSchedulesQuery(botId, { teamId })
  const hooksEventsQuery = useBotHooksEventsQuery(botId, { enabled: hasContainer, teamId })

  const hooksFile = useSettingsFile(
    botId, teamId, hooksEventsQuery.data?.config_path ?? '', hasContainer && hooksEventsQuery.isSuccess,
  )

  const updateSchedule = useUpdateBotScheduleMutation()
  const deleteSchedule = useDeleteBotScheduleMutation()

  const [editorOpen, setEditorOpen] = useState(false)
  const [editorMode, setEditorMode] = useState<'create' | 'edit'>('create')
  const [editingSchedule, setEditingSchedule] = useState<ScheduleRecordLike | null>(null)
  const [historySchedule, setHistorySchedule] = useState<ScheduleRecordLike | null>(null)
  const [hooksOpen, setHooksOpen] = useState(false)
  const [pendingToggleIds, setPendingToggleIds] = useState<ReadonlySet<string>>(() => new Set())
  const [pendingDeleteIds, setPendingDeleteIds] = useState<ReadonlySet<string>>(() => new Set())

  const effectiveTimezone =
    settingsQuery.data?.effective_timezone?.trim()
    || botQuery.data?.timezone?.trim()
    || resolveSystemTimezone()
  const cronLocale = resolveCronLocale(locale)
  const schedules = schedulesQuery.data?.items ?? []

  function openCreateDialog() {
    setEditorMode('create')
    setEditingSchedule(null)
    setEditorOpen(true)
  }

  function openEditDialog(schedule: ScheduleRecordLike) {
    setEditorMode('edit')
    setEditingSchedule(schedule)
    setEditorOpen(true)
  }

  async function handleToggleSchedule(scheduleId: string, enabled: boolean) {
    if (pendingToggleIds.has(scheduleId)) return
    setPendingToggleIds((prev) => {
      const next = new Set(prev)
      next.add(scheduleId)
      return next
    })
    try {
      await updateSchedule.mutateAsync({
        botId,
        id: scheduleId,
        teamId,
        body: { enabled },
      })
    } catch (error) {
      toastApiError(error, m.bots_schedule_saveFailed())
    } finally {
      setPendingToggleIds((prev) => {
        const next = new Set(prev)
        next.delete(scheduleId)
        return next
      })
    }
  }

  async function handleDeleteSchedule(scheduleId: string) {
    if (pendingDeleteIds.has(scheduleId)) return
    setPendingDeleteIds((prev) => {
      const next = new Set(prev)
      next.add(scheduleId)
      return next
    })
    try {
      await deleteSchedule.mutateAsync({ botId, id: scheduleId, teamId })
      toast.success(m.bots_schedule_deleteSuccess())
    } catch (error) {
      toastApiError(error, m.bots_schedule_deleteFailed())
    } finally {
      setPendingDeleteIds((prev) => {
        const next = new Set(prev)
        next.delete(scheduleId)
        return next
      })
    }
  }

  // Initialization is tied to Edit, never to a background refresh. Only a
  // confirmed missing file may be created, after a second check under lock.
  function changeHooksOpen(open: boolean) {
    setHooksOpen(open)
    if (!open) hooksFile.discard()
    else if (hooksEventsQuery.isSuccess && hooksFile.missing && !hooksFile.dirty) {
      void hooksFile.save(formatHooksJson(emptyHooksConfig()))
        .catch(error => toastApiError(error, m.bots_hooks_loadFailed()))
    }
  }

  const hooksSummary = (() => {
    if (hooksEventsQuery.isPending || hooksFile.loading) return { kind: 'loading' as const }
    const error = hooksEventsQuery.error ?? hooksFile.error
    if (error) {
      return {
        kind: 'error' as const,
        message: formatLocalizedApiError(error, m.bots_hooks_loadFailed(), { m }).message,
      }
    }
    const content = hooksFile.original
    if (content === undefined) return { kind: 'missing' as const }
    const parsed = parseHooksConfig(content)
    if (!parsed.valid) {
      return { kind: 'invalid' as const }
    }
    return { kind: 'ready' as const, enabled: parsed.enabled }
  })()

  return (
    <TargetScope prefix="bot.schedules">
      <div className="space-y-5">
        <SettingsSection
          title={effectiveTimezone}
          target="list"
          copyLinkLabel={m.v15_workspace_copyLink()}
          copiedLabel={m.v15_workspace_copied()}
        >
          {schedules.length > 0 && (
            <SettingsRow
              label={m.bots_schedule_create()}
              leading={<Plus size={16} strokeWidth={1.65} aria-hidden="true" />}
              onClick={openCreateDialog}
            />
          )}
          {schedulesQuery.isLoading && schedules.length === 0 ? (
            <InlineLoadingRow surface="card-row">{m.common_loading()}</InlineLoadingRow>
          ) : schedulesQuery.isError && schedules.length === 0 ? (
            <div className="p-3.5">
              <CalloutBanner
                tone="danger"
                title={m.bots_schedule_loadFailed()}
                description={
                  formatLocalizedApiError(schedulesQuery.error, m.bots_schedule_loadFailed(), { m })
                    .message
                }
                details={<ErrorCorrelation error={schedulesQuery.error} compact />}
                action={
                  <Button
                    variant="secondary"
                    size="xs"
                    onClick={() => {
                      void schedulesQuery.refetch()
                    }}
                  >
                    {m.common_retry()}
                  </Button>
                }
              />
            </div>
          ) : schedules.length === 0 ? (
            <SettingsRow
              first
              stack="sm"
              label={m.bots_schedule_empty()}
              description={m.bots_schedule_emptyDescription()}
            >
              <Button
                variant="secondary"
                size="xs"
                className="w-full @[420px]/settings-card:w-auto max-md:h-10"
                leadingIcon={<Plus size={12.5} strokeWidth={1.75} aria-hidden="true" />}
                onClick={openCreateDialog}
              >
                {m.bots_schedule_create()}
              </Button>
            </SettingsRow>
          ) : (
            schedules.map((schedule, index) => {
              const scheduleId = schedule.id ?? ''
              const scheduleName = schedule.name?.trim() || m.bots_schedule_title()
              const atLimit = scheduleLimitReached(schedule.max_calls, schedule.current_calls)
              const isEnabled = schedule.enabled !== false && !atLimit
              const pattern = schedule.pattern ?? ''
              const frequencyText = describeCron(pattern, cronLocale) || pattern
              const nextTrigger =
                isEnabled && pattern ? nextRuns(pattern, effectiveTimezone, 1)[0] : undefined
              const nextRunLabel = nextTrigger
                ? m.bots_schedule_nextRun({
                    time: formatDateTimeShort(nextTrigger, {
                      showSeconds: nextTrigger.getUTCSeconds() !== 0,
                      locale,
                      timeZone: effectiveTimezone,
                    }),
                  })
                : !isEnabled
                  ? m.bots_schedule_statusDisabled()
                  : ''
              const subParts = [
                schedule.description?.trim() || undefined,
                frequencyText || undefined,
                atLimit ? m.bots_schedule_limitReached() : nextRunLabel || undefined,
              ].filter(Boolean)

              const isToggling = pendingToggleIds.has(scheduleId)
              const isDeleting = pendingDeleteIds.has(scheduleId)

              return (
                <SettingsRow key={scheduleId || index}>
                  <div className="flex w-full flex-wrap items-center gap-x-1.5 gap-y-2 @[420px]/settings-card:flex-nowrap">
                    <RowLabel
                      text={scheduleName}
                      sub={subParts.join(', ')}
                      className="@[420px]/settings-card:mr-2"
                    />

                    <div className="shrink-0 @[420px]/settings-card:order-3 @[420px]/settings-card:px-1">
                      <Switch
                        checked={isEnabled}
                        disabled={!scheduleId || isToggling || atLimit}
                        onCheckedChange={(checked) => {
                          if (scheduleId) void handleToggleSchedule(scheduleId, checked)
                        }}
                        aria-label={scheduleName}
                      />
                    </div>

                    <div className="flex basis-full items-center justify-end gap-1 @[420px]/settings-card:contents">
                      <IconButton
                        label={m.common_edit()}
                        size="xs"
                        quiet
                        className="max-md:size-9 @[420px]/settings-card:order-1"
                        disabled={!scheduleId}
                        onClick={() => openEditDialog(schedule)}
                      >
                        <Pencil size={13} strokeWidth={1.7} aria-hidden="true" />
                      </IconButton>

                      <IconButton
                        label={m.bots_tabs_history()}
                        size="xs"
                        quiet
                        className="max-md:size-9 @[420px]/settings-card:order-2"
                        disabled={!scheduleId}
                        onClick={() => setHistorySchedule(schedule)}
                      >
                        <History size={13} strokeWidth={1.7} aria-hidden="true" />
                      </IconButton>

                      <div className="@[420px]/settings-card:order-4">
                        <ConfirmPopover
                          destructive
                          title={m.bots_schedule_deleteTitle()}
                          description={scheduleDeleteConfirmMessage(schedule, m)}
                          confirmLabel={m.bots_schedule_delete()}
                          cancelLabel={m.common_cancel()}
                          loading={isDeleting}
                          disabled={!scheduleId || isDeleting}
                          onConfirm={async () => {
                            if (scheduleId) await handleDeleteSchedule(scheduleId)
                          }}
                        >
                          <IconButton
                            label={m.common_delete()}
                            size="xs"
                            quiet
                            className="max-md:size-9"
                            disabled={!scheduleId || isDeleting}
                          >
                            <Trash2 size={13} strokeWidth={1.7} aria-hidden="true" />
                          </IconButton>
                        </ConfirmPopover>
                      </div>
                    </div>
                  </div>
                </SettingsRow>
              )
            })
          )}
        </SettingsSection>

        {hasContainer && (
          <SettingsSection
            title={m.bots_tabs_hooks()}
            target="hooks"
            copyLinkLabel={m.v15_workspace_copyLink()}
            copiedLabel={m.v15_workspace_copied()}
          >
            <SettingsRow
              first
              label={
                <span className="flex flex-wrap items-center gap-2">
                  <span>{m.bots_hooks_entryTitle()}</span>
                  {hooksSummary.kind === 'loading' ? (
                    <Skeleton className="h-5 w-14 rounded-full" />
                  ) : hooksSummary.kind === 'ready' ? (
                    <Badge variant={hooksSummary.enabled ? 'ok' : 'neutral'} size="xs">
                      {hooksSummary.enabled ? m.common_active() : m.common_inactive()}
                    </Badge>
                  ) : hooksSummary.kind === 'missing' ? (
                    <Badge variant="neutral" size="xs">
                      {m.bots_hooks_missing()}
                    </Badge>
                  ) : (
                    <Badge variant="danger" size="xs">
                      {hooksSummary.kind === 'invalid'
                        ? m.bots_hooks_invalidDescription()
                        : m.bots_hooks_loadFailed()}
                    </Badge>
                  )}
                </span>
              }
              description={
                hooksSummary.kind === 'error'
                  ? hooksSummary.message
                  : hooksSummary.kind === 'invalid'
                    ? m.bots_hooks_invalidJson()
                    : undefined
              }
            >
              <Button
                variant="secondary"
                size="sm"
                className="max-md:h-10"
                disabled={hooksSummary.kind === 'loading' || hooksFile.saving}
                onClick={() => changeHooksOpen(true)}
              >
                {m.common_edit()}
              </Button>
            </SettingsRow>
          </SettingsSection>
        )}

        <ScheduleEditorDialog
          botId={botId}
          teamId={teamId}
          open={editorOpen}
          onOpenChange={setEditorOpen}
          mode={editorMode}
          schedule={editingSchedule}
          onNavigateSettings={onNavigateSettings}
        />

        <ScheduleHistoryDialog
          botId={botId}
          teamId={teamId}
          schedule={historySchedule}
          onOpenSession={onOpenSession}
          effectiveTimezone={effectiveTimezone}
          open={Boolean(historySchedule)}
          onOpenChange={(nextOpen) => {
            if (!nextOpen) setHistorySchedule(null)
          }}
        />

        {hasContainer && (
          <HooksConfigDialog
            botId={botId}
            teamId={teamId}
            open={hooksOpen}
            eventsQuery={hooksEventsQuery}
            file={hooksFile}
            onOpenChange={changeHooksOpen}
          />
        )}
      </div>
    </TargetScope>
  )
}
