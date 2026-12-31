import {
  Button,
  ConfirmDialog,
  Dialog,
  DialogBody,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  useUiLabels,
} from '@memohai/ui'
import { Plus } from 'lucide-react'
import { useState } from 'react'
import { toast } from 'sonner'
import {
  CLIENT_TYPE_META,
  LLM_CLIENT_TYPE_LIST,
  TEMPLATE_SOURCES,
  findModelSource,
  groupModelSources,
  importsModelsOnCreate,
  isManagedOAuthClientType,
  isMonochromeLogo,
  modelSourceLogo,
  modelSourceLogoForKey,
  modelSourceNeedsApiKey,
  providerSourceMetadata,
  subscriptionForProvider,
  suggestedModelCompatibilities,
  templateConfigFields,
  templateDefaultConfig,
  useCreateProviderFromTemplateMutation,
  useCreateProviderMutation,
  type ModelSource,
  type ProviderTemplateDomain,
  type useProviderTemplatesQuery,
} from '@/data'
import { type Messages, useMessages } from '@/infra/i18n'
import { form, type SettingsOption } from '@/shared/settings/form'
import { SettingsForm } from '@/shared/settings/SettingsForm'
import { NativePanel, settings, useNativePanel } from '@/shared/settings/native-panel'
import { toastApiError } from '@/shared/feedback/toast-error'
import { ProviderIcon } from '@/shared/icons'
import type { ProviderRecord, ProviderTemplateRecord } from './gallery-sections'
import { PROVIDER_PRESETS, suggestProviderName, type ProviderPreset } from './provider-presets'
import { isLocalEndpoint } from './endpoint'
import { appliedCatalogRefresh, useProviderModelCatalog } from './useProviderModelCatalog'
import { useProviderViewActive } from './useProviderViewActive'

type SelectablePreset = ProviderPreset & {
  readonly templateId?: string
  readonly templateFieldKeys?: readonly string[]
  readonly modelSource?: string
}

const CUSTOM_PRESET_ID = 'custom'

export interface AddProviderDialogProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly providers?: readonly { readonly name?: string }[]
  readonly presetDomain?: ProviderTemplateDomain
  readonly templates?: readonly ProviderTemplateRecord[]
  readonly initialTemplateId?: string
  readonly sources?: readonly ModelSource[]
  readonly importModels?: (
    providerId: string,
    defaultCompatibilities?: string[],
  ) => Promise<{ created?: number; skipped?: number } | null | undefined>
  readonly onCreated?: (provider: ProviderRecord) => void
}

function sourcePresetId(source: string): string {
  return `source:${source}`
}

