import { useEffect, useRef, useState } from 'react'
import { FileJson, Play, RefreshCw, Save } from 'lucide-react'
import { toast } from 'sonner'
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
  MetricReadout,
  Select,
  SettingsRow,
  SettingsSection,
  Skeleton,
  Textarea,
  type SelectOption,
} from '@memohai/ui'
import { currentWorkspaceSessionKey, type useBotHooksEventsQuery, useCurrentTeamId, useTestBotHookMutation } from '@/data'
import type { useSettingsFile } from '../use-settings-file'
import { useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'
import {
  defaultHooksConfig,
  defaultTestPayload,
  emptyHooksConfig,
  formatHooksJson,
  parseHooksConfig,
} from './hooks-utils'

interface HooksFileProps {
  readonly eventsQuery: ReturnType<typeof useBotHooksEventsQuery>
  readonly file: ReturnType<typeof useSettingsFile>
}

export interface HooksConfigDialogProps extends HooksFileProps {
  readonly botId: string
  readonly teamId?: string
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
}

export function HooksConfigDialog({
  botId,
  teamId,
  open,
  eventsQuery,
  file,
  onOpenChange,
}: HooksConfigDialogProps) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const resolvedTeamId = teamId ?? activeTeamId

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent size="3xl" showClose>
        {open ? (
          <HooksConfigDialogBody
            key={`${resolvedTeamId}:${botId}`}
            botId={botId}
            teamId={teamId}
            eventsQuery={eventsQuery}
            file={file}
          />
        ) : null}
      </DialogContent>
    </Dialog>
  )
}

