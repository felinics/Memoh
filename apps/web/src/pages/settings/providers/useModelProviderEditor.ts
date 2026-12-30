import { workspaceExtensions } from '@/data/edition-extensions'
import { useEffect, useRef, useState } from 'react'
import { toast } from 'sonner'
import {
  MANUAL_LLM_CLIENT_TYPE_LIST,
  apiErrorCorrelation,
  isManagedOAuthClientType,
  modelSourceNeedsApiKey,
  parseMemohError,
  providerCatalogEntry,
  providerSource,
  useCreateProviderMutation,
  useDeleteProviderMutation,
  UserFacingError,
  useTestProviderMutation,
  useUpdateProviderMutation,
} from '@/data'
import { getMessages, useMessages } from '@/infra/i18n'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'
import { form, type FormInput } from '@/shared/settings/form'
import { useFormAction } from '@/shared/settings/useFormAction'
import {
  asProviderTestProbeResult,
  extractUpstreamError,
  resolveProbeFailureText,
  type ProviderRecord,
  type ProviderTestProbeResult,
} from './gallery-sections'
import type { ModelsDetailViewProps } from './ModelsDetailView'
import { useProviderAuthorization } from './useProviderAuthorization'
import { useProviderDraft } from './useProviderDraft'
import { useProviderModelCatalog } from './useProviderModelCatalog'
import { useProviderViewActive } from './useProviderViewActive'

type ProviderWrite = Pick<ProviderRecord, 'name' | 'client_type' | 'config' | 'metadata' | 'enable'>

