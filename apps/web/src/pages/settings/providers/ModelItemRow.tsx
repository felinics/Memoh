import { SettingsIcon } from '@memohai/icon/ui'
import {
  ConfirmDialog,
  Badge,
  ActionSheet,
  ConfirmPopover,
  HoverCard,
  HoverCardContent,
  HoverCardTrigger,
  IconButton,
  Spinner,
  StatusDot,
  Switch,
  cn,
  useIsMobileViewport,
} from '@memohai/ui'
import { Binary, MoreHorizontal, Trash2, Zap } from 'lucide-react'
import { useState } from 'react'
import {
  parseMemohError,
  useTestModelMutation,
  useUpdateModelMutation,
  withoutLegacyKeys,
} from '@/data'
import { getMessages, useMessages } from '@/infra/i18n'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'
import { NativePanel, settings } from '@/shared/settings/native-panel'
import { ModelDescriptionTooltip, getModelDescription } from '@/shared/model-select'
import {
  asProviderTestProbeResult,
  extractUpstreamError,
  resolveProbeFailureText,
  type ModelRecord,
  type ProviderTestProbeResult,
} from './gallery-sections'

export interface ModelItemRowProps {
  readonly model: ModelRecord
  readonly deleteLoading: boolean
  readonly managed?: boolean
  readonly preview?: boolean
  readonly last?: boolean
  readonly onNativeBack?: () => void
  readonly onEdit: (model: ModelRecord) => void
  readonly onDelete: (id: string) => void
}

