import {
  Button,
  Checkbox,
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
  Popover,
  PopoverContent,
  PopoverTrigger,
  Select,
  SelectButton,
  fieldSelectWidth,
  Textarea,
} from '@memohai/ui'
import { useState, type FormEvent } from 'react'
import {
  INPUT_MODALITIES,
  OUTPUT_MODALITIES,
  REASONING_DIALECTS,
  REASONING_EFFORTS,
  REASONING_OFF_SUPPORT,
  REASONING_REPLAY_FIELDS,
  buildModelConfig,
  capabilityFormFrom,
  defaultCapabilityForm,
  defaultReasoningForm,
  reasoningBudgetError,
  reasoningFormFrom,
  reasoningIsUncontrollable,
  resolveEditedOptionalNumber,
  useCreateModelMutation,
  useUpdateModelByModelIdMutation,
  useUpdateModelMutation,
  type CapabilityForm,
  type ReasoningForm,
} from '@/data'
import { type Messages, useMessages } from '@/infra/i18n'
import { useRetainedValue } from '@/shared'
import { toastApiError } from '@/shared/feedback/toast-error'
import { NativePanel, settings, useNativePanel } from '@/shared/settings/native-panel'
import { useFormAction } from '@/shared/settings/useFormAction'
import { formatReasoningEffortLabel } from '@/shared/model-select'
import type { ModelRecord } from './gallery-sections'
import { useProviderViewActive } from './useProviderViewActive'

const UNSET = '__unset'

export interface ModelTypeOption {
  readonly value: string
  readonly label: string
}

export interface CreateModelDialogProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly providerId?: string
  readonly ensureProviderId?: () => Promise<string>
  readonly clientType?: string
  readonly editingModel?: ModelRecord | null
  readonly typeOptions?: readonly ModelTypeOption[]
  readonly defaultType?: string
  readonly hideType?: boolean
  readonly onCreated?: (modelId: string) => void
  readonly onClosed?: () => void
}

function modalityLabel(modality: string, m: Messages): string {
  switch (modality) {
    case 'text':
      return m.models_modality_text()
    case 'image':
      return m.models_modality_image()
    case 'audio':
      return m.models_modality_audio()
    case 'video':
      return m.models_modality_video()
    case 'pdf':
      return m.models_modality_pdf()
    default:
      return modality
  }
}

function dialectLabel(dialect: string, m: Messages): string {
  switch (dialect) {
    case 'tier':
      return m.models_reasoningDialectOption_tier()
    case 'budget':
      return m.models_reasoningDialectOption_budget()
    case 'toggle':
      return m.models_reasoningDialectOption_toggle()
    case 'adaptive':
      return m.models_reasoningDialectOption_adaptive()
    default:
      return m.models_reasoningDialectAuto()
  }
}

function offSupportLabel(off: string, m: Messages): string {
  switch (off) {
    case 'accepted':
      return m.models_reasoningOffOption_accepted()
    case 'low_effort_only':
      return m.models_reasoningOffOption_low_effort_only()
    case 'rejected':
      return m.models_reasoningOffOption_rejected()
    default:
      return m.models_notStated()
  }
}

interface ModelFormState {
  readonly type: string
  readonly modelId: string
  readonly name: string
  readonly description: string
  readonly dimensions: number | null
  readonly contextWindow: number | null
  readonly maxOutputTokens: number | null
  readonly capabilities: CapabilityForm
  readonly reasoning: ReasoningForm
}

function buildInitialModelForm(
  editingModel: ModelRecord | null | undefined,
  defaultType: string,
): ModelFormState {
  if (editingModel) {
    const config = editingModel.config
    return {
      type: editingModel.type || defaultType,
      modelId: editingModel.model_id ?? '',
      name:
        editingModel.name && editingModel.name !== editingModel.model_id
          ? editingModel.name
          : '',
      description: config?.description ?? '',
      dimensions: typeof config?.dimensions === 'number' ? config.dimensions : null,
      contextWindow: typeof config?.context_window === 'number' ? config.context_window : null,
      maxOutputTokens:
        typeof config?.max_output_tokens === 'number' ? config.max_output_tokens : null,
      capabilities: capabilityFormFrom(config),
      reasoning: reasoningFormFrom(config),
    }
  }

  return {
    type: defaultType,
    modelId: '',
    name: '',
    description: '',
    dimensions: null,
    contextWindow: null,
    maxOutputTokens: null,
    capabilities: defaultCapabilityForm(),
    reasoning: defaultReasoningForm(),
  }
}