export function useModelProviderEditor({
  provider, onProviderChange, onMaterialized, onDeleted, onDirtyChange,
}: ModelsDetailViewProps) {
  const m = useMessages()
  const isActive = useProviderViewActive()
  const create = useCreateProviderMutation()
  const update = useUpdateProviderMutation()
  const remove = useDeleteProviderMutation()
  const { importProviderModels, syncProviderModelCatalog } = useProviderModelCatalog()
  const { pending, run } = useFormAction<'save' | 'enable' | 'delete'>()
  const [unfinished, setUnfinished] = useState<{ id: string; importAfterCreate: boolean }>()
  const pendingDisable = unfinished?.id === provider.id ? unfinished : undefined
  const editLoading = pending !== null || create.isPending || update.isPending
  const source = providerSource(provider)
  const oauth = isManagedOAuthClientType(provider.client_type)
  const creating = useRef<Promise<ProviderRecord> | null>(null)
  const catalog = useRef<{ ready: Promise<ProviderRecord | null>; added: string[] } | null>(null)

  async function importModels(record: ProviderRecord, skipModelIds?: string[]) {
    try {
      await importProviderModels(record, skipModelIds ? { skipModelIds } : undefined)
    } catch (error) {
      if (isActive()) toastApiError(error, m.models_importFailed())
    }
  }

  async function createRecord(data: ProviderWrite, enable: boolean, importAfterCreate: boolean) {
    const created = await create.mutateAsync({
      body: {
        name: data.name ?? provider.name ?? '',
        client_type: data.client_type ?? provider.client_type ?? '',
        config: data.config ?? provider.config ?? {},
        metadata: data.metadata ?? provider.metadata ?? {},
        ...(provider.icon ? { icon: provider.icon } : {}),
      },
    })

    if (!created.id) throw new Error('provider creation returned no id')

    if (isActive()) onMaterialized(created)
    let result = created
    // The API creates enabled records. Once the ID exists, a retry must target
    // that record, even when the second request failed.
    if (!enable) {
      try {
        result = await update.mutateAsync({ id: created.id, body: { enable: false } })
      } catch (cause) {
        if (isActive()) setUnfinished({ id: created.id, importAfterCreate })
        throw new UserFacingError(importAfterCreate ? m.provider_disableIncomplete() : m.provider_disableRetry(), { cause })
      }
      if (isActive()) onProviderChange(result)
    }
    if (importAfterCreate) await importModels(result)
    return result
  }

  // Adding a model, authorizing and saving can all materialize the same source.
  async function materialize(data: ProviderWrite, enable: boolean, importAfterCreate: boolean) {
    if (provider.id) return provider
    if (creating.current) return creating.current
    const request = createRecord(data, enable, importAfterCreate)
    creating.current = request
    try {
      return await request
    } finally {
      creating.current = null
    }
  }

  async function updateRecord(id: string, body: ProviderWrite) {
    const saved = await update.mutateAsync({ id, body })
    if (isActive()) {
      onProviderChange(saved)
      if (pendingDisable) setUnfinished(undefined)
    }
    return saved
  }

  async function updateAndImport(id: string, body: ProviderWrite) {
    const saved = await updateRecord(id, body)
    if (pendingDisable?.importAfterCreate && isActive()) await importModels(saved)
  }

  async function saveProvider(payload: ProviderWrite) {
    try {
      return await run('save', async () => {
        if (!provider.id) {
          await materialize(payload, payload.enable !== false, true)
        } else {
          await updateAndImport(provider.id, payload)
        }
      })
    } catch (error) {
      if (isActive()) toastApiError(error, m.common_saveFailed())
      return false
    }
  }

  const manual = useModelConfiguration({
    provider, editable: !oauth && !workspaceExtensions().providerManaged?.(provider), editLoading, isActive, saveProvider, onDirtyChange,
    disableNotice: pendingDisable && (pendingDisable.importAfterCreate ? m.provider_disableIncomplete() : m.provider_disableRetry()),
  })
  const authorization = useProviderAuthorization({
    provider, visible: oauth && !workspaceExtensions().providerManaged?.(provider), isActive, syncModels: syncProviderModelCatalog,
    ensureProvider: () => materialize(provider, provider.enable !== false, false),
    recovery: manual.retryDisable,
  })

  async function toggleEnable(next: boolean) {
    if (next && !provider.id && manual.validationError) {
      toast.error(manual.validationError)
      return
    }
    onProviderChange({ ...provider, enable: next })
    try {
      if (provider.id) await updateAndImport(provider.id, { enable: next })
      else await materialize(manual.draftPayload(), next, Boolean(source) || manual.canListModels)
    } catch (error) {
      if (!isActive()) return
      if (provider.id || next) onProviderChange(provider)
      toastApiError(error, m.common_saveFailed())
    }
  }

  async function deleteProvider() {
    if (!provider.id || workspaceExtensions().providerManaged?.(provider)) return
    try {
      await remove.mutateAsync({ id: provider.id })
      if (!isActive()) return
      toast.success(m.common_deleteSuccess())
      onDeleted()
    } catch (error) {
      toastApiError(error, m.common_deleteFailed())
    }
  }

  async function ensureProviderIdForModel() {
    if (provider.id && !pendingDisable) return provider.id
    // A disabled catalog source can host a manually added model before the
    // user provides credentials for discovery or activation.
    const joining = Boolean(creating.current)
    const record = pendingDisable
      ? updateRecord(pendingDisable.id, { enable: false })
      : materialize(manual.draftPayload(), provider.enable !== false, false)
    if (!joining && source) catalog.current = { ready: record.catch(() => null), added: [] }
    const created = await record
    if (!created.id) throw new Error('provider creation returned no id')
    return created.id
  }

  async function importCatalogAfterAdd() {
    const batch = catalog.current
    catalog.current = null
    const created = await batch?.ready
    if (batch && created?.id && isActive()) await importModels(created, batch.added)
  }

  return {
    state: {
      configuration: manual.configuration,
      authorization: authorization.view,
      loading: editLoading || manual.testing || authorization.busy,
    },
    // Until the default enabled state has been corrected, adding a model
    // must go through ensureProviderIdForModel again, even after a successful POST.
    modelProviderId: pendingDisable ? undefined : provider.id,
    editLoading,
    onToggle: (next: boolean) => run('enable', () => toggleEnable(next)),
    onDelete: () => run('delete', deleteProvider),
    ensureProviderIdForModel,
    onModelAdded: (id: string) => { catalog.current?.added.push(id) },
    importCatalogAfterAdd,
  }
}

export type ProviderFormState = ReturnType<typeof useModelProviderEditor>['state']

type PromptCacheTtl = '5m' | '1h' | 'off'

function supportsPromptCache(clientType: string) {
  return clientType === 'anthropic-messages'
}

function normalizeCacheTtl(value: unknown): PromptCacheTtl {
  return value === '1h' || value === 'off' ? value : '5m'
}