function buildAvailablePresets(params: {
  readonly presetDomain: ProviderTemplateDomain
  readonly templates?: readonly ProviderTemplateRecord[]
  readonly sources?: readonly ModelSource[]
}): SelectablePreset[] {
  const { presetDomain, templates, sources } = params
  const domainTemplates = (templates ?? []).filter(
    (template) => Boolean(template.id) && template.domain === presetDomain,
  )

  function toTemplatePreset(template: ProviderTemplateRecord): SelectablePreset {
    const uiPreset = PROVIDER_PRESETS.find((preset) => preset.source === template.source)
    const fields = templateConfigFields(template)
    const defaults = templateDefaultConfig(template)
    const apiKeyField = fields.find((field) => field.key === 'api_key')
    const baseUrlField = fields.find((field) => field.key === 'base_url')
    return {
      id: template.id ?? '',
      templateId: template.id,
      name: template.name ?? template.key ?? '',
      registryName: uiPreset?.registryName,
      clientType: template.driver ?? uiPreset?.clientType ?? '',
      baseUrl:
        typeof defaults.base_url === 'string'
          ? defaults.base_url
          : (uiPreset?.baseUrl ?? ''),
      icon:
        presetDomain === 'llm'
          ? modelSourceLogoForKey(template.key ?? '')
          : (template.icon ?? uiPreset?.icon),
      source: template.source ?? uiPreset?.source ?? '',
      requiresApiKey: apiKeyField?.required ?? false,
      requiresBaseUrl: baseUrlField?.required ?? false,
      templateFieldKeys: fields.map((field) => field.key),
      domain: presetDomain,
    }
  }

  if (sources) {
    const keptTemplates = domainTemplates.filter(
      (template) => !TEMPLATE_SOURCES[template.key ?? ''],
    )
    const sourcePresets: SelectablePreset[] = sources.map((item) => ({
      id: sourcePresetId(item.id),
      name: item.name,
      clientType: item.client_type,
      baseUrl: item.base_url,
      icon: modelSourceLogo(item),
      source: item.source ?? item.id,
      modelSource: item.id,
      requiresApiKey: modelSourceNeedsApiKey(item),
      requiresBaseUrl: true,
      domain: 'llm',
    }))
    return [...keptTemplates.map(toTemplatePreset), ...sourcePresets].sort((a, b) =>
      a.name.localeCompare(b.name),
    )
  }

  if (templates) {
    return domainTemplates.map(toTemplatePreset)
  }

  return PROVIDER_PRESETS.filter((preset) => (preset.domain ?? 'llm') === presetDomain).map(
    (preset) =>
      presetDomain === 'llm'
        ? { ...preset, icon: modelSourceLogoForKey(preset.id) }
        : preset,
  )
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
  preset: SelectablePreset | undefined,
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
    presetId: preset.id,
    name: suggestProviderName(preset.name, providers),
    apiKey: '',
    baseUrl: preset.baseUrl,
    clientType: preset.clientType,
    autoImport: true,
  }
}

async function submitAddProvider(params: {
  readonly isActive: () => boolean
  readonly formState: AddProviderFormState
  readonly selectedPreset: SelectablePreset | null
  readonly presetDomain: ProviderTemplateDomain
  readonly showBaseUrl: boolean
  readonly showApiKey: boolean
  readonly createFromTemplate: (input: {
    readonly body: {
      readonly template_id: string
      readonly domain: ProviderTemplateDomain
      readonly name: string
      readonly config: Record<string, unknown>
    }
  }) => Promise<unknown>
  readonly createProvider: (input: {
    readonly body: {
      readonly name: string
      readonly client_type: string
      readonly config: Record<string, unknown>
      readonly icon?: string
      readonly metadata?: Record<string, unknown>
    }
  }) => Promise<unknown>
  readonly importModels?: AddProviderDialogProps['importModels']
  readonly importProviderModels: (
    provider: ProviderRecord,
  ) => Promise<{ created?: number; skipped?: number } | null | undefined>
  readonly syncProviderModelCatalog: (
    providerId: string,
    defaultCompatibilities?: string[],
  ) => Promise<{ created?: number; skipped?: number } | null | undefined>
  readonly onCreated?: (provider: ProviderRecord) => void
  readonly onClose: () => void
}, m: Messages) {
  const { formState, selectedPreset, presetDomain, showBaseUrl, showApiKey } = params
  try {
    const config: Record<string, unknown> = {}
    if (showBaseUrl && formState.baseUrl.trim()) {
      config.base_url = formState.baseUrl.trim()
    }
    if (showApiKey && formState.apiKey.trim() && formState.clientType !== 'github-copilot') {
      config.api_key = formState.apiKey.trim()
    }

    const preset = selectedPreset
    const subscription = preset
      ? undefined
      : subscriptionForProvider(formState.clientType, config.base_url)

    let createdRaw: unknown
    if (preset?.templateId) {
      createdRaw = await params.createFromTemplate({
        body: {
          template_id: preset.templateId,
          domain: presetDomain,
          name: formState.name.trim(),
          config,
        },
      })
    } else {
      const body: {
        name: string
        client_type: string
        config: Record<string, unknown>
        icon?: string
        metadata?: Record<string, unknown>
      } = {
        name: formState.name.trim(),
        client_type: formState.clientType,
        config,
      }

      if (subscription) {
        body.icon = modelSourceLogo(subscription)
        body.metadata = providerSourceMetadata(subscription)
      }
      if (preset) {
        if (preset.icon) {
          body.icon = preset.icon
        }
        const entry = preset.modelSource ? findModelSource(preset.modelSource) : undefined
        body.metadata = entry
          ? providerSourceMetadata(entry)
          : {
              preset: {
                id: preset.id,
                source: preset.source,
              },
            }
      }

      createdRaw = await params.createProvider({ body })
    }

    const created =
      createdRaw && typeof createdRaw === 'object' && !Array.isArray(createdRaw)
        ? (createdRaw as ProviderRecord)
        : undefined

    if (formState.autoImport && created?.id && created.enable !== false && importsModelsOnCreate(formState.clientType)) {
      try {
        const importResult =
          preset?.modelSource || subscription
            ? await params.importProviderModels(created)
            : params.importModels
              ? await params.importModels(
                  created.id,
                  preset ? undefined : suggestedModelCompatibilities(formState.clientType),
                )
              : await params.syncProviderModelCatalog(
                  created.id,
                  preset ? undefined : suggestedModelCompatibilities(formState.clientType),
                )
        if (importResult) {
          toast.success(
            m.models_importSuccess({
              created: String(importResult.created ?? 0),
              skipped: String(importResult.skipped ?? 0),
            }),
          )
        }
      } catch (error) {
        toastApiError(error, m.models_importFailed())
      }
    }

    if (!params.isActive()) return
    if (created) {
      params.onCreated?.(created)
    }
    params.onClose()
  } catch (error) {
    toastApiError(error, m.common_saveFailed())
  }
}