export function ModelItemRow({
  model,
  deleteLoading,
  managed = false,
  preview = false,
  last = false,
  onNativeBack,
  onEdit,
  onDelete,
}: ModelItemRowProps) {
  const m = useMessages()
  const isMobile = useIsMobileViewport()
  const testModelMutation = useTestModelMutation()
  const updateModelMutation = useUpdateModelMutation()

  const [testLoading, setTestLoading] = useState(false)
  const [testResult, setTestResult] = useState<ProviderTestProbeResult | null>(null)
  const [testError, setTestError] = useState('')
  const [testUpstreamError, setTestUpstreamError] = useState('')
  const [enableOverride, setEnableOverride] = useState<boolean | null>(null)
  const [enableLoading, setEnableLoading] = useState(false)
  const [prevServerEnable, setPrevServerEnable] = useState(model.enable)
  const [actionsOpen, setActionsOpen] = useState(false)
  const [deleteConfirmOpen, setDeleteConfirmOpen] = useState(false)

  if (model.enable !== prevServerEnable) {
    setPrevServerEnable(model.enable)
    setEnableOverride(null)
  }

  const enabled = enableOverride ?? (model.enable !== false)
  const modelDescription = getModelDescription(model.config)
  const displayName = model.name?.trim() || model.model_id || ''
  const showModelId = Boolean(model.name?.trim() && model.model_id && model.name.trim() !== model.model_id)

  const statusDotKind =
    testResult?.status === 'ok'
      ? 'ok'
      : testResult?.status === 'auth_error'
        ? 'warning'
        : testResult
          ? 'danger'
          : 'neutral'

  async function handleRunTest() {
    if (!model.id || managed || testLoading) return
    setTestLoading(true)
    setTestResult(null)
    setTestError('')
    setTestUpstreamError('')
    try {
      const raw = await testModelMutation.mutateAsync({ id: model.id })
      const probe = asProviderTestProbeResult(raw)
      setTestResult(probe)
      if (probe && probe.status !== 'ok') {
        setTestError(resolveProbeFailureText(probe, 'model', getMessages()))
        setTestUpstreamError(extractUpstreamError(probe))
      }
    } catch (error) {
      setTestResult({ status: 'error' })
      const view = formatLocalizedApiError(error, getMessages().models_testFailed())
      setTestError(view.message)
      setTestUpstreamError(extractUpstreamError(parseMemohError(error)))
    } finally {
      setTestLoading(false)
    }
  }

  async function handleToggleEnable(nextEnabled: boolean) {
    if (!model.id || enableLoading) return
    const prev = enabled
    setEnableOverride(nextEnabled)
    setEnableLoading(true)
    try {
      await updateModelMutation.mutateAsync({
        id: model.id,
        providerId: model.provider_id,
        body: managed
          ? { enable: nextEnabled }
          : {
              model_id: model.model_id,
              name: model.name,
              provider_id: model.provider_id,
              type: model.type,
              config: withoutLegacyKeys(model.config),
              enable: nextEnabled,
            },
      })
    } catch (error) {
      setEnableOverride(prev)
      toastApiError(error, m.models_toggleFailed())
    } finally {
      setEnableLoading(false)
    }
  }

  if (onNativeBack) {
    const latency = testResult?.latency_ms
    return (
      <NativePanel
        name={`providers/model/${model.id}`}
        title={displayName}
        onBack={onNativeBack}
        loading={testLoading || deleteLoading || enableLoading}
        groups={[
          settings.group(undefined,
            settings.info(showModelId ? model.model_id ?? displayName : displayName, modelDescription, { value: model.type }),
            !preview && settings.toggle('enable', m.models_enable(), enabled, handleToggleEnable,
              { disabled: !model.id || enableLoading })),
          !managed && !preview && settings.group(undefined,
            settings.action('test', m.models_testModel(), handleRunTest, {
              disabled: testLoading || !model.id,
              value: testResult?.status === 'ok' ? (latency ? `✓ ${latency} ms` : '✓') : undefined,
              description: [testError, testUpstreamError].filter(Boolean).join('\n'),
            }),
            settings.action('edit', m.common_edit(), () => onEdit(model), { tone: 'link' }),
            settings.action('delete', m.common_delete(), () => { if (model.id) onDelete(model.id) }, {
              disabled: !model.id || deleteLoading, tone: 'danger',
              confirm: { title: m.models_deleteModelConfirm(), description: displayName },
            })),
        ]}
      />
    )
  }

  const testIndicator = testResult ? (
    <span className="inline-flex shrink-0 items-center gap-1.5 text-[12px] text-ink-3 tabular-nums">
      <StatusDot status={statusDotKind} size="sm" />
      {typeof testResult.latency_ms === 'number' && testResult.latency_ms > 0 && (
        <span>{testResult.latency_ms}ms</span>
      )}
    </span>
  ) : null

  return (
    <div>
      <div
        className={cn(
          'flex min-h-[52px] items-center justify-between gap-3 px-3.5 py-2.5 max-md:min-h-[56px] max-md:px-4 max-md:py-3',
          !enabled && 'opacity-60',
        )}
      >
        <div className="min-w-0 flex-1">
          <div className="flex min-w-0 items-center gap-2">
            <ModelDescriptionTooltip description={modelDescription}>
              <span className="truncate text-[13.5px] font-medium text-ink max-md:text-[14.5px]">
                {displayName}
              </span>
            </ModelDescriptionTooltip>

            {model.type === 'embedding' && (
              <Badge variant="neutral" size="xs" className="shrink-0">
                <Binary size={11} strokeWidth={1.75} aria-hidden="true" />
                {model.type}
              </Badge>
            )}

            {testIndicator && (testError || testUpstreamError) ? (
              <HoverCard>
                <HoverCardTrigger delay={150} render={<span className="inline-flex cursor-help">{testIndicator}</span>} />
                <HoverCardContent side="top" align="start" width="w-80 max-w-[calc(100vw-2rem)]">
                  {testError && <p className="text-[12.5px] text-danger">{testError}</p>}
                  {testUpstreamError && (
                    <p className="mt-1.5 border-t border-line pt-1.5 font-mono text-[11.5px] leading-relaxed whitespace-pre-wrap break-words text-ink-3 select-text">
                      {testUpstreamError}
                    </p>
                  )}
                </HoverCardContent>
              </HoverCard>
            ) : (
              testIndicator
            )}

            {testLoading && <Spinner size="xs" className="shrink-0 text-ink-3" />}
          </div>

          {(showModelId || testError) && (
            <div className="mt-0.5 flex flex-wrap items-center gap-2">
              {showModelId && (
                <span className="truncate font-mono text-[12px] text-ink-3">{model.model_id}</span>
              )}
              {testError && <span className="text-[12px] text-danger">{testError}</span>}
            </div>
          )}

          {testUpstreamError && (
            <p className="mt-1 font-mono text-[11.5px] leading-relaxed whitespace-pre-wrap break-words text-ink-3 select-text">
              {testUpstreamError}
            </p>
          )}

          {modelDescription && (
            <p className="mt-1 line-clamp-2 text-[12.5px] leading-relaxed whitespace-pre-wrap break-words text-ink-3">
              {modelDescription}
            </p>
          )}
        </div>

        {!preview && (
          isMobile ? (
            <div className="flex shrink-0 items-center gap-1">
              <div className="flex items-center px-1">
                <Switch
                  label={m.models_enable()}
                  checked={enabled}
                  disabled={!model.id || enableLoading}
                  onCheckedChange={(checked) => void handleToggleEnable(checked)}
                />
              </div>

              {!managed && (
                <button
                  type="button"
                  aria-label={m.common_actions()}
                  onClick={() => setActionsOpen(true)}
                  className="-mr-2 inline-flex size-11 shrink-0 items-center justify-center rounded-full text-ink-2 outline-none transition-colors select-none active:bg-hover focus-visible:bg-hover"
                >
                  <MoreHorizontal size={18} strokeWidth={1.85} aria-hidden="true" />
                </button>
              )}
            </div>
          ) : (
            <div className="flex shrink-0 items-center gap-0.5">
              <div className="mr-1.5 flex items-center">
                <Switch
                  label={m.models_enable()}
                  checked={enabled}
                  disabled={!model.id || enableLoading}
                  onCheckedChange={(checked) => void handleToggleEnable(checked)}
                />
              </div>

              {!managed && (
                <>
                  <IconButton
                    label={m.models_testModel()}
                    size="sm"
                    disabled={testLoading || !model.id}
                    onClick={() => void handleRunTest()}
                  >
                    <Zap size={14} strokeWidth={1.75} aria-hidden="true" />
                  </IconButton>

                  <IconButton
                    label={m.common_edit()}
                    size="sm"
                    onClick={() => onEdit(model)}
                  >
                    <SettingsIcon size={14} aria-hidden="true" />
                  </IconButton>

                  <ConfirmPopover
                    title={m.models_deleteModelConfirm()}
                    confirmLabel={m.common_delete()}
                    cancelLabel={m.common_cancel()}
                    destructive
                    loading={deleteLoading}
                    onConfirm={() => {
                      if (model.id) onDelete(model.id)
                    }}
                    trigger={
                      <IconButton label={m.common_delete()} size="sm">
                        <Trash2 size={14} strokeWidth={1.75} aria-hidden="true" />
                      </IconButton>
                    }
                  />
                </>
              )}
            </div>
          )
        )}
      </div>

      {isMobile && !preview && !managed && (
        <>
          <ActionSheet
            open={actionsOpen}
            onOpenChange={setActionsOpen}
            title={displayName}
            items={[
              {
                id: 'test',
                label: m.models_testModel(),
                icon: <Zap size={18} strokeWidth={1.75} aria-hidden />,
                disabled: testLoading || !model.id,
                onSelect: () => void handleRunTest(),
              },
              {
                id: 'edit',
                label: m.common_edit(),
                icon: <SettingsIcon size={18} aria-hidden />,
                onSelect: () => onEdit(model),
              },
              {
                id: 'delete',
                label: m.common_delete(),
                icon: <Trash2 size={18} strokeWidth={1.75} aria-hidden />,
                destructive: true,
                disabled: deleteLoading,
                onSelect: () => setDeleteConfirmOpen(true),
              },
            ]}
          />

          <ConfirmDialog
            open={deleteConfirmOpen}
            onOpenChange={setDeleteConfirmOpen}
            title={m.models_deleteModelConfirm()}
            description={displayName}
            cancelLabel={m.common_cancel()}
            confirmLabel={m.common_delete()}
            cancelDisabled={deleteLoading}
            loading={deleteLoading}
            onConfirm={() => {
              setDeleteConfirmOpen(false)
              if (model.id) onDelete(model.id)
            }}
          />
        </>
      )}

      {!last && <div aria-hidden="true" className="mx-3.5 h-px bg-line max-md:mx-4" />}
    </div>
  )
}