function HooksConfigDialogBody({
  botId,
  teamId,
  eventsQuery,
  file,
}: HooksFileProps & Pick<HooksConfigDialogProps, 'botId' | 'teamId'>) {
  const m = useMessages()
  const testHook = useTestBotHookMutation()
  const configPath = eventsQuery.data?.config_path

  const [testEvent, setTestEvent] = useState('PreToolUse')
  const [testPayload, setTestPayload] = useState(() =>
    formatHooksJson(defaultTestPayload('PreToolUse')),
  )
  const [testResult, setTestResult] = useState('')

  const pendingTest = useRef<AbortController | null>(null)
  useEffect(() => () => pendingTest.current?.abort(), [file.snapshot.scope, file.snapshot.computerId, configPath])

  const eventItems = (eventsQuery.data?.events ?? []).filter(
    (item): item is typeof item & { name: string } => Boolean(item.name),
  )

  const resolvedTestEvent =
    eventItems.length > 0 && !eventItems.some((item) => item.name === testEvent)
      ? eventItems[0]!.name
      : testEvent

  const configExists = file.original !== undefined || file.dirty
  const activeLoadError = eventsQuery.error ?? file.error
  const initializing = file.saving && !configExists
  const isLoadingConfig = !configExists && (eventsQuery.isPending || file.loading || initializing)
  const loadFailed = !configExists && !isLoadingConfig
  const editorValue = file.value
  const parsed = configExists
    ? parseHooksConfig(editorValue)
    : {
        valid: true,
        config: null,
        enabled: false,
        hooksCount: 0,
        enabledHooksCount: 0,
        actionsCount: 0,
      }

  const parseError = configExists && !parsed.valid ? m.bots_hooks_invalidJson() : ''
  const configEnabled = configExists && parsed.valid && parsed.enabled
  const hasChanges = file.dirty
  const canSave = Boolean(botId) && eventsQuery.isSuccess && !parseError && hasChanges && !file.saving && !testHook.isPending

  const statusDescription = (() => {
    if (parseError) return m.bots_hooks_invalidDescription()
    if (!configExists) return m.bots_hooks_missingDescription()
    if (!configEnabled) return m.bots_hooks_disabledDescription()
    return m.bots_hooks_enabledDescription()
  })()

  const testPayloadError = (() => {
    try {
      const parsedPayload = JSON.parse(testPayload) as unknown
      if (!parsedPayload || typeof parsedPayload !== 'object' || Array.isArray(parsedPayload)) {
        return m.bots_hooks_testPayloadInvalid()
      }
      return ''
    } catch {
      return m.bots_hooks_testPayloadInvalid()
    }
  })()

  const canRunTest =
    Boolean(botId) && Boolean(resolvedTestEvent) && !testPayloadError && !testHook.isPending
    && !file.saving && !activeLoadError && Boolean(file.snapshot.revision)

  const eventOptions: SelectOption<string>[] = eventItems.map((item) => ({
    value: item.name,
    label: item.name,
  }))

  async function handleReload() {
    try {
      if (eventsQuery.isError) await eventsQuery.refetch()
      else if (file.missing && !file.dirty) await file.save(formatHooksJson(emptyHooksConfig()))
      else await file.reload()
    } catch (error) {
      toastApiError(error, m.bots_hooks_loadFailed())
    }
  }

  async function handleSave() {
    if (!canSave) return
    try {
      if (await file.save(formatHooksJson(JSON.parse(editorValue)))) toast.success(m.bots_hooks_saveSuccess())
    } catch (error) {
      toastApiError(error, m.bots_hooks_saveFailed())
    }
  }

  function handleApplyTemplate() {
    if (!configExists) return
    file.change(formatHooksJson(defaultHooksConfig()))
  }

  function handleSelectTestEvent(nextEvent: string) {
    setTestEvent(nextEvent)
    setTestPayload(formatHooksJson(defaultTestPayload(nextEvent)))
  }

  async function handleRunTest() {
    if (!canRunTest || pendingTest.current) return
    const request = new AbortController()
    pendingTest.current = request
    setTestResult('')
    try {
      const body = JSON.parse(testPayload) as Record<string, unknown>
      body.event = resolvedTestEvent
      const result = await testHook.mutateAsync({
        botId,
        teamId,
        body,
        file: file.snapshot,
        signal: request.signal,
      })
      if (request.signal.aborted || currentWorkspaceSessionKey() !== file.snapshot.scope) return
      setTestResult(formatHooksJson(result))
      toast.success(m.bots_hooks_testSuccess())
    } catch (error) {
      if (!request.signal.aborted) toastApiError(error, m.bots_hooks_testFailed())
    } finally {
      pendingTest.current = null
    }
  }

  const loadErrorText = activeLoadError
    ? formatLocalizedApiError(activeLoadError, m.common_loadFailed(), { m }).message
    : m.bots_hooks_missingDescription()

  return (
    <>
      <DialogHeader className="pr-8">
          <div className="flex flex-wrap items-center justify-between gap-2">
            <div className="min-w-0">
              <DialogTitle>{m.bots_hooks_title()}</DialogTitle>
              <DialogDescription className="mt-0.5">{m.bots_hooks_subtitle()}</DialogDescription>
            </div>
            <div className="flex shrink-0 items-center gap-2">
              {hasChanges && (
                <Badge variant="warning" size="sm">
                  {m.common_unsaved()}
                </Badge>
              )}
              <Button
                variant="secondary"
                size="xs"
                disabled={file.fetching || file.saving}
                loading={file.fetching && configExists && !file.saving}
                leadingIcon={<RefreshCw size={12.5} strokeWidth={1.75} aria-hidden="true" />}
                onClick={() => {
                  void handleReload()
                }}
              >
                {m.bots_hooks_reload()}
              </Button>
              <Button
                variant="primary"
                size="xs"
                disabled={!canSave}
                loading={file.saving}
                leadingIcon={<Save size={12.5} strokeWidth={1.75} aria-hidden="true" />}
                onClick={() => {
                  void handleSave()
                }}
              >
                {m.bots_hooks_save()}
              </Button>
            </div>
          </div>
        </DialogHeader>

        <DialogBody divided>
          {loadFailed ? (
            <CalloutBanner
              tone="danger"
              title={m.bots_hooks_loadFailed()}
              description={loadErrorText}
              details={<ErrorCorrelation error={activeLoadError} compact />}
              action={
                <Button
                  variant="secondary"
                  size="sm"
                  loading={file.fetching}
                  onClick={() => {
                    void handleReload()
                  }}
                >
                  {m.common_retry()}
                </Button>
              }
            />
          ) : (
            <div className="space-y-6">
              {/* 4-cell MetricReadout overview */}
              <div className="grid grid-cols-2 gap-2.5 sm:grid-cols-4">
                <MetricReadout
                  bordered
                  label={m.bots_hooks_filePath()}
                  sub={configPath}
                  statusDot={configExists ? 'ok' : 'neutral'}
                  value={isLoadingConfig ? '—' : configExists ? m.bots_hooks_present() : m.bots_hooks_missing()}
                />
                <MetricReadout
                  bordered
                  label={m.common_status()}
                  sub={configExists ? statusDescription : undefined}
                  statusDot={
                    isLoadingConfig
                      ? 'neutral'
                      : parseError
                        ? 'danger'
                        : configEnabled
                          ? 'ok'
                          : 'neutral'
                  }
                  value={
                    isLoadingConfig
                      ? '—'
                      : configEnabled
                        ? m.common_active()
                        : m.common_inactive()
                  }
                />
                <MetricReadout
                  bordered
                  label={m.bots_hooks_rules()}
                  value={
                    isLoadingConfig || !configExists
                      ? '—'
                      : `${parsed.enabledHooksCount} / ${parsed.hooksCount}`
                  }
                />
                <MetricReadout
                  bordered
                  label={m.bots_hooks_actions()}
                  value={isLoadingConfig || !configExists ? '—' : String(parsed.actionsCount)}
                />
              </div>

              {/* Supported Events */}
              <SettingsSection bordered title={m.bots_hooks_eventsSection()}>
                <div className="p-3.5">
                  {eventsQuery.isLoading ? (
                    <div className="grid gap-2 sm:grid-cols-3">
                      {Array.from({ length: 6 }, (_, idx) => (
                        <Skeleton key={idx} className="h-6 rounded-full" />
                      ))}
                    </div>
                  ) : eventItems.length === 0 ? (
                    <p className="text-[12.5px] text-ink-3">{m.common_noData()}</p>
                  ) : (
                    <div className="flex flex-wrap gap-1.5">
                      {eventItems.map((event) => (
                        <Badge
                          key={event.name}
                          variant={event.runtime_supported ? 'accent' : 'surface'}
                          size="sm"
                        >
                          {event.name}
                        </Badge>
                      ))}
                    </div>
                  )}
                </div>
              </SettingsSection>

              {/* JSON Config Editor */}
              <SettingsSection bordered title={m.bots_hooks_editorSection()}>
                <div className="space-y-3 p-3.5">
                  <div className="flex flex-wrap items-center justify-between gap-2">
                    <div className="min-w-0">
                      <div className="text-[13.5px] font-medium text-ink">
                        {m.bots_hooks_jsonConfig()}
                      </div>
                      {parseError && (
                        <p className="mt-0.5 text-[12px] text-danger">
                          {parseError}
                        </p>
                      )}
                    </div>
                    <div className="flex items-center gap-2">
                      <Button
                        variant="ghost"
                        size="xs"
                        disabled={!configExists || file.saving}
                        leadingIcon={<FileJson size={13} strokeWidth={1.75} aria-hidden="true" />}
                        onClick={handleApplyTemplate}
                      >
                        {m.bots_hooks_template()}
                      </Button>
                      <Button
                        variant="secondary"
                        size="xs"
                        disabled={!canSave}
                        loading={file.saving}
                        leadingIcon={<Save size={12.5} strokeWidth={1.75} aria-hidden="true" />}
                        onClick={() => {
                          void handleSave()
                        }}
                      >
                        {m.bots_hooks_save()}
                      </Button>
                    </div>
                  </div>

                  {isLoadingConfig ? (
                    <Skeleton className="h-64 w-full rounded-xl" />
                  ) : (
                    <Textarea
                      aria-label={m.bots_hooks_jsonConfig()}
                      value={editorValue}
                      disabled={!configExists || file.saving}
                      invalid={Boolean(parseError)}
                      spellCheck={false}
                      rows={16}
                      onChange={(event) => {
                        if (configExists) file.change(event.target.value)
                      }}
                      className="min-h-[20rem] resize-y font-mono"
                    />
                  )}
                </div>
              </SettingsSection>

              {/* Hook Tester */}
              <SettingsSection bordered title={m.bots_hooks_testSection()}>
                <SettingsRow
                  first
                  label={m.bots_hooks_testEvent()}
                  description={m.bots_hooks_testEventDescription()}
                  stack="sm"
                >
                  <div className="w-full sm:w-56">
                    <Select<string>
                      variant="field"
                      label={m.bots_hooks_testEvent()}
                      value={resolvedTestEvent}
                      options={eventOptions}
                      placeholder={m.bots_hooks_selectEvent()}
                      disabled={eventOptions.length === 0}
                      onValueChange={handleSelectTestEvent}
                      width="w-[240px]"
                    />
                  </div>
                </SettingsRow>

                <div className="space-y-3 p-3.5">
                  <Textarea
                    aria-label={m.bots_hooks_testSection()}
                    value={testPayload}
                    invalid={Boolean(testPayloadError)}
                    spellCheck={false}
                    rows={7}
                    onChange={(event) => setTestPayload(event.target.value)}
                    className="min-h-32 resize-y font-mono"
                  />

                  <div className="flex flex-wrap items-center justify-between gap-2">
                    {testPayloadError ? (
                      <p className="text-[12px] text-danger">
                        {testPayloadError}
                      </p>
                    ) : <span />}
                    <Button
                      variant="primary"
                      size="xs"
                      disabled={!canRunTest}
                      loading={testHook.isPending}
                      leadingIcon={<Play size={12.5} strokeWidth={1.75} aria-hidden="true" />}
                      onClick={() => {
                        void handleRunTest()
                      }}
                    >
                      {m.bots_hooks_runTest()}
                    </Button>
                  </div>

                  {testResult && (
                    <CodePanel
                      code={testResult}
                      maxHeight="max-h-72"
                    />
                  )}
                </div>
              </SettingsSection>
            </div>
          )}
        </DialogBody>
    </>
  )
}