export function CreateModelDialog({
  open,
  onOpenChange,
  providerId,
  ensureProviderId,
  clientType,
  editingModel = null,
  typeOptions,
  defaultType = 'chat',
  hideType = false,
  onCreated,
  onClosed,
}: CreateModelDialogProps) {
  const m = useMessages()
  const native = useNativePanel()
  const createModelMutation = useCreateModelMutation()
  const isActive = useProviderViewActive()
  const updateModelMutation = useUpdateModelMutation()
  const updateByLegacyIdMutation = useUpdateModelByModelIdMutation()

  const resolvedTypeOptions: readonly ModelTypeOption[] = typeOptions ?? [
    { value: 'chat', label: m.models_type_chat() },
    { value: 'embedding', label: m.models_type_embedding() },
  ]

  const displayEditingModel = useRetainedValue(editingModel, open)

  const [form, setForm] = useState<ModelFormState>(() =>
    buildInitialModelForm(displayEditingModel, defaultType),
  )
  const [showMoreReasoning, setShowMoreReasoning] = useState(false)
  const [effortsPopoverOpen, setEffortsPopoverOpen] = useState(false)
  const [submittedOnce, setSubmittedOnce] = useState(false)
  const [prevSessionKey, setPrevSessionKey] = useState(
    `${open}:${editingModel?.id ?? editingModel?.model_id ?? 'new'}:${defaultType}`,
  )

  const currentSessionKey = `${open}:${editingModel?.id ?? editingModel?.model_id ?? 'new'}:${defaultType}`
  if (currentSessionKey !== prevSessionKey) {
    setPrevSessionKey(currentSessionKey)
    if (open) {
      setForm(buildInitialModelForm(editingModel, defaultType))
      setShowMoreReasoning(false)
      setEffortsPopoverOpen(false)
      setSubmittedOnce(false)
    }
  }

  const isEdit = Boolean(displayEditingModel)
  const selectedType = form.type || defaultType
  const offersReplay = !clientType || clientType === 'openai-completions'
  const budgetError = selectedType === 'chat' ? reasoningBudgetError(form.reasoning) : undefined
  const dimensionsError =
    selectedType === 'embedding' && form.dimensions !== null && form.dimensions < 1
      ? m.models_dimensionsMin()
      : ''
  const contextWindowError =
    selectedType === 'chat' && form.contextWindow !== null && form.contextWindow < 1
      ? m.models_contextWindowMin()
      : ''
  const maxOutputTokensError =
    selectedType === 'chat' && form.maxOutputTokens !== null && form.maxOutputTokens < 1
      ? m.models_maxOutputTokensMin()
      : ''
  const modelIdError = !form.modelId.trim() ? m.models_modelIdRequired() : ''

  // A draft provider must be created before the model mutation can start.
  const { pending, run, isRunning } = useFormAction<'save'>()
  const isSaving = pending !== null

  const canSubmit =
    !budgetError
    && !dimensionsError
    && !contextWindowError
    && !maxOutputTokensError
    && (isEdit || (Boolean(selectedType) && Boolean(form.modelId.trim())))

  function close() {
    onOpenChange(false)
    onClosed?.()
  }

  function cancel() {
    if (!isRunning()) close()
  }

  function toggleModality(
    direction: 'input' | 'output',
    modality: CapabilityForm['input'][number],
    checked: boolean,
  ) {
    setForm((prev) => {
      const current = prev.capabilities[direction]
      const nextList = checked
        ? [...current.filter((item) => item !== modality), modality]
        : current.filter((item) => item !== modality)
      return {
        ...prev,
        capabilities: {
          ...prev.capabilities,
          [direction]: nextList,
        },
      }
    })
  }

  function toggleEffort(effort: string, checked: boolean) {
    setForm((prev) => {
      const nextEfforts = checked
        ? [...prev.reasoning.efforts.filter((item) => item !== effort), effort]
        : prev.reasoning.efforts.filter((item) => item !== effort)
      const orderedEfforts = REASONING_EFFORTS.filter((item) => nextEfforts.includes(item))
      return {
        ...prev,
        reasoning: {
          ...prev.reasoning,
          efforts: orderedEfforts,
          defaultEffort: orderedEfforts.includes(
            prev.reasoning.defaultEffort as (typeof REASONING_EFFORTS)[number],
          )
            ? prev.reasoning.defaultEffort
            : '',
        },
      }
    })
  }

  function handleSubmit(event?: FormEvent) {
    event?.preventDefault()
    setSubmittedOnce(true)
    if (canSubmit) return run('save', saveModel)
  }

  async function saveModel() {
    const fallback = editingModel
    const resolvedType = selectedType || fallback?.type || 'chat'
    const resolvedModelId = form.modelId.trim() || fallback?.model_id || ''
    const resolvedName = form.name.trim()
    if (!resolvedType || !resolvedModelId) return

    const config = buildModelConfig({
      type: resolvedType,
      description: form.description,
      dimensions: resolveEditedOptionalNumber(
        form.dimensions,
        isEdit ? fallback?.config?.dimensions : undefined,
      ),
      contextWindow: resolveEditedOptionalNumber(
        form.contextWindow,
        isEdit ? fallback?.config?.context_window : undefined,
      ),
      maxOutputTokens: resolveEditedOptionalNumber(
        form.maxOutputTokens,
        isEdit ? fallback?.config?.max_output_tokens : undefined,
      ),
      capabilities: form.capabilities,
      reasoning: form.reasoning,
      existing: isEdit ? fallback?.config : undefined,
    })

    const basePayload = {
      type: resolvedType as ModelRecord['type'],
      model_id: resolvedModelId,
      config,
      ...(resolvedName && resolvedName !== resolvedModelId ? { name: resolvedName } : {}),
    }

    try {
      if (isEdit && fallback) {
        const targetProviderId = providerId ?? fallback.provider_id
        if (fallback.id) {
          await updateModelMutation.mutateAsync({
            id: fallback.id,
            providerId: targetProviderId,
            body: {
              ...basePayload,
              provider_id: targetProviderId,
            },
          })
        } else {
          await updateByLegacyIdMutation.mutateAsync({
            modelId: fallback.model_id ?? resolvedModelId,
            providerId: targetProviderId,
            body: {
              ...basePayload,
              provider_id: targetProviderId,
            },
          })
        }
      } else {
        const resolvedProviderId = providerId ?? (await ensureProviderId?.())
        if (!resolvedProviderId) {
          toastApiError(new Error('provider is missing'), m.common_saveFailed())
          return
        }
        await createModelMutation.mutateAsync({
          providerId: resolvedProviderId,
          body: {
            ...basePayload,
            provider_id: resolvedProviderId,
          },
        })
        if (isActive()) onCreated?.(resolvedModelId)
      }
      if (isActive()) close()
    } catch (error) {
      toastApiError(error, m.common_saveFailed())
    }
  }

  if (native) {
    if (!open) return null
    const patch = (values: Partial<ModelFormState>) => setForm(prev => ({ ...prev, ...values }))
    const updateReasoning = (values: Partial<ReasoningForm>) => setForm(prev => ({
      ...prev, reasoning: { ...prev.reasoning, ...values },
    }))
    const updateCapabilities = (values: Partial<CapabilityForm>) => setForm(prev => ({
      ...prev, capabilities: { ...prev.capabilities, ...values },
    }))
    const chat = selectedType === 'chat'
    const { reasoning, capabilities } = form
    const showReasoning = chat && reasoning.enabled
    const unstated = { value: '', label: m.models_notStated() }
    const disabled = isSaving
    return (
      <NativePanel
        name={`providers/model-editor/${editingModel?.id ?? 'new'}`}
        title={isEdit ? m.models_editModel() : m.models_addModel()}
        onBack={cancel}
        loading={isSaving}
        groups={[
          settings.group(undefined,
            !hideType && settings.choice('type', m.common_type(), selectedType, resolvedTypeOptions, type => patch({ type }), { disabled }),
            settings.field('modelId', m.models_model(), form.modelId, modelId => patch({ modelId }),
              { disabled, description: submittedOnce ? modelIdError : undefined, hint: m.models_modelPlaceholder() }),
            settings.field('name', m.models_displayName(), form.name, name => patch({ name }),
              { disabled, hint: m.models_displayNamePlaceholder() }),
            settings.field('description', m.models_description(), form.description, description => patch({ description }),
              { disabled, format: 'multiline', hint: m.models_descriptionPlaceholder() }),
            selectedType === 'embedding' && settings.integer('dimensions', m.models_dimensions(), form.dimensions,
              dimensions => patch({ dimensions }), { disabled, hint: m.models_dimensionsPlaceholder(), description: dimensionsError })),
          chat && settings.group(m.models_inputModalities(),
            ...INPUT_MODALITIES.map(value => settings.toggle(`input:${value}`, modalityLabel(value, m),
              capabilities.input.includes(value), checked => toggleModality('input', value, checked),
              { disabled: disabled || value === 'text' }))),
          chat && settings.group(m.models_outputModalities(),
            ...OUTPUT_MODALITIES.map(value => settings.toggle(`output:${value}`, modalityLabel(value, m),
              capabilities.output.includes(value), checked => toggleModality('output', value, checked), { disabled }))),
          chat && settings.group(m.models_capabilities(),
            settings.toggle('tools', m.models_capability_toolCall(), capabilities.toolCall,
              toolCall => updateCapabilities({ toolCall }), { disabled }),
            settings.toggle('structured', m.models_capability_structuredOutput(), capabilities.structuredOutput,
              structuredOutput => updateCapabilities({ structuredOutput }), { disabled }),
            settings.toggle('reasoning', m.models_capability_reasoning(), reasoning.enabled,
              enabled => updateReasoning({ enabled }), { disabled })),
          showReasoning && settings.group(m.models_reasoningEfforts(),
            reasoningIsUncontrollable(reasoning) && settings.info(m.models_reasoningUncontrollableHint()),
            ...REASONING_EFFORTS.map(effort => settings.toggle(`effort:${effort}`, formatReasoningEffortLabel(effort, m),
              reasoning.efforts.includes(effort), checked => toggleEffort(effort, checked), { disabled })),
            settings.toggle('toggle', m.models_reasoningToggle(), reasoning.toggle, toggle => updateReasoning({ toggle }), { disabled }),
            settings.choice('dialect', m.models_reasoningDialect(), reasoning.dialect, [
              { value: '', label: m.models_reasoningDialectAuto() },
              ...REASONING_DIALECTS.map(value => ({ value, label: dialectLabel(value, m) })),
            ], dialect => updateReasoning({ dialect }), { disabled }),
            settings.action('more', showMoreReasoning ? m.models_reasoningLess() : m.models_reasoningMore(),
              () => setShowMoreReasoning(prev => !prev), { disabled })),
          showReasoning && showMoreReasoning && settings.group(undefined,
            settings.choice('off', m.models_reasoningOff(), reasoning.off, [
              unstated, ...REASONING_OFF_SUPPORT.map(value => ({ value, label: offSupportLabel(value, m) })),
            ], off => updateReasoning({ off }), { disabled }),
            settings.choice('default', m.models_reasoningDefault(), reasoning.defaultEnabled, [
              { value: '', label: m.models_notStated() },
              { value: 'on', label: m.chat_reasoningOn() }, { value: 'off', label: m.chat_reasoningOff() },
            ] as const, defaultEnabled => updateReasoning({ defaultEnabled }), { disabled, description: m.models_reasoningDefaultHint() }),
            reasoning.efforts.length > 0 && settings.choice('effort', m.models_reasoningDefaultEffort(),
              reasoning.efforts.includes(reasoning.defaultEffort) ? reasoning.defaultEffort : '', [
                unstated, ...reasoning.efforts.map(value => ({ value, label: formatReasoningEffortLabel(value, m) })),
              ], defaultEffort => updateReasoning({ defaultEffort }), { disabled }),
            settings.integer('budgetMin', m.models_reasoningBudgetMin(), reasoning.budgetMin,
              value => updateReasoning({ budgetMin: value ?? undefined }), { disabled }),
            settings.integer('budgetMax', m.models_reasoningBudgetMax(), reasoning.budgetMax,
              value => updateReasoning({ budgetMax: value ?? undefined }), {
                disabled, description: budgetError === 'max' ? m.models_reasoningBudgetMaxMin()
                  : budgetError === 'range' ? m.models_reasoningBudgetRange() : undefined,
              }),
            offersReplay && settings.choice('replay', m.models_reasoningReplay(), reasoning.replayField, [
              { value: '', label: m.models_reasoningReplayProvider() },
              ...REASONING_REPLAY_FIELDS.map(value => ({ value, label: value })),
            ], replayField => updateReasoning({ replayField }), { disabled, description: m.models_reasoningReplayHint() }),
            offersReplay && Boolean(reasoning.replayField) && reasoning.replayField !== 'reasoning_details'
              && settings.toggle('required', m.models_reasoningReplayRequired(), reasoning.replayRequired,
                replayRequired => updateReasoning({ replayRequired }), { disabled })),
          chat && settings.group(undefined,
            settings.integer('context', m.models_contextWindow(), form.contextWindow, contextWindow => patch({ contextWindow }),
              { disabled, description: contextWindowError, hint: m.models_contextWindowPlaceholder() }),
            settings.integer('maxTokens', m.models_maxOutputTokens(), form.maxOutputTokens, maxOutputTokens => patch({ maxOutputTokens }),
              { disabled, description: maxOutputTokensError, hint: m.models_maxOutputTokensPlaceholder() })),
        ]}
        footer={[{
          id: 'save', label: isEdit ? m.common_confirm() : m.models_addModel(),
          tone: 'primary', run: handleSubmit, disabled: !canSubmit || isSaving,
        }]}
      />
    )
  }

  const selectedEffortsText =
    form.reasoning.efforts.length > 0
      ? form.reasoning.efforts.map((effort) => formatReasoningEffortLabel(effort, m)).join(', ')
      : undefined

  return (
    <Dialog open={open} onOpenChange={(next) => { if (!next) cancel() }}>
      <DialogContent size="lg" showClose>
        <DialogHeader>
          <DialogTitle>{isEdit ? m.models_editModel() : m.models_addModel()}</DialogTitle>
        </DialogHeader>

        <DialogBody divided>
          <form id="create-model-form" inert={isSaving} onSubmit={(event) => void handleSubmit(event)}>
            <FormStack>
              {!hideType && (
                <FieldStack label={m.common_type()}>
                  <Select<string>
                    variant="field"
                    label={m.common_type()}
                    value={selectedType}
                    placeholder={m.common_typePlaceholder()}
                    options={resolvedTypeOptions}
                    onValueChange={(nextVal) =>
                      setForm((prev) => ({ ...prev, type: nextVal }))
                    }
                  />
                </FieldStack>
              )}

              <FieldStack
                label={m.models_model()}
                htmlFor="create-model-model-id"
                error={submittedOnce ? modelIdError : undefined}
              >
                <Input
                  id="create-model-model-id"
                  type="text"
                  value={form.modelId}
                  placeholder={m.models_modelPlaceholder()}
                  invalid={submittedOnce && Boolean(modelIdError)}
                  onChange={(event) =>
                    setForm((prev) => ({ ...prev, modelId: event.target.value }))
                  }
                />
              </FieldStack>

              <FieldStack
                label={
                  <span>
                    {m.models_displayName()}{' '}
                    <span className="text-[12px] font-normal text-ink-3">
                      ({m.common_optional()})
                    </span>
                  </span>
                }
                htmlFor="create-model-name"
              >
                <Input
                  id="create-model-name"
                  type="text"
                  value={form.name}
                  placeholder={m.models_displayNamePlaceholder()}
                  onChange={(event) =>
                    setForm((prev) => ({ ...prev, name: event.target.value }))
                  }
                />
              </FieldStack>

              <FieldStack
                label={
                  <span>
                    {m.models_description()}{' '}
                    <span className="text-[12px] font-normal text-ink-3">
                      ({m.common_optional()})
                    </span>
                  </span>
                }
                htmlFor="create-model-description"
              >
                <Textarea
                  id="create-model-description"
                  rows={2}
                  value={form.description}
                  placeholder={m.models_descriptionPlaceholder()}
                  onChange={(event) =>
                    setForm((prev) => ({ ...prev, description: event.target.value }))
                  }
                />
              </FieldStack>

              {selectedType === 'embedding' && (
                <FieldStack
                  label={m.models_dimensions()}
                  htmlFor="create-model-dimensions"
                  error={dimensionsError || undefined}
                >
                  <NumberField
                    id="create-model-dimensions"
                    value={form.dimensions}
                    placeholder={m.models_dimensionsPlaceholder()}
                    min={1}
                    showSteppers={false}
                    format={{ useGrouping: false }}
                    invalid={Boolean(dimensionsError)}
                    onValueChange={(nextVal) =>
                      setForm((prev) => ({ ...prev, dimensions: nextVal }))
                    }
                  />
                </FieldStack>
              )}

              {selectedType === 'chat' && (
                <>
                  <FieldStack label={m.models_inputModalities()}>
                    <div className="flex flex-wrap gap-3.5 pt-0.5">
                      {INPUT_MODALITIES.map((modality) => (
                        <Checkbox
                          key={modality}
                          checked={form.capabilities.input.includes(modality)}
                          disabled={modality === 'text'}
                          label={modalityLabel(modality, m)}
                          onCheckedChange={(checked) => toggleModality('input', modality, checked)}
                        />
                      ))}
                    </div>
                  </FieldStack>

                  <FieldStack label={m.models_outputModalities()}>
                    <div className="flex flex-wrap gap-3.5 pt-0.5">
                      {OUTPUT_MODALITIES.map((modality) => (
                        <Checkbox
                          key={modality}
                          checked={form.capabilities.output.includes(modality)}
                          label={modalityLabel(modality, m)}
                          onCheckedChange={(checked) => toggleModality('output', modality, checked)}
                        />
                      ))}
                    </div>
                  </FieldStack>

                  <FieldStack label={m.models_capabilities()}>
                    <div className="flex flex-wrap gap-3.5 pt-0.5">
                      <Checkbox
                        checked={form.capabilities.toolCall}
                        label={m.models_capability_toolCall()}
                        onCheckedChange={(checked) =>
                          setForm((prev) => ({
                            ...prev,
                            capabilities: { ...prev.capabilities, toolCall: checked },
                          }))
                        }
                      />
                      <Checkbox
                        checked={form.capabilities.structuredOutput}
                        label={m.models_capability_structuredOutput()}
                        onCheckedChange={(checked) =>
                          setForm((prev) => ({
                            ...prev,
                            capabilities: { ...prev.capabilities, structuredOutput: checked },
                          }))
                        }
                      />
                      <Checkbox
                        checked={form.reasoning.enabled}
                        label={m.models_capability_reasoning()}
                        onCheckedChange={(checked) =>
                          setForm((prev) => ({
                            ...prev,
                            reasoning: { ...prev.reasoning, enabled: checked },
                          }))
                        }
                      />
                    </div>
                  </FieldStack>

                  {form.reasoning.enabled && (
                    <div className="space-y-4 rounded-xl border border-line p-3.5">
                      <FieldStack
                        label={m.models_reasoningEfforts()}
                        help={
                          reasoningIsUncontrollable(form.reasoning)
                            ? m.models_reasoningUncontrollableHint()
                            : undefined
                        }
                      >
                        <Popover open={effortsPopoverOpen} onOpenChange={setEffortsPopoverOpen}>
                          <PopoverTrigger
                            aria-label={m.models_reasoningEfforts()}
                            render={
                              <SelectButton placeholder={m.models_reasoningEffortsPlaceholder()}>
                                {selectedEffortsText}
                              </SelectButton>
                            }
                          />
                          <PopoverContent width={fieldSelectWidth} className="max-w-[calc(100vw-24px)] p-2">
                            <div className="flex flex-col gap-1">
                              {REASONING_EFFORTS.map((effort) => (
                                <div
                                  key={effort}
                                  className="rounded-lg px-2 py-1.5 hover:bg-hover-soft"
                                >
                                  <Checkbox
                                    checked={form.reasoning.efforts.includes(effort)}
                                    label={formatReasoningEffortLabel(effort, m)}
                                    onCheckedChange={(checked) => toggleEffort(effort, checked)}
                                    labelClassName="w-full"
                                  />
                                </div>
                              ))}
                            </div>
                          </PopoverContent>
                        </Popover>
                      </FieldStack>

                      <Checkbox
                        checked={form.reasoning.toggle}
                        label={m.models_reasoningToggle()}
                        onCheckedChange={(checked) =>
                          setForm((prev) => ({
                            ...prev,
                            reasoning: { ...prev.reasoning, toggle: checked },
                          }))
                        }
                      />

                      <FieldStack label={m.models_reasoningDialect()}>
                        <Select<string>
                          variant="field"
                          label={m.models_reasoningDialect()}
                          value={form.reasoning.dialect || UNSET}
                          options={[
                            { value: UNSET, label: m.models_reasoningDialectAuto() },
                            ...REASONING_DIALECTS.map((dialect) => ({
                              value: dialect,
                              label: dialectLabel(dialect, m),
                            })),
                          ]}
                          onValueChange={(nextVal) =>
                            setForm((prev) => ({
                              ...prev,
                              reasoning: {
                                ...prev.reasoning,
                                dialect: nextVal === UNSET ? '' : nextVal,
                              },
                            }))
                          }
                        />
                      </FieldStack>

                      <div>
                        <Button
                          type="button"
                          variant="ghost"
                          size="xs"
                          className="-ml-2 text-ink-2 hover:text-ink"
                          onClick={() => setShowMoreReasoning((prev) => !prev)}
                        >
                          {showMoreReasoning ? m.models_reasoningLess() : m.models_reasoningMore()}
                        </Button>
                      </div>

                      {showMoreReasoning && (
                        <FormStack>
                          <FieldStack label={m.models_reasoningOff()}>
                            <Select<string>
                              variant="field"
                              label={m.models_reasoningOff()}
                              value={form.reasoning.off || UNSET}
                              options={[
                                { value: UNSET, label: m.models_notStated() },
                                ...REASONING_OFF_SUPPORT.map((off) => ({
                                  value: off,
                                  label: offSupportLabel(off, m),
                                })),
                              ]}
                              onValueChange={(nextVal) =>
                                setForm((prev) => ({
                                  ...prev,
                                  reasoning: {
                                    ...prev.reasoning,
                                    off: nextVal === UNSET ? '' : nextVal,
                                  },
                                }))
                              }
                            />
                          </FieldStack>

                          <FieldStack
                            label={m.models_reasoningDefault()}
                            help={m.models_reasoningDefaultHint()}
                          >
                            <Select<string>
                              variant="field"
                              label={m.models_reasoningDefault()}
                              value={form.reasoning.defaultEnabled || UNSET}
                              options={[
                                { value: UNSET, label: m.models_notStated() },
                                { value: 'on', label: m.chat_reasoningOn() },
                                { value: 'off', label: m.chat_reasoningOff() },
                              ]}
                              onValueChange={(nextVal) =>
                                setForm((prev) => ({
                                  ...prev,
                                  reasoning: {
                                    ...prev.reasoning,
                                    defaultEnabled: (
                                      nextVal === UNSET ? '' : nextVal
                                    ) as ReasoningForm['defaultEnabled'],
                                  },
                                }))
                              }
                            />
                          </FieldStack>

                          {form.reasoning.efforts.length > 0 && (
                            <FieldStack label={m.models_reasoningDefaultEffort()}>
                              <Select<string>
                                variant="field"
                                label={m.models_reasoningDefaultEffort()}
                                value={
                                  form.reasoning.efforts.includes(form.reasoning.defaultEffort)
                                    ? form.reasoning.defaultEffort
                                    : UNSET
                                }
                                options={[
                                  { value: UNSET, label: m.models_notStated() },
                                  ...form.reasoning.efforts.map((effort) => ({
                                    value: effort,
                                    label: formatReasoningEffortLabel(effort, m),
                                  })),
                                ]}
                                onValueChange={(nextVal) =>
                                  setForm((prev) => ({
                                    ...prev,
                                    reasoning: {
                                      ...prev.reasoning,
                                      defaultEffort: nextVal === UNSET ? '' : nextVal,
                                    },
                                  }))
                                }
                              />
                            </FieldStack>
                          )}

                          <FieldStack
                            label={m.models_reasoningBudget()}
                            error={
                              budgetError === 'max'
                                ? m.models_reasoningBudgetMaxMin()
                                : budgetError === 'range'
                                  ? m.models_reasoningBudgetRange()
                                  : undefined
                            }
                          >
                            <div className="grid grid-cols-2 gap-2">
                              <NumberField
                                value={form.reasoning.budgetMin ?? null}
                                min={0}
                                showSteppers={false}
                                format={{ useGrouping: false }}
                                invalid={budgetError === 'range'}
                                aria-label={m.models_reasoningBudgetMin()}
                                placeholder={m.models_reasoningBudgetMin()}
                                onValueChange={(nextVal) =>
                                  setForm((prev) => ({
                                    ...prev,
                                    reasoning: {
                                      ...prev.reasoning,
                                      budgetMin: nextVal === null ? undefined : nextVal,
                                    },
                                  }))
                                }
                              />
                              <NumberField
                                value={form.reasoning.budgetMax ?? null}
                                min={0}
                                showSteppers={false}
                                format={{ useGrouping: false }}
                                invalid={Boolean(budgetError)}
                                aria-label={m.models_reasoningBudgetMax()}
                                placeholder={m.models_reasoningBudgetMax()}
                                onValueChange={(nextVal) =>
                                  setForm((prev) => ({
                                    ...prev,
                                    reasoning: {
                                      ...prev.reasoning,
                                      budgetMax: nextVal === null ? undefined : nextVal,
                                    },
                                  }))
                                }
                              />
                            </div>
                          </FieldStack>

                          {offersReplay && (
                            <>
                              <FieldStack
                                label={m.models_reasoningReplay()}
                                help={m.models_reasoningReplayHint()}
                              >
                                <Select<string>
                                  variant="field"
                                  label={m.models_reasoningReplay()}
                                  value={form.reasoning.replayField || UNSET}
                                  options={[
                                    { value: UNSET, label: m.models_reasoningReplayProvider() },
                                    ...REASONING_REPLAY_FIELDS.map((field) => ({
                                      value: field,
                                      label: field,
                                    })),
                                  ]}
                                  onValueChange={(nextVal) =>
                                    setForm((prev) => ({
                                      ...prev,
                                      reasoning: {
                                        ...prev.reasoning,
                                        replayField: nextVal === UNSET ? '' : nextVal,
                                      },
                                    }))
                                  }
                                />
                              </FieldStack>

                              {form.reasoning.replayField
                                && form.reasoning.replayField !== 'reasoning_details' && (
                                  <Checkbox
                                    checked={form.reasoning.replayRequired}
                                    label={m.models_reasoningReplayRequired()}
                                    onCheckedChange={(checked) =>
                                      setForm((prev) => ({
                                        ...prev,
                                        reasoning: { ...prev.reasoning, replayRequired: checked },
                                      }))
                                    }
                                  />
                                )}
                            </>
                          )}
                        </FormStack>
                      )}
                    </div>
                  )}

                  <FieldStack
                    label={
                      <span>
                        {m.models_contextWindow()}{' '}
                        <span className="text-[12px] font-normal text-ink-3">
                          ({m.common_optional()})
                        </span>
                      </span>
                    }
                    htmlFor="create-model-context-window"
                    error={contextWindowError || undefined}
                  >
                    <NumberField
                      id="create-model-context-window"
                      value={form.contextWindow}
                      min={1}
                      showSteppers={false}
                      format={{ useGrouping: false }}
                      invalid={Boolean(contextWindowError)}
                      placeholder={m.models_contextWindowPlaceholder()}
                      onValueChange={(nextVal) =>
                        setForm((prev) => ({ ...prev, contextWindow: nextVal }))
                      }
                    />
                  </FieldStack>

                  <FieldStack
                    label={
                      <span>
                        {m.models_maxOutputTokens()}{' '}
                        <span className="text-[12px] font-normal text-ink-3">
                          ({m.common_optional()})
                        </span>
                      </span>
                    }
                    htmlFor="create-model-max-output-tokens"
                    error={maxOutputTokensError || undefined}
                  >
                    <NumberField
                      id="create-model-max-output-tokens"
                      value={form.maxOutputTokens}
                      min={1}
                      showSteppers={false}
                      format={{ useGrouping: false }}
                      invalid={Boolean(maxOutputTokensError)}
                      placeholder={m.models_maxOutputTokensPlaceholder()}
                      onValueChange={(nextVal) =>
                        setForm((prev) => ({ ...prev, maxOutputTokens: nextVal }))
                      }
                    />
                  </FieldStack>
                </>
              )}
            </FormStack>
          </form>
        </DialogBody>

        <DialogFooter>
          <Button
            variant="ghost"
            size="sm"
            disabled={isSaving}
            onClick={cancel}
          >
            {m.common_cancel()}
          </Button>
          <Button
            type="submit"
            form="create-model-form"
            variant="primary"
            size="sm"
            loading={isSaving}
            disabled={!canSubmit || isSaving}
          >
            {isEdit ? m.common_confirm() : m.models_addModel()}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