type MediaProviderProps = Omit<AddProviderDialogProps, 'sources' | 'templates' | 'presetDomain'> & {
  presetDomain: Exclude<ProviderTemplateDomain, 'llm'>
  query: ReturnType<typeof useProviderTemplatesQuery>
}

// A speech, transcription or video provider needs a server template. Mounting
// the custom LLM form before the catalog resolves would select the wrong API.
export function MediaProviderDialog({ query, ...props }: MediaProviderProps) {
  const m = useMessages()
  const native = useNativePanel()
  if (query.data?.some(template => template.id && template.domain === props.presetDomain)) {
    return <AddProviderDialog {...props} templates={query.data} />
  }
  if (!props.open) return null
  const loading = query.isFetching
  const message = loading ? m.common_loading() : query.isError ? m.common_loadFailed() : m.provider_noTemplates()
  const retry = () => void query.refetch()
  if (native) {
    return (
      <NativePanel
        name={`providers/add/${props.presetDomain}`}
        title={m.provider_add()}
        onBack={() => props.onOpenChange(false)}
        loading={loading}
        groups={[settings.group(undefined, settings.info(message),
          !loading && settings.action('retry', m.common_retry(), retry))]}
      />
    )
  }
  return (
    <Dialog open onOpenChange={props.onOpenChange}>
      <DialogContent size="md" showClose>
        <DialogHeader><DialogTitle>{m.provider_add()}</DialogTitle></DialogHeader>
        <DialogBody>{message}</DialogBody>
        {!loading && <DialogFooter><Button onClick={retry}>{m.common_retry()}</Button></DialogFooter>}
      </DialogContent>
    </Dialog>
  )
}

