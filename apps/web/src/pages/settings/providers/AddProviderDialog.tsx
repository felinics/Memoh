import { ConfirmDialog, useUiLabels } from '@memohai/ui'
import { Plus } from 'lucide-react'
import { useState } from 'react'
import { toast } from 'sonner'
import {
  CLIENT_TYPE_META,
  LLM_CLIENT_TYPE_LIST,
  isMonochromeLogo,
  modelSourceLogo,
  modelSourceNeedsApiKey,
  useCreateProviderMutation,
  useSyncProviderMutation,
  type ModelSource,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { form, type SettingsOption } from '@/shared/settings/form'
import { SettingsForm } from '@/shared/settings/SettingsForm'
import { toastApiError } from '@/shared/feedback/toast-error'
import { ProviderIcon } from '@/shared/icons'
import { suggestProviderName } from './provider-presets'
import { isLocalEndpoint } from './endpoint'
import { matchFieldErrors, type FieldErrors } from './field-errors'
import { appliedCatalogRefresh } from './useProviderModelCatalog'
import { useProviderViewActive } from './useProviderViewActive'

const CUSTOM_PRESET_ID = 'custom'

export interface AddProviderDialogProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly providers?: readonly { readonly name?: string }[]
  readonly sources: readonly ModelSource[]
}

function sourcePresetId(source: string): string {
  return `source:${source}`
}

interface AddProviderFormState {
  readonly presetId: string
  readonly name: string
  readonly apiKey: string
  readonly baseUrl: string
  readonly clientType: string
  readonly autoImport: boolean
}

function isAddProviderDirty(
  current: AddProviderFormState,
  baseline: AddProviderFormState,
): boolean {
  return (
    current.presetId !== baseline.presetId
    || current.name !== baseline.name
    || current.apiKey !== baseline.apiKey
    || current.baseUrl !== baseline.baseUrl
    || current.clientType !== baseline.clientType
    || current.autoImport !== baseline.autoImport
  )
}

function presetDraft(
  preset: ModelSource | undefined,
  providers: readonly { readonly name?: string }[],
): AddProviderFormState {
  if (!preset) {
    return {
      presetId: CUSTOM_PRESET_ID,
      name: '',
      apiKey: '',
      baseUrl: '',
      clientType: 'openai-completions',
      autoImport: false,
    }
  }

  return {
    presetId: sourcePresetId(preset.id),
    name: suggestProviderName(preset.name, providers),
    apiKey: '',
    baseUrl: preset.base_url,
    clientType: preset.client_type,
    autoImport: true,
  }
}

