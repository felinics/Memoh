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
} from '@memohai/ui'
import { useState, type FormEvent } from 'react'
import {
  REASONING_EFFORTS,
  buildModelConfig,
  capabilityFormFrom,
  defaultCapabilityForm,
  defaultReasoningForm,
  reasoningFormFrom,
  resolveEditedOptionalNumber,
  useCreateModelMutation,
  useUpdateModelMutation,
  type CapabilityForm,
  type ReasoningForm,
} from '@/data'
import { type Messages, useMessages } from '@/infra/i18n'
import { useRetainedValue } from '@/shared'
import { toastApiError } from '@/shared/feedback/toast-error'
import { useFormAction } from '@/shared/settings/useFormAction'
import { formatReasoningEffortLabel } from '@/shared/model-select'
import { matchFieldErrors, type FieldErrors } from './field-errors'
import type { ModelRecord } from './gallery-sections'
import { useProviderViewActive } from './useProviderViewActive'

const UNSET = '__unset'
const chatInputs = ['text', 'image'] as const
const offOptions = ['accepted', 'rejected'] as const

export interface CreateModelDialogProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly providerId: string
  readonly clientType: string
  readonly editingModel?: ModelRecord | null
}

function modalityLabel(modality: string, m: Messages): string {
  switch (modality) {
    case 'text':
      return m.models_modality_text()
    case 'image':
      return m.models_modality_image()
    default:
      return modality
  }
}

function offSupportLabel(off: string, m: Messages): string {
  switch (off) {
    case 'accepted':
      return m.models_reasoningOffOption_accepted()
    case 'rejected':
      return m.models_reasoningOffOption_rejected()
    default:
      return m.models_notStated()
  }
}

interface ModelFormState {
  readonly modelId: string
  readonly name: string
  readonly contextWindow: number | null
  readonly maxOutputTokens: number | null
  readonly capabilities: CapabilityForm
  readonly reasoning: ReasoningForm
}