export function AddProviderDialog({
  open,
  onOpenChange,
  providers = [],
  presetDomain = 'llm',
  templates,
  initialTemplateId,
  sources,
  importModels,
  onCreated,
}: AddProviderDialogProps) {
  const m = useMessages()
  const labels = useUiLabels()
  const createProviderMutation = useCreateProviderMutation()
  const isActive = useProviderViewActive()
  const createFromTemplateMutation = useCreateProviderFromTemplateMutation()
  const { importProviderModels, syncProviderModelCatalog } = useProviderModelCatalog()

  const availablePresets = buildAvailablePresets({ presetDomain, templates, sources })
  const byId = new Map(availablePresets.map(preset => [preset.id, preset]))
  function initialDraft() {
    const initial = initialTemplateId ? availablePresets.find(preset => preset.templateId === initialTemplateId) : undefined
    return presetDraft(initial ?? (presetDomain === 'llm' ? undefined : availablePresets[0]), providers)
  }

  const [formState, setFormState] = useState(initialDraft)
  const [baseline, setBaseline] = useState(formState)
  const [confirmDiscardOpen, setConfirmDiscardOpen] = useState(false)
  const [submittedOnce, setSubmittedOnce] = useState(false)
  const [prevOpen, setPrevOpen] = useState(open)
  if (open !== prevOpen) {
    setPrevOpen(open)
    setConfirmDiscardOpen(false)
    if (open) {
      const next = initialDraft()
      setFormState(next)
      setBaseline(next)
      setSubmittedOnce(false)
    }
  }
  const isDirty = isAddProviderDirty(formState, baseline)

  const selectedPreset = byId.get(formState.presetId) ?? null
  const subscriptionOrder = new Map(
    groupModelSources(sources ?? []).subscriptions.map((item, idx) => [item.id, idx]),
  )
  const subscriptionPresets: SelectablePreset[] = []
  const builtInPresets: SelectablePreset[] = []
  for (const preset of availablePresets) {
    if (preset.modelSource && subscriptionOrder.has(preset.modelSource)) {
      subscriptionPresets.push(preset)
    } else {
      builtInPresets.push(preset)
    }
  }
  subscriptionPresets.sort(
    (a, b) =>
      (subscriptionOrder.get(a.modelSource ?? '') ?? 0)
      - (subscriptionOrder.get(b.modelSource ?? '') ?? 0),
  )

  function renderPresetIcon(preset: SelectablePreset | null) {
    if (!preset) {
      return <Plus size={15} className="shrink-0 text-ink-3" aria-hidden="true" />
    }
    if (preset.icon) {
      return (
        <ProviderIcon
          icon={preset.icon}
          monochrome={isMonochromeLogo(preset.icon)}
          size={16}
          className="size-4 shrink-0"
        >
          <span className="flex size-4 shrink-0 items-center justify-center text-[11px] font-medium text-ink-3">
            {(Array.from(preset.name)[0] ?? '').toUpperCase()}
          </span>
        </ProviderIcon>
      )
    }
    return (
      <span className="flex size-4 shrink-0 items-center justify-center text-[11px] font-medium text-ink-3">
        {(Array.from(preset.name)[0] ?? '').toUpperCase()}
      </span>
    )
  }

  function toPresetOption(
    preset: SelectablePreset,
    group: string,
    groupLabel: string,
  ): SettingsOption {
    const clientLabel = CLIENT_TYPE_META[preset.clientType]?.label ?? preset.clientType
    return {
      value: preset.id,
      label: preset.name,
      trailing: clientLabel,
      group,
      groupLabel,
      keywords: [clientLabel, preset.clientType, preset.registryName ?? '', preset.source],
    }
  }

  const presetOptions: SettingsOption[] = !open
    ? []
    : [
        ...(presetDomain === 'llm'
          ? [
              {
                value: CUSTOM_PRESET_ID,
                label: m.provider_customProvider(),
                group: 'custom',
                groupLabel: m.provider_presetGroupCustom(),
                keywords: ['custom', 'provider'],
              },
            ]
          : []),
        ...subscriptionPresets.map((preset) =>
          toPresetOption(preset, 'subscriptions', m.provider_presetGroupSubscriptions()),
        ),
        ...builtInPresets.map((preset) =>
          toPresetOption(preset, 'preset', m.provider_presetGroupBuiltIn()),
        ),
      ]

  const clientTypeOptions = LLM_CLIENT_TYPE_LIST.map((ct) => ({
    value: ct.value,
    label: ct.label,
  }))

  const isOAuth = isManagedOAuthClientType(formState.clientType)
  const showApiKey =
    !isOAuth
    && (!selectedPreset?.templateId || selectedPreset.templateFieldKeys?.includes('api_key') === true)
  const showBaseUrl =
    formState.clientType !== 'github-copilot'
    && (!selectedPreset?.templateId || selectedPreset.templateFieldKeys?.includes('base_url') === true)
  const showAutoImport = importsModelsOnCreate(formState.clientType)

  const requiresApiKey = showApiKey && !isLocalEndpoint(formState.baseUrl) && selectedPreset?.requiresApiKey !== false
  const requiresBaseUrl = showBaseUrl && selectedPreset?.requiresBaseUrl !== false

  const nameError = !formState.name.trim() ? m.provider_nameRequired() : ''
  const clientTypeError = !formState.clientType.trim() ? m.provider_clientTypeRequired() : ''
  const apiKeyError = requiresApiKey && !formState.apiKey.trim() ? m.provider_apiKeyRequired() : ''
  const baseUrlError =
    requiresBaseUrl && !formState.baseUrl.trim() ? m.provider_urlRequired() : ''

  const isValid = (presetDomain === 'llm' || Boolean(selectedPreset?.templateId))
    && !nameError && !clientTypeError && !apiKeyError && !baseUrlError

  function handlePresetChange(nextPresetId: string) {
    if (nextPresetId === formState.presetId) return
    setFormState(presetDraft(byId.get(nextPresetId), providers))
  }

  function handleClientTypeChange(nextClientType: string) {
    setFormState((prev) => {
      let nextBaseUrl = prev.baseUrl
      if (nextClientType === 'openai-codex' && !nextBaseUrl) {
        nextBaseUrl = 'https://chatgpt.com/backend-api'
      } else if (nextClientType === 'github-copilot') {
        nextBaseUrl = ''
      }
      return {
        ...prev,
        clientType: nextClientType,
        baseUrl: nextBaseUrl,
      }
    })
  }

  async function handleSubmit() {
    setSubmittedOnce(true)
    await submitAddProvider({
      isActive,
      formState,
      selectedPreset,
      presetDomain,
      showBaseUrl,
      showApiKey,
      createFromTemplate: (input) => createFromTemplateMutation.mutateAsync(input),
      createProvider: (input) => createProviderMutation.mutateAsync(input),
      importModels,
      importProviderModels: async provider => appliedCatalogRefresh(await importProviderModels(provider)),
      syncProviderModelCatalog: async (id, compatibilities) =>
        appliedCatalogRefresh(await syncProviderModelCatalog(id, compatibilities)),
      onCreated,
      onClose: () => onOpenChange(false),
    }, m)
  }

  const change = (key: 'name' | 'baseUrl' | 'apiKey') => (value: string) =>
    setFormState(previous => ({ ...previous, [key]: value }))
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
        name={`providers/add/${presetDomain}`}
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
              hint: m.common_namePlaceholder(), error: submittedOnce ? nameError : undefined,
            }),
            showApiKey && form.field(secretId, m.provider_apiKey(), formState.apiKey, change('apiKey'), {
              format: 'password', hint: m.provider_apiKeyPlaceholder(), error: submittedOnce ? apiKeyError : undefined,
            }),
            isOAuth && form.info(formState.clientType === 'github-copilot'
              ? m.provider_oauth_githubCreateHint() : m.provider_oauth_openaiCreateHint()),
            showBaseUrl && form.field('url', m.provider_url(), formState.baseUrl, change('baseUrl'), {
              format: 'url', hint: m.provider_urlPlaceholder(), error: submittedOnce ? baseUrlError : undefined,
            }),
            !selectedPreset && form.choice('type', m.provider_clientType(), formState.clientType,
              clientTypeOptions, handleClientTypeChange, {
                hint: m.models_clientTypePlaceholder(), error: submittedOnce ? clientTypeError : undefined,
              }),
            showAutoImport && form.toggle('auto', m.provider_autoImport(), formState.autoImport,
              autoImport => setFormState(previous => ({ ...previous, autoImport }))),
          ),
        ]}
        submit={{ id: 'create', label: m.provider_add(), run: handleSubmit, disabled: !isValid }}
        web={{
          id: 'add-provider-form',
          field: id => ({ id: inputIds[id] }),
          optionIcon: (id, value) => id === 'preset' && renderPresetIcon(byId.get(value) ?? null),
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