function valuesFromProvider(provider: ProviderRecord) {
  const clientType = provider.client_type || 'openai-completions'
  const url = provider.config?.base_url
  const baseUrl = typeof url === 'string' ? url : ''
  return {
    name: provider.name ?? '',
    config: {
      clientType,
      baseUrl,
      apiKey: '',
      promptCacheTtl: normalizeCacheTtl(provider.config?.prompt_cache_ttl),
    },
  }
}

interface ConfigurationOptions {
  provider: ProviderRecord
  editable: boolean
  editLoading: boolean
  disableNotice?: string
  isActive: () => boolean
  saveProvider: (payload: ProviderWrite) => Promise<boolean>
  onDirtyChange?: (dirty: boolean) => void
}

interface TestState {
  readonly loading: boolean
  readonly result: ProviderTestProbeResult | null
  readonly error: string
  readonly upstreamError: string
  readonly errorDetails: unknown
}

const EMPTY_TEST_STATE: TestState = {
  loading: false,
  result: null,
  error: '',
  upstreamError: '',
  errorDetails: undefined,
}

function useModelConfiguration({
  provider, editable, editLoading, disableNotice, isActive, saveProvider, onDirtyChange,
}: ConfigurationOptions) {
  const m = useMessages()
  const testProviderMutation = useTestProviderMutation()
  const [testState, setTestState] = useState<TestState>(EMPTY_TEST_STATE)
  const isDraft = !provider.id
  const draft = useProviderDraft(provider.id ?? '', valuesFromProvider(provider))
  const { name, config: fields, baseline } = draft
  const savedKey = provider.config?.api_key
  const hasStoredKey = typeof savedKey === 'string' && Boolean(savedKey.trim())
  const catalogEntry = providerCatalogEntry(provider)
  const requiresApiKey = catalogEntry ? modelSourceNeedsApiKey(catalogEntry) : true

  const nameError = !name.trim() ? m.provider_nameRequired() : undefined
  const clientTypeError = !fields.clientType.trim() ? m.provider_clientTypeRequired() : undefined
  const baseUrlError = !fields.baseUrl.trim() ? m.provider_urlRequired() : undefined
  const apiKeyError = requiresApiKey && !fields.apiKey.trim() && !hasStoredKey ? m.provider_apiKeyRequired() : undefined
  const validationError = editable ? nameError || clientTypeError || baseUrlError || apiKeyError : undefined

  const hasChanges = name !== baseline.name
    || fields.clientType !== baseline.config.clientType
    || fields.baseUrl !== baseline.config.baseUrl
    || fields.promptCacheTtl !== baseline.config.promptCacheTtl
    || Boolean(fields.apiKey.trim())
  const dirty = Boolean(disableNotice) || (editable && hasChanges)
  useEffect(() => {
    onDirtyChange?.(dirty)
  }, [dirty, onDirtyChange])

  function draftPayload(): ProviderWrite {
    if (!editable) return provider
    const config: Record<string, unknown> = { base_url: fields.baseUrl.trim() }
    if (fields.apiKey.trim()) config.api_key = fields.apiKey.trim()
    if (supportsPromptCache(fields.clientType)) config.prompt_cache_ttl = fields.promptCacheTtl
    return {
      name: name.trim(), client_type: fields.clientType, config,
      ...(isDraft ? { enable: provider.enable ?? true } : {}),
    }
  }

  function updateEndpoint(key: 'clientType' | 'baseUrl' | 'apiKey', value: string) {
    draft.setField(key, value)
    setTestState(EMPTY_TEST_STATE)
  }

  const retryDisable = disableNotice ? form.action('save', m.common_retry(), () => saveProvider({ enable: false }), {
    disabled: editLoading, description: disableNotice, tone: 'primary',
  }) : undefined
  const saveDisabled = editLoading || (!isDraft && !hasChanges) || Boolean(validationError)
  const testDisabled = !provider.id || hasChanges || editLoading || testState.loading

  async function handleSubmit() {
    if (saveDisabled) return
    if (!await saveProvider(draftPayload()) || !isActive()) return
    draft.accept({ name: name.trim(), config: { ...fields, baseUrl: fields.baseUrl.trim(), apiKey: '' } })
    toast.success(m.provider_saveSuccess())
  }

  async function handleRunTest() {
    if (!provider.id || testDisabled) return
    const request = { ...EMPTY_TEST_STATE, loading: true }
    setTestState(request)
    // Editing the endpoint or starting a new test replaces the pending state.
    // A response belongs only to the request that is still displayed.
    function finish(result: TestState) {
      setTestState(current => current === request ? result : current)
    }

    try {
      const raw = await testProviderMutation.mutateAsync({ id: provider.id })
      const probe = asProviderTestProbeResult(raw)
      if (probe?.status === 'ok') {
        finish({
          loading: false,
          result: probe,
          error: '',
          upstreamError: '',
          errorDetails: apiErrorCorrelation(raw),
        })
      } else {
        finish({
          loading: false,
          result: probe,
          error: resolveProbeFailureText(probe, 'provider', getMessages()),
          upstreamError: extractUpstreamError(probe),
          errorDetails: apiErrorCorrelation(raw),
        })
      }
    } catch (error) {
      const view = formatLocalizedApiError(error, getMessages().provider_testFailed())
      finish({
        loading: false,
        result: null,
        error: view.message,
        upstreamError: extractUpstreamError(parseMemohError(error)),
        errorDetails: error,
      })
    }
  }

  const testStatus: 'idle' | 'ok' | 'unverified' | 'error' =
    testState.result?.status === 'ok'
      ? 'ok'
      : testState.result?.status === 'unverified'
        ? 'unverified'
        : testState.error || testState.result
          ? 'error'
          : 'idle'

  function configuration() {
    if (!editable) return null
    const disabled = editLoading
    const showErrors = hasChanges || !isDraft
    const inputs: FormInput[] = [
      form.field('name', m.common_name(), name, draft.setName, {
        disabled, hint: m.common_namePlaceholder(), error: showErrors ? nameError : undefined,
      }),
      form.choice('type', m.provider_clientType(), fields.clientType, MANUAL_LLM_CLIENT_TYPE_LIST,
        value => updateEndpoint('clientType', value), {
          disabled, hint: m.models_clientTypePlaceholder(), error: showErrors ? clientTypeError : undefined,
        }),
      form.field('url', m.provider_url(), fields.baseUrl, value => updateEndpoint('baseUrl', value), {
        disabled, format: 'url', hint: m.provider_urlPlaceholder(), error: showErrors ? baseUrlError : undefined,
      }),
      form.field('key', m.provider_apiKey(), fields.apiKey, value => updateEndpoint('apiKey', value), {
        disabled, format: 'password', hint: hasStoredKey ? '••••••••' : m.provider_apiKeyPlaceholder(),
        error: showErrors ? apiKeyError : undefined,
      }),
    ]
    if (supportsPromptCache(fields.clientType)) {
      inputs.push(form.choice('ttl', m.provider_promptCache_label(), fields.promptCacheTtl, [
        { value: '5m', label: m.provider_promptCache_option5m() },
        { value: '1h', label: m.provider_promptCache_option1h() },
        { value: 'off', label: m.provider_promptCache_optionOff() },
      ] as const, value => draft.setField('promptCacheTtl', value), {
        disabled,
        description: fields.promptCacheTtl === 'off' ? m.provider_promptCache_descriptionOff() : m.provider_promptCache_description(),
      }))
    }
    const notice = provider.id && hasChanges ? m.provider_saveBeforeTest() : undefined
    return {
      title: m.provider_configurationTitle(), fields: inputs, notice, testState, testStatus,
      test: form.action('test', m.provider_testConnection(), handleRunTest, {
        disabled: testDisabled, value: testStatus === 'ok' ? '✓' : undefined,
        description: notice || [testState.error, testState.upstreamError].filter(Boolean).join('\n'),
      }),
      save: retryDisable ?? form.action('save', m.provider_saveChanges(), handleSubmit, {
        disabled: saveDisabled, tone: 'primary',
      }),
      saving: editLoading,
    }
  }

  return {
    draftPayload,
    validationError,
    retryDisable,
    canListModels: editable && (!requiresApiKey || hasStoredKey || Boolean(fields.apiKey.trim())),
    configuration: configuration(),
    testing: testState.loading,
  }
}