function buildInitialModelForm(
  editingModel: ModelRecord | null | undefined,
): ModelFormState {
  if (editingModel) {
    const config = editingModel.config
    return {
      modelId: editingModel.model_id ?? '',
      name:
        editingModel.name && editingModel.name !== editingModel.model_id
          ? editingModel.name
          : '',
      contextWindow: typeof config?.context_window === 'number' ? config.context_window : null,
      maxOutputTokens:
        typeof config?.max_output_tokens === 'number' ? config.max_output_tokens : null,
      capabilities: capabilityFormFrom(config),
      reasoning: reasoningFormFrom(config),
    }
  }

  return {
    modelId: '',
    name: '',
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
  clientType,
  editingModel = null,
}: CreateModelDialogProps) {
  const m = useMessages()
  const createModelMutation = useCreateModelMutation()
  const isActive = useProviderViewActive()
  const updateModelMutation = useUpdateModelMutation()

  const displayEditingModel = useRetainedValue(editingModel, open)

  const [form, updateForm] = useState<ModelFormState>(() =>
    buildInitialModelForm(displayEditingModel),
  )
  const [fieldErrors, setFieldErrors] = useState<FieldErrors>({})
  function setForm(next: (previous: ModelFormState) => ModelFormState) {
    setFieldErrors({})
    updateForm(next)
  }
  const [showMoreReasoning, setShowMoreReasoning] = useState(false)
  const [effortsPopoverOpen, setEffortsPopoverOpen] = useState(false)
  const [submittedOnce, setSubmittedOnce] = useState(false)
  const [prevSessionKey, setPrevSessionKey] = useState(
    `${open}:${editingModel?.id ?? 'new'}`,
  )

  const currentSessionKey = `${open}:${editingModel?.id ?? 'new'}`
  if (currentSessionKey !== prevSessionKey) {
    setPrevSessionKey(currentSessionKey)
    if (open) {
      setForm(() => buildInitialModelForm(editingModel))
      setShowMoreReasoning(false)
      setEffortsPopoverOpen(false)
      setSubmittedOnce(false)
    }
  }

  const isEdit = Boolean(displayEditingModel)
  // Levels the model already has stay selectable, so saving another field does not drop them.
  const saved = displayEditingModel?.config.reasoning
  const offersOff = clientType === 'openai-completions' || clientType === 'openai-responses' || saved?.off === 'accepted'
  const efforts = REASONING_EFFORTS.filter(level => {
    if (clientType === 'anthropic-messages') return false
    if (saved?.efforts.includes(level)) return true
    if (level === 'auto') return clientType === 'openai-responses'
    if (clientType === 'google-generative-ai') return level !== 'max' && level !== 'xhigh'
    return clientType !== 'openai-completions' || level !== 'max'
  })
  const defaultLevels = form.reasoning.off === 'accepted' ? ['none', ...form.reasoning.efforts] : form.reasoning.efforts
  const hasMore = offersOff || defaultLevels.length > 0
  const contextWindowError =
    form.contextWindow !== null && form.contextWindow < 1
      ? m.models_contextWindowMin()
      : ''
  const maxOutputTokensError =
    form.maxOutputTokens !== null && form.maxOutputTokens < 1
      ? m.models_maxOutputTokensMin()
      : ''
  const modelIdError = !form.modelId.trim() ? m.models_modelIdRequired() : ''
  const shownModelIdError = fieldErrors.modelId || (submittedOnce ? modelIdError : '')

  const { pending, run, isRunning } = useFormAction<'save'>()
  const isSaving = pending !== null

  const canSubmit =
    !contextWindowError
    && !maxOutputTokensError
    && (isEdit || Boolean(form.modelId.trim()))

  function cancel() {
    if (!isRunning()) onOpenChange(false)
  }

  function toggleModality(
    modality: CapabilityForm['input'][number],
    checked: boolean,
  ) {
    setForm((prev) => {
      const current = prev.capabilities.input
      const nextList = checked
        ? [...current.filter((item) => item !== modality), modality]
        : current.filter((item) => item !== modality)
      return {
        ...prev,
        capabilities: {
          ...prev.capabilities,
          input: nextList,
        },
      }
    })
  }

  function toggleEffort(effort: string, checked: boolean) {
    setForm((prev) => {
      const nextEfforts = checked
        ? [...prev.reasoning.efforts.filter((item) => item !== effort), effort]
        : prev.reasoning.efforts.filter((item) => item !== effort)
      const orderedEfforts = efforts.filter((item) => nextEfforts.includes(item))
      return {
        ...prev,
        reasoning: {
          ...prev.reasoning,
          efforts: orderedEfforts,
          defaultEffort: prev.reasoning.defaultEffort === 'none' || orderedEfforts.some(level => level === prev.reasoning.defaultEffort)
            ? prev.reasoning.defaultEffort
            : '',
        },
      }
    })
  }

  function handleSubmit(event: FormEvent) {
    event.preventDefault()
    setSubmittedOnce(true)
    setFieldErrors({})
    if (canSubmit) return run('save', saveModel)
  }

  async function saveModel() {
    const fallback = editingModel
    const resolvedModelId = form.modelId.trim() || fallback?.model_id || ''
    const resolvedName = form.name.trim()
    if (!resolvedModelId) return

    const config = buildModelConfig({
      contextWindow: resolveEditedOptionalNumber(
        form.contextWindow,
        isEdit ? fallback?.config?.context_window : undefined,
      ),
      maxOutputTokens: resolveEditedOptionalNumber(
        form.maxOutputTokens,
        isEdit ? fallback?.config?.max_output_tokens : undefined,
      ),
      capabilities: form.capabilities,
      reasoning: {
        ...form.reasoning,
        efforts: efforts.filter(level => form.reasoning.efforts.includes(level)),
        off: offersOff ? form.reasoning.off : '',
      },
    })

    const body = {
      model_id: resolvedModelId,
      config,
      ...(resolvedName && resolvedName !== resolvedModelId ? { name: resolvedName } : {}),
    }

    try {
      if (isEdit && fallback) {
        await updateModelMutation.mutateAsync({ id: fallback.id, providerId, body })
      } else {
        await createModelMutation.mutateAsync({ providerId, body })
      }
      if (isActive()) onOpenChange(false)
    } catch (error) {
      const matched = matchFieldErrors(error, m)
      setFieldErrors(matched)
      if (Object.keys(matched).length === 0) toastApiError(error, m.common_saveFailed())
    }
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
              <FieldStack
                label={m.models_model()}
                htmlFor="create-model-model-id"
                error={shownModelIdError || undefined}
              >
                <Input
                  id="create-model-model-id"
                  type="text"
                  value={form.modelId}
                  disabled={isEdit}
                  placeholder={m.models_modelPlaceholder()}
                  invalid={Boolean(shownModelIdError)}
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
                error={fieldErrors.modelName}
              >
                <Input
                  id="create-model-name"
                  type="text"
                  value={form.name}
                  invalid={Boolean(fieldErrors.modelName)}
                  placeholder={m.models_displayNamePlaceholder()}
                  onChange={(event) =>
                    setForm((prev) => ({ ...prev, name: event.target.value }))
                  }
                />
              </FieldStack>

              <FieldStack label={m.models_inputModalities()}>
                <div className="flex flex-wrap gap-3.5 pt-0.5">
                  {chatInputs.map((modality) => (
                    <Checkbox
                      key={modality}
                      checked={form.capabilities.input.includes(modality)}
                      disabled={modality === 'text'}
                      label={modalityLabel(modality, m)}
                      onCheckedChange={(checked) => toggleModality(modality, checked)}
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

              {form.reasoning.enabled && efforts.length > 0 && (
                <div className="space-y-4 rounded-xl border border-line p-3.5">
                  <FieldStack
                    label={m.models_reasoningEfforts()}
                    help={
                      form.reasoning.efforts.length === 0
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
                          {efforts.map((effort) => (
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

                  {hasMore && (
                      <Button
                        type="button"
                        variant="ghost"
                        size="xs"
                        className="-ml-2 text-ink-2 hover:text-ink"
                        onClick={() => setShowMoreReasoning((prev) => !prev)}
                      >
                        {showMoreReasoning ? m.models_reasoningLess() : m.models_reasoningMore()}
                      </Button>
                  )}

                  {showMoreReasoning && hasMore && (
                    <FormStack>
                      {offersOff && (
                        <FieldStack label={m.models_reasoningOff()}>
                          <Select<string>
                            variant="field"
                            label={m.models_reasoningOff()}
                            value={form.reasoning.off || 'rejected'}
                            options={[
                              ...offOptions.map((off) => ({
                                value: off,
                                label: offSupportLabel(off, m),
                              })),
                            ]}
                            onValueChange={(nextVal) =>
                              setForm((prev) => ({
                                ...prev,
                                reasoning: {
                                  ...prev.reasoning,
                                  off: nextVal,
                                },
                              }))
                            }
                          />
                        </FieldStack>
                      )}
                      {defaultLevels.length > 0 && (
                        <FieldStack label={m.models_reasoningDefaultEffort()}>
                          <Select<string>
                            variant="field"
                            label={m.models_reasoningDefaultEffort()}
                            value={
                              defaultLevels.includes(form.reasoning.defaultEffort)
                                ? form.reasoning.defaultEffort
                                : UNSET
                            }
                            options={[
                              { value: UNSET, label: m.models_notStated() },
                              ...defaultLevels.map((effort) => ({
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
                error={contextWindowError || fieldErrors.contextWindow}
              >
                <NumberField
                  id="create-model-context-window"
                  value={form.contextWindow}
                  min={1}
                  showSteppers={false}
                  format={{ useGrouping: false }}
                  invalid={Boolean(contextWindowError || fieldErrors.contextWindow)}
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
                error={maxOutputTokensError || fieldErrors.maxOutputTokens}
              >
                <NumberField
                  id="create-model-max-output-tokens"
                  value={form.maxOutputTokens}
                  min={1}
                  showSteppers={false}
                  format={{ useGrouping: false }}
                  invalid={Boolean(maxOutputTokensError || fieldErrors.maxOutputTokens)}
                  placeholder={m.models_maxOutputTokensPlaceholder()}
                  onValueChange={(nextVal) =>
                    setForm((prev) => ({ ...prev, maxOutputTokens: nextVal }))
                  }
                />
              </FieldStack>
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
