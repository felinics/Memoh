import { useState, type FormEvent } from 'react'
import { ChevronRight, Trash2 } from 'lucide-react'
import { toast } from 'sonner'
import {
  Button,
  ConfirmPopover,
  Dialog,
  DialogBody,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  FieldStack,
  FormStack,
  Input,
  NumberField,
  Select,
  SettingsRow,
  SettingsSection,
  Switch,
  Textarea,
  TimeInput,
  cn,
  type SelectOption,
} from '@memohai/ui'
import {
  useBotChannelsQuery,
  useBotQuery,
  useBotSettingsQuery,
  useChannelsCatalogQuery,
  useCreateBotScheduleMutation,
  useDeleteBotScheduleMutation,
  useModelsQuery,
  useUpdateBotScheduleMutation,
} from '@/data'
import { useLocale, useMessages, type Messages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'
import { formatDateTimeShort } from '@/shared/format'
import { ChannelIcon } from '@/shared/icons'
import { useTargetOrchestrator } from '@/shared/targets'
import {
  REASONING_EFFORT_DISABLE,
  reconcileStoredEffort,
  selectableEfforts,
} from '@/shared/model-select'
import { formatChannelPlatformLabel } from '../labels'
import type { BotSettingsSectionId } from '../types'
import {
  WEEKDAY_KEYS,
  defaultScheduleFormState,
  describeCron,
  fromCron,
  isValidCron,
  nextRuns,
  toCron,
  type ScheduleFormState,
  type ScheduleMode,
} from './cron-pattern'
import { ScheduleExecutionFields } from './ScheduleExecutionFields'
import {
  buildExecutionRequestBlock,
  defaultExecutionForm,
  hydrateExecutionForm,
  isAgentRuntimeType,
  resolveCronLocale,
  resolveSystemTimezone,
  scheduleDeleteConfirmMessage,
  scheduleLimitReached,
  type ScheduleExecutionForm,
  type ScheduleRecordLike,
} from './schedule-runtime'

type EditorScheduleMode = 'minutes' | 'hourly' | 'daily' | 'weekly' | 'monthly' | 'advanced'
type NotifyPolicy = 'important' | 'every_run'

const EDITOR_MODES: readonly EditorScheduleMode[] = [
  'minutes',
  'hourly',
  'daily',
  'weekly',
  'monthly',
  'advanced',
]

function weekdayLabel(key: (typeof WEEKDAY_KEYS)[number], m: Messages): string {
  switch (key) {
    case 'sun':
      return m.bots_schedule_weekday_sun()
    case 'mon':
      return m.bots_schedule_weekday_mon()
    case 'tue':
      return m.bots_schedule_weekday_tue()
    case 'wed':
      return m.bots_schedule_weekday_wed()
    case 'thu':
      return m.bots_schedule_weekday_thu()
    case 'fri':
      return m.bots_schedule_weekday_fri()
    case 'sat':
      return m.bots_schedule_weekday_sat()
  }
}

function editorModeLabel(mode: EditorScheduleMode, m: Messages): string {
  switch (mode) {
    case 'minutes':
      return m.bots_schedule_mode_minutes()
    case 'hourly':
      return m.bots_schedule_mode_hourly()
    case 'daily':
      return m.bots_schedule_mode_daily()
    case 'weekly':
      return m.bots_schedule_mode_weekly()
    case 'monthly':
      return m.bots_schedule_mode_monthly()
    case 'advanced':
      return m.bots_schedule_mode_advanced()
  }
}

function hydratePatternForEditor(pattern: string | undefined): ScheduleFormState {
  const parsed = fromCron(pattern ?? '')
  const hasUnsupportedMultiValue =
    parsed.mode === 'yearly'
    || (parsed.mode === 'daily' && parsed.hours.length > 1)
    || (parsed.mode === 'weekly' && parsed.hours.length > 1)
    || (parsed.mode === 'monthly' && (parsed.monthDays.length > 1 || parsed.hours.length > 1))
  if (hasUnsupportedMultiValue) {
    return {
      ...defaultScheduleFormState(),
      mode: 'advanced',
      advancedPattern: (pattern ?? '').trim(),
    }
  }
  return parsed
}

export interface ScheduleEditorDialogProps {
  readonly botId: string
  readonly teamId?: string
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly mode: 'create' | 'edit'
  readonly schedule?: ScheduleRecordLike | null
  readonly onNavigateSettings?: (section: BotSettingsSectionId) => void
}

export function ScheduleEditorDialog({
  botId,
  teamId,
  open,
  onOpenChange,
  mode,
  schedule,
  onNavigateSettings,
}: ScheduleEditorDialogProps) {
  const m = useMessages()
  const { locale } = useLocale()
  const targetOrchestrator = useTargetOrchestrator()
  const botQuery = useBotQuery(botId, { enabled: open, teamId })
  const settingsQuery = useBotSettingsQuery(botId, undefined, { enabled: open, teamId })
  const modelsQuery = useModelsQuery({ enabled: open, teamId })
  const catalogQuery = useChannelsCatalogQuery({ enabled: open, teamId })
  const botChannelsQuery = useBotChannelsQuery(botId, { enabled: open, teamId })

  const createSchedule = useCreateBotScheduleMutation()
  const updateSchedule = useUpdateBotScheduleMutation()
  const deleteSchedule = useDeleteBotScheduleMutation()

  const [name, setName] = useState('')
  const [description, setDescription] = useState('')
  const [command, setCommand] = useState('')
  const [enabled, setEnabled] = useState(true)
  const [maxRunMinutes, setMaxRunMinutes] = useState<number | null>(60)
  const [limitInput, setLimitInput] = useState('')
  const [notifyPolicy, setNotifyPolicy] = useState<NotifyPolicy>('important')
  const [contactViaChannels, setContactViaChannels] = useState(true)
  const [patternState, setPatternState] = useState<ScheduleFormState>(defaultScheduleFormState)
  const [execution, setExecution] = useState<ScheduleExecutionForm>(defaultExecutionForm)
  const [submitted, setSubmitted] = useState(false)
  const [submitError, setSubmitError] = useState<unknown>(null)

  const storedSeconds = mode === 'edit' ? schedule?.max_run_seconds : undefined
  const storedMinutes = Math.round((storedSeconds || 3600) / 60)
  const initialMinutes = Number.isFinite(storedMinutes) && storedMinutes >= 5 ? storedMinutes : 60
  const sessionKey = open ? `${mode}:${schedule?.id ?? 'new'}:${botId}` : 'closed'
  const [prevSessionKey, setPrevSessionKey] = useState<string>('closed')

  if (sessionKey !== prevSessionKey) {
    setPrevSessionKey(sessionKey)
    if (open) {
      if (mode === 'edit' && schedule) {
        const rawMaxCalls = schedule.max_calls
        setName(schedule.name ?? '')
        setDescription(schedule.description ?? '')
        setCommand(schedule.command ?? '')
        setEnabled(schedule.enabled !== false && !scheduleLimitReached(rawMaxCalls, schedule.current_calls))
        setMaxRunMinutes(initialMinutes)
        setLimitInput(rawMaxCalls == null ? '' : String(rawMaxCalls))
        setNotifyPolicy(schedule.notify_policy === 'every_run' ? 'every_run' : 'important')
        setContactViaChannels(schedule.contact_via_channels ?? true)
        setPatternState(hydratePatternForEditor(schedule.pattern))
        setExecution(hydrateExecutionForm(schedule))
      } else {
        setName('')
        setDescription('')
        setCommand('')
        setEnabled(true)
        setMaxRunMinutes(60)
        setLimitInput('')
        setNotifyPolicy('important')
        setContactViaChannels(true)
        setPatternState(defaultScheduleFormState())
        setExecution(defaultExecutionForm())
      }
      setSubmitted(false)
      setSubmitError(null)
    }
  }

  const effectiveTimezone =
    settingsQuery.data?.effective_timezone?.trim()
    || botQuery.data?.timezone?.trim()
    || resolveSystemTimezone()

  const cronLocale = resolveCronLocale(locale)

  let manualCron = ''
  try {
    manualCron = toCron(patternState)
  } catch {
    manualCron = ''
  }

  // Only an explicitly empty limit means unlimited. Stripping non-digits
  // would silently turn a decimal or a negative number into a different task.
  const maxCalls = limitInput === '' ? null : Number(limitInput)
  const limitValid = maxCalls === null || (/^\d+$/.test(limitInput) && maxCalls >= 1 && maxCalls <= 2147483647)
  const atLimit = limitValid && scheduleLimitReached(maxCalls, mode === 'edit' ? schedule?.current_calls : 0)
  const limitError = !limitValid
    ? m.bots_schedule_form_invalidMaxCalls()
    : enabled && atLimit ? m.bots_schedule_limitReached() : ''

  // The service also accepts intervals and explicit zones. Preserve those
  // stored schedules on unrelated edits without inventing a local preview.
  const keepServerPattern = mode === 'edit' && manualCron === schedule?.pattern?.trim()
    && /^(?:@every\s|(?:CRON_)?TZ=)/.test(manualCron)
  const patternValid = keepServerPattern || isValidCron(manualCron)
  const cronDescription = patternValid ? describeCron(manualCron, cronLocale) : undefined
  const nextTriggerDate = enabled && !limitError && patternValid
    ? nextRuns(manualCron, effectiveTimezone, 1)[0]
    : undefined
  const nextRunText = nextTriggerDate
    ? m.bots_schedule_nextRun({
        time: formatDateTimeShort(nextTriggerDate, {
          showSeconds: nextTriggerDate.getUTCSeconds() !== 0,
          locale,
          timeZone: effectiveTimezone,
        }),
      })
    : ''

  const schedulePreviewText = cronDescription
    ? effectiveTimezone
      ? `${cronDescription} (${effectiveTimezone})`
      : cronDescription
    : ''

  // Validate maxRunMinutes: integer in [5, 1440].
  const durationValid =
    maxRunMinutes !== null
    && Number.isInteger(maxRunMinutes)
    && maxRunMinutes >= 5
    && maxRunMinutes <= 1440
  const durationError =
    submitted && !durationValid ? m.bots_schedule_form_invalidMaxRunMinutes() : ''

  const chatModels = (modelsQuery.data ?? []).filter(
    (item) => item.type === 'chat' && item.enable !== false,
  )
  const firstChatModelId = chatModels[0]?.id ?? ''
  const botDefaultModelId =
    settingsQuery.data !== undefined ? (settingsQuery.data.chat_model_id?.trim() ?? '') : undefined
  const modelRequired =
    execution.runTarget === 'new_session'
    && botDefaultModelId !== undefined
    && botDefaultModelId === ''
    && !isAgentRuntimeType(execution.runtimeType)
  const effectiveModelId = execution.modelId || (modelRequired ? firstChatModelId : '')
  const modelSatisfied = !modelRequired || Boolean(effectiveModelId)

  // Configured channels list for Notifications row
  const catalogItems = catalogQuery.data ?? []
  const configuredTypes = new Set(
    (botChannelsQuery.data?.items ?? [])
      .map((item) => item.channel_type?.trim() ?? '')
      .filter(Boolean),
  )
  const configuredPlatforms = catalogItems
    .filter((meta) => !meta.configless && Boolean(meta.type) && configuredTypes.has(meta.type!))
    .map((meta) => ({
      type: meta.type!,
      name: formatChannelPlatformLabel(meta.type, m) || meta.display_name || meta.type!,
    }))
  const platformsLoaded = botChannelsQuery.data !== undefined && catalogQuery.data !== undefined

  const modeOptions: SelectOption<EditorScheduleMode>[] = EDITOR_MODES.map((value) => ({
    value,
    label: editorModeLabel(value, m),
  }))

  const notifyOptions: SelectOption<NotifyPolicy>[] = [
    { value: 'important', label: m.bots_schedule_notify_important() },
    { value: 'every_run', label: m.bots_schedule_notify_everyRun() },
  ]

  const isSaving = createSchedule.isPending || updateSchedule.isPending

  // Sending execution replaces the complete block. Keep the server's exact
  // duration, runtime and model when only the label or timing changed.
  const keepExecution = mode === 'edit' && schedule && maxRunMinutes === initialMinutes
    && Object.entries(hydrateExecutionForm(schedule)).every(
      ([key, value]) => execution[key as keyof ScheduleExecutionForm] === value,
    )
  const executionValid = keepExecution || (
    (execution.runTarget !== 'existing_session' || Boolean(execution.targetSessionId)) && modelSatisfied
  )

  const canSubmit =
    !isSaving
    && Boolean(name.trim())
    && Boolean(command.trim())
    && patternValid
    && durationValid
    && !limitError
    && executionValid

  function patchPattern(patch: Partial<ScheduleFormState>) {
    setPatternState((prev) => ({ ...prev, ...patch }))
  }

  function handleModeChange(next: EditorScheduleMode) {
    setPatternState((prev) => {
      const patch: Partial<ScheduleFormState> = { mode: next as ScheduleMode }
      if (next === 'weekly' || next === 'monthly' || next === 'hourly') {
        patch.hours = [prev.hours[0] ?? 9]
      }
      if (next === 'advanced' && !prev.advancedPattern.trim()) {
        try {
          patch.advancedPattern = toCron(prev)
        } catch {
          patch.advancedPattern = ''
        }
      }
      return { ...prev, ...patch }
    })
  }

  function toggleWeekday(day: number) {
    setPatternState((prev) => {
      const nextSet = new Set(prev.weekdays)
      if (nextSet.has(day)) nextSet.delete(day)
      else nextSet.add(day)
      const next = Array.from(nextSet).sort((a, b) => a - b)
      return { ...prev, weekdays: next.length > 0 ? next : [day] }
    })
  }

  function handlePatchExecution(patch: Partial<ScheduleExecutionForm>) {
    setExecution((prev) => ({ ...prev, ...patch }))
  }

  function handleOpenPlatforms() {
    onOpenChange(false)
    if (targetOrchestrator) {
      targetOrchestrator.invokeTarget({ target: 'bot.channels.list' })
      return
    }
    onNavigateSettings?.('channels')
  }

  async function handleSubmit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault()
    if (isSaving) return
    setSubmitted(true)
    setSubmitError(null)
    if (!canSubmit || maxRunMinutes === null) return

    const base = {
      name: name.trim(),
      description: description.trim(),
      command: command.trim(),
      pattern: manualCron.trim(),
      enabled,
      // Go's NullableInt.UnmarshalJSON expects raw JSON integer or null (not { set, value }).
      max_calls: maxCalls as unknown as undefined,
      notify_policy: notifyPolicy,
      contact_via_channels: contactViaChannels,
    }
    const resolvedModelId = effectiveModelId
    const pickedNativeModel =
      !isAgentRuntimeType(execution.runtimeType) && resolvedModelId
        ? chatModels.find((item) => item.id === resolvedModelId)
        : undefined
    const nativeTiers = selectableEfforts(pickedNativeModel?.reasoning)
    const resolvedReasoningEffort =
      nativeTiers.length > 0
        ? execution.reasoningEffort && nativeTiers.includes(execution.reasoningEffort)
          ? execution.reasoningEffort
          : reconcileStoredEffort(execution.reasoningEffort, pickedNativeModel?.reasoning)
            || REASONING_EFFORT_DISABLE
        : execution.reasoningEffort

    const resolvedExecution: ScheduleExecutionForm = {
      ...execution,
      modelId: resolvedModelId,
      reasoningEffort: resolvedReasoningEffort,
    }
    const executionBlock = buildExecutionRequestBlock(resolvedExecution, maxRunMinutes)
    if (maxRunMinutes === initialMinutes && storedSeconds && storedSeconds >= 300 && storedSeconds <= 86400) {
      executionBlock.max_run_seconds = storedSeconds
    }

    try {
      if (mode === 'create') {
        // Create carries execution fields flat at top level.
        await createSchedule.mutateAsync({
          botId,
          teamId,
          body: { ...base, ...executionBlock },
        })
      } else {
        const id = schedule?.id
        if (!id) throw new Error('schedule id missing')
        await updateSchedule.mutateAsync({
          botId,
          id,
          teamId,
          body: {
            ...base,
            pattern: keepServerPattern ? undefined : base.pattern,
            execution: keepExecution ? undefined : executionBlock,
          },
        })
      }
      toast.success(m.bots_schedule_saveSuccess())
      onOpenChange(false)
    } catch (error) {
      setSubmitError(error)
    }
  }

  async function handleDelete() {
    const id = schedule?.id
    if (!id) return
    try {
      await deleteSchedule.mutateAsync({ botId, id, teamId })
      toast.success(m.bots_schedule_deleteSuccess())
      onOpenChange(false)
    } catch (error) {
      toastApiError(error, m.bots_schedule_deleteFailed())
    }
  }

  const submitErrorText = submitError
    ? formatLocalizedApiError(submitError, m.bots_schedule_saveFailed(), { m }).message
    : ''

  const activeEditorMode: EditorScheduleMode = EDITOR_MODES.includes(
    patternState.mode as EditorScheduleMode,
  )
    ? (patternState.mode as EditorScheduleMode)
    : 'advanced'

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent size="lg" showClose>
        <DialogHeader>
          <DialogTitle>
            {mode === 'create' ? m.bots_schedule_create() : m.bots_schedule_edit()}
          </DialogTitle>
        </DialogHeader>

        <form id="schedule-editor-form" noValidate onSubmit={(event) => void handleSubmit(event)} className="flex min-h-0 flex-1 flex-col">
          <DialogBody>
            <FormStack>
              <FieldStack label={m.bots_schedule_form_name()} htmlFor="sched-name">
                <Input
                  id="sched-name"
                  value={name}
                  onValueChange={setName}
                  invalid={submitted && !name.trim()}
                  placeholder={m.bots_schedule_form_namePlaceholder()}
                />
              </FieldStack>

              <FieldStack
                htmlFor="sched-desc"
                label={
                  <>
                    {m.bots_schedule_form_description()}
                    <span className="ml-1 font-normal text-ink-2">({m.common_optional()})</span>
                  </>
                }
              >
                <Input
                  id="sched-desc"
                  value={description}
                  onValueChange={setDescription}
                  placeholder={m.bots_schedule_form_descriptionPlaceholder()}
                />
              </FieldStack>

              <FieldStack label={m.bots_schedule_form_pattern()}>
                <div className="flex flex-col gap-2">
                  <div className="flex flex-wrap items-center gap-2">
                    <Select<EditorScheduleMode>
                      variant="field"
                      label={m.bots_schedule_form_pattern()}
                      value={activeEditorMode}
                      options={modeOptions}
                      onValueChange={handleModeChange}
                      width="w-48"
                      className="min-w-36 flex-1"
                    />

                    {activeEditorMode === 'minutes' && (
                      <div className="flex items-center gap-2 max-sm:w-full">
                        <NumberField
                          min={1}
                          max={59}
                          placeholder="1"
                          value={patternState.intervalMinutes}
                          onValueChange={(value) =>
                            patchPattern({ intervalMinutes: value ?? 1 })
                          }
                          aria-label={m.bots_schedule_picker_minutes()}
                          className="w-28 max-sm:flex-1"
                        />
                        <span className="text-[13px] text-ink-3">
                          {m.bots_schedule_picker_minutes()}
                        </span>
                      </div>
                    )}

                    {activeEditorMode === 'hourly' && (
                      <div className="flex items-center gap-2 max-sm:w-full">
                        {locale === 'en' && (
                          <span className="text-[13px] text-ink-3">
                            {m.bots_schedule_picker_atMinute()}
                          </span>
                        )}
                        <NumberField
                          min={0}
                          max={59}
                          placeholder="0"
                          value={patternState.minute}
                          onValueChange={(value) => patchPattern({ minute: value ?? 0 })}
                          aria-label={m.bots_schedule_picker_minute()}
                          className="w-28 max-sm:flex-1"
                        />
                        {locale !== 'en' && (
                          <span className="text-[13px] text-ink-3">
                            {m.bots_schedule_picker_minute()}
                          </span>
                        )}
                      </div>
                    )}

                    {(activeEditorMode === 'daily' || activeEditorMode === 'weekly') && (
                      <TimeInput
                        hour={patternState.hours[0] ?? 9}
                        minute={patternState.minute}
                        onHourChange={(hour) => patchPattern({ hours: [hour] })}
                        onMinuteChange={(minute) => patchPattern({ minute })}
                        aria-label={m.bots_schedule_form_pattern()}
                      />
                    )}

                    {activeEditorMode === 'monthly' && (
                      <div className="flex flex-wrap items-center gap-2 max-sm:w-full">
                        {locale === 'en' && (
                          <span className="text-[13px] text-ink-3">
                            {m.bots_schedule_picker_day()}
                          </span>
                        )}
                        <NumberField
                          min={1}
                          max={31}
                          placeholder="1"
                          value={patternState.monthDays[0] ?? 1}
                          onValueChange={(value) => patchPattern({ monthDays: [value ?? 1] })}
                          aria-label={locale === 'en' ? m.bots_schedule_picker_day() : m.bots_schedule_picker_dayUnit()}
                          className="w-28 max-sm:flex-1"
                        />
                        {locale !== 'en' && (
                          <span className="text-[13px] text-ink-3">
                            {m.bots_schedule_picker_dayUnit()}
                          </span>
                        )}
                        <TimeInput
                          hour={patternState.hours[0] ?? 9}
                          minute={patternState.minute}
                          onHourChange={(hour) => patchPattern({ hours: [hour] })}
                          onMinuteChange={(minute) => patchPattern({ minute })}
                          aria-label={m.bots_schedule_form_pattern()}
                        />
                      </div>
                    )}
                  </div>

                  {activeEditorMode === 'weekly' && (
                    <div className="grid w-full grid-cols-7 gap-1">
                      {WEEKDAY_KEYS.map((key, idx) => {
                        const selected = patternState.weekdays.includes(idx)
                        return (
                          <Button
                            key={key}
                            type="button"
                            variant={selected ? 'primary' : 'secondary'}
                            shape="rounded"
                            size="sm"
                            aria-pressed={selected}
                            onClick={() => toggleWeekday(idx)}
                            className="min-w-0 px-0"
                          >
                            {weekdayLabel(key, m)}
                          </Button>
                        )
                      })}
                    </div>
                  )}

                  {activeEditorMode === 'advanced' && (
                    <div className="w-full space-y-1.5">
                      <Input
                        aria-label={m.bots_schedule_form_pattern()}
                        value={patternState.advancedPattern}
                        onValueChange={(value) => patchPattern({ advancedPattern: value })}
                        invalid={
                          (submitted && !patternValid)
                          || (Boolean(patternState.advancedPattern.trim()) && !patternValid)
                        }
                        inputClassName="font-mono"
                        placeholder="0 9 * * *"
                        spellCheck={false}
                      />
                      {patternState.advancedPattern.trim() && !patternValid && (
                        <p className="text-[12px] text-danger">
                          {m.bots_schedule_form_invalidPattern()}
                        </p>
                      )}
                    </div>
                  )}

                  {schedulePreviewText && (
                    <div className="space-y-0.5 text-[12.5px] text-ink-2">
                      <p>{schedulePreviewText}</p>
                      {nextRunText && <p className="tabular-nums">{nextRunText}</p>}
                    </div>
                  )}
                </div>
              </FieldStack>

              <FieldStack label={m.bots_schedule_form_command()} htmlFor="sched-command">
                <Textarea
                  id="sched-command"
                  value={command}
                  onChange={(event) => setCommand(event.target.value)}
                  invalid={submitted && !command.trim()}
                  placeholder={m.bots_schedule_form_commandPlaceholder()}
                  rows={4}
                  className="resize-y"
                />
              </FieldStack>

              <label className="flex items-center justify-between gap-3 text-[13px] font-medium">
                {m.bots_schedule_form_enabled()}
                <Switch
                  checked={enabled}
                  disabled={!enabled && (!limitValid || atLimit)}
                  onCheckedChange={setEnabled}
                  aria-label={m.bots_schedule_form_enabled()}
                />
              </label>

              {/* Notifications */}
              <SettingsSection title={m.bots_schedule_notify_title()}>
                <SettingsRow
                  first
                  label={m.bots_schedule_notify_inApp()}
                  description={
                    notifyPolicy === 'every_run'
                      ? m.bots_schedule_notify_everyRunHelp()
                      : m.bots_schedule_notify_importantHelp()
                  }
                  stack="sm"
                >
                  <div className="w-full sm:w-56">
                    <Select<NotifyPolicy>
                      variant="field"
                      label={m.bots_schedule_notify_inApp()}
                      value={notifyPolicy}
                      options={notifyOptions}
                      onValueChange={setNotifyPolicy}
                      width="w-[220px]"
                    />
                  </div>
                </SettingsRow>

                <SettingsRow
                  stack="sm"
                  label={m.bots_schedule_notify_contact()}
                  description={
                    <span className="flex flex-wrap items-center gap-x-3 gap-y-1">
                      {configuredPlatforms.map((platform) => (
                        <span
                          key={platform.type}
                          className="inline-flex items-center gap-1.5 text-ink-2"
                        >
                          <ChannelIcon channel={platform.type} size="0.875rem" />
                          <span>{platform.name}</span>
                        </span>
                      ))}
                      {platformsLoaded && configuredPlatforms.length === 0 && (
                        <span>{m.bots_schedule_notify_noPlatforms()}</span>
                      )}
                      {(targetOrchestrator || onNavigateSettings) && (
                        <button
                          type="button"
                          onClick={handleOpenPlatforms}
                          className="inline-flex items-center gap-0.5 font-medium text-ink-2 underline-offset-2 outline-none hover:text-ink hover:underline focus-visible:underline"
                        >
                          <span>{m.bots_schedule_notify_configurePlatforms()}</span>
                          <ChevronRight size={13} strokeWidth={1.75} aria-hidden="true" />
                        </button>
                      )}
                    </span>
                  }
                >
                  <Switch
                    checked={contactViaChannels}
                    onCheckedChange={setContactViaChannels}
                    aria-label={m.bots_schedule_notify_contact()}
                  />
                </SettingsRow>
              </SettingsSection>

              {/* Execution Settings */}
              <SettingsSection title={m.bots_steps_settings()}>
                <ScheduleExecutionFields
                  botId={botId}
                  teamId={teamId}
                  form={execution}
                  submitted={submitted}
                  onPatch={handlePatchExecution}
                  onBeforeNavigate={() => onOpenChange(false)}
                />

                <SettingsRow
                  label={m.bots_schedule_form_maxRunMinutes()}
                  description={m.bots_schedule_form_maxRunMinutesHelp()}
                  stack="sm"
                  align="start"
                >
                  <div className="w-full space-y-1 sm:w-56">
                    <NumberField
                      id="sched-max-run-minutes"
                      min={5}
                      max={1440}
                      placeholder="60"
                      value={maxRunMinutes}
                      onValueChange={setMaxRunMinutes}
                      invalid={Boolean(durationError)}
                      aria-label={m.bots_schedule_form_maxRunMinutes()}
                    />
                    {durationError && (
                      <p className="text-[12px] text-danger">{durationError}</p>
                    )}
                  </div>
                </SettingsRow>

                <SettingsRow label={m.bots_schedule_form_maxCalls()} stack="sm">
                  <div className="w-full sm:w-56">
                    <Input
                      id="sched-max-calls"
                      aria-label={m.bots_schedule_form_maxCalls()}
                      type="text"
                      inputMode="numeric"
                      value={limitInput}
                      onValueChange={setLimitInput}
                      invalid={Boolean(limitError)}
                      placeholder={m.bots_schedule_unlimited()}
                    />
                    {(limitError || atLimit) && (
                      <p className={cn('mt-1 text-[12px]', limitError ? 'text-danger' : 'text-ink-3')}>
                        {limitError || m.bots_schedule_limitReached()}
                      </p>
                    )}
                  </div>
                </SettingsRow>
              </SettingsSection>

              {submitErrorText && (
                <div className="space-y-1 px-1">
                  <p className="text-[12.5px] text-danger">{submitErrorText}</p>
                  <ErrorCorrelation error={submitError} compact />
                </div>
              )}
            </FormStack>
          </DialogBody>

          <DialogFooter>
            {mode === 'edit' && schedule?.id ? (
              <ConfirmPopover
                destructive
                title={m.bots_schedule_deleteTitle()}
                description={scheduleDeleteConfirmMessage(schedule, m)}
                confirmLabel={m.bots_schedule_delete()}
                cancelLabel={m.common_cancel()}
                loading={deleteSchedule.isPending}
                onConfirm={handleDelete}
                side="top"
                align="start"
              >
                <Button
                  type="button"
                  variant="ghost"
                  size="sm"
                  className="mr-auto text-danger hover:bg-danger/10 hover:text-danger"
                  leadingIcon={<Trash2 size={14} strokeWidth={1.75} aria-hidden="true" />}
                >
                  {m.common_delete()}
                </Button>
              </ConfirmPopover>
            ) : null}

            <Button
              type="button"
              variant="ghost"
              size="sm"
              onClick={() => onOpenChange(false)}
            >
              {m.common_cancel()}
            </Button>
            <Button
              type="submit"
              variant="primary"
              size="sm"
              loading={isSaving}
              disabled={isSaving}
            >
              {mode === 'create' ? m.common_create() : m.common_confirm()}
            </Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  )
}