export function AddProviderDialog({
  open,
  onOpenChange,
  providers = [],
  sources,
}: AddProviderDialogProps) {
  const m = useMessages()
  const labels = useUiLabels()
  const createProviderMutation = useCreateProviderMutation()
  const isActive = useProviderViewActive()
  const syncProvider = useSyncProviderMutation()
  const availablePresets = [...sources].sort((a, b) => a.name.localeCompare(b.name))
  const byId = new Map(availablePresets.map(preset => [sourcePresetId(preset.id), preset]))
  function initialDraft() {
    return presetDraft(undefined, providers)
  }

  const [formState, setFormState] = useState(initialDraft)
  const [baseline, setBaseline] = useState(formState)
  const [confirmDiscardOpen, setConfirmDiscardOpen] = useState(false)
  const [submittedOnce, setSubmittedOnce] = useState(false)
  const [fieldErrors, setFieldErrors] = useState<FieldErrors>({})
  const [prevOpen, setPrevOpen] = useState(open)
  if (open !== prevOpen) {
    setPrevOpen(open)
    setConfirmDiscardOpen(false)
    if (open) {
      const next = initialDraft()
      setFormState(next)
      setBaseline(next)
      setSubmittedOnce(false)
      setFieldErrors({})
    }
  }
  const isDirty = isAddProviderDirty(formState, baseline)

  const selectedPreset = byId.get(formState.presetId) ?? null
  function renderPresetIcon(preset: ModelSource | undefined) {
    if (!preset) {
      return <Plus size={15} className="shrink-0 text-ink-3" aria-hidden="true" />
    }
    const icon = modelSourceLogo(preset)
    return (
      <ProviderIcon
        icon={icon}
        monochrome={isMonochromeLogo(icon)}
        size={16}
        className="size-4 shrink-0"
      >
        <span className="flex size-4 shrink-0 items-center justify-center text-[11px] font-medium text-ink-3">
          {(Array.from(preset.name)[0] ?? '').toUpperCase()}
        </span>
      </ProviderIcon>
    )
  }

  function toPresetOption(preset: ModelSource): SettingsOption {
    const clientLabel = CLIENT_TYPE_META[preset.client_type]?.label ?? preset.client_type
    return {
      value: sourcePresetId(preset.id),
      label: preset.name,
      trailing: clientLabel,
      group: 'preset',
      groupLabel: m.provider_presetGroupBuiltIn(),
      keywords: [clientLabel, preset.client_type, preset.source ?? preset.id],
    }
  }

  const presetOptions: SettingsOption[] = !open
    ? []
    : [
        {
          value: CUSTOM_PRESET_ID,
          label: m.provider_customProvider(),
          group: 'custom',
          groupLabel: m.provider_presetGroupCustom(),
          keywords: ['custom', 'provider'],
        },
        ...availablePresets.map(toPresetOption),
      ]

  const requiresApiKey = !isLocalEndpoint(formState.baseUrl) && (!selectedPreset || modelSourceNeedsApiKey(selectedPreset))
  const nameError = !formState.name.trim() ? m.provider_nameRequired() : ''
  const clientTypeError = !formState.clientType.trim() ? m.provider_clientTypeRequired() : ''
  const apiKeyError = requiresApiKey && !formState.apiKey.trim() ? m.provider_apiKeyRequired() : ''
  const baseUrlError =
    !formState.baseUrl.trim() ? m.provider_urlRequired() : ''

  const isValid = !nameError && !clientTypeError && !apiKeyError && !baseUrlError

  function handlePresetChange(nextPresetId: string) {
    if (nextPresetId === formState.presetId) return
    setFieldErrors({})
    setFormState(presetDraft(byId.get(nextPresetId), providers))
  }

  async function handleSubmit() {
    setSubmittedOnce(true)
    setFieldErrors({})
    try {
      const created = await createProviderMutation.mutateAsync({
        body: {
          name: formState.name.trim(),
          client_type: formState.clientType,
          config: { base_url: formState.baseUrl.trim(), api_key: formState.apiKey.trim() },
        },
      })
      if (formState.autoImport && created.id && created.enable) {
        try {
          const result = appliedCatalogRefresh(await syncProvider.mutateAsync({ id: created.id }))
          if (result) {
            toast.success(m.models_importSuccess({
              created: String(result.created ?? 0),
              skipped: String(result.skipped ?? 0),
            }))
          }
        } catch (error) {
          toastApiError(error, m.models_importFailed())
        }
      }
      if (isActive()) onOpenChange(false)
    } catch (error) {
      const matched = matchFieldErrors(error, m)
      setFieldErrors(matched)
      if (Object.keys(matched).length === 0) toastApiError(error, m.common_saveFailed())
    }
  }

  const change = (key: 'name' | 'baseUrl' | 'apiKey' | 'clientType') => (value: string) => {
    setFieldErrors({})
    setFormState(previous => ({ ...previous, [key]: value }))
  }
  const secretId = `key:${formState.presetId}`
  const inputIds: Record<string, string> = {
    name: 'provider-create-name',
    [secretId]: 'provider-create-api-key',
    url: 'provider-create-base-url',
  }

  function handleDialogOpenChange(nextOpen: boolean) {
    if (!nextOpen && isDirty) {
      setConfirmDiscardOpen(true)
      return
    }
    setConfirmDiscardOpen(false)
    onOpenChange(nextOpen)
  }

  return (
    <>
      <SettingsForm
        open={open}
        onOpenChange={handleDialogOpenChange}
        title={m.provider_add()}
        sections={[
          form.section(
            form.choice('preset', m.provider_preset(), formState.presetId, presetOptions, handlePresetChange, {
              hint: m.provider_presetPlaceholder(),
              search: { placeholder: m.provider_presetSearchPlaceholder(), empty: m.provider_presetNoResults() },
            }),
            form.field('name', m.common_name(), formState.name, change('name'), {
              hint: m.common_namePlaceholder(), error: fieldErrors.name || (submittedOnce ? nameError : undefined),
            }),
            form.field(secretId, m.provider_apiKey(), formState.apiKey, change('apiKey'), {
              format: 'password', hint: m.provider_apiKeyPlaceholder(), error: fieldErrors.apiKey || (submittedOnce ? apiKeyError : undefined),
            }),
            form.field('url', m.provider_url(), formState.baseUrl, change('baseUrl'), {
              format: 'url', hint: m.provider_urlPlaceholder(), error: fieldErrors.baseUrl || (submittedOnce ? baseUrlError : undefined),
            }),
            !selectedPreset && form.choice('type', m.provider_clientType(), formState.clientType,
              LLM_CLIENT_TYPE_LIST, change('clientType'), {
                hint: m.models_clientTypePlaceholder(), error: submittedOnce ? clientTypeError : undefined,
              }),
            form.toggle('auto', m.provider_autoImport(), formState.autoImport,
              autoImport => setFormState(previous => ({ ...previous, autoImport }))),
          ),
        ]}
        submit={{ label: m.provider_add(), run: handleSubmit, disabled: !isValid }}
        web={{
          id: 'add-provider-form',
          field: id => ({ id: inputIds[id] }),
          optionIcon: (id, value) => id === 'preset' && renderPresetIcon(byId.get(value)),
        }}
      />
      <ConfirmDialog
        open={confirmDiscardOpen}
        onOpenChange={setConfirmDiscardOpen}
        title={labels.unsavedTitle}
        description={labels.unsavedDescription}
        cancelLabel={labels.unsavedCancel}
        confirmLabel={labels.unsavedConfirm}
        onConfirm={() => {
          setConfirmDiscardOpen(false)
          onOpenChange(false)
        }}
      />
    </>
  )
}
