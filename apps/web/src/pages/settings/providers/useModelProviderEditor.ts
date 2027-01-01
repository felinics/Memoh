import { useEffect, useState } from 'react'
import { toast } from 'sonner'
import {
  LLM_CLIENT_TYPE_LIST,
  apiErrorCorrelation,
  modelSourceNeedsApiKey,
  parseMemohError,
  useCreateProviderMutation,
  useDeleteProviderMutation,
  useTestProviderMutation,
  useSyncProviderMutation,
  useUpdateProviderMutation,
} from '@/data'
import { getMessages, useMessages } from '@/infra/i18n'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'
import { form, type FormInput } from '@/shared/settings/form'
import { useFormAction } from '@/shared/settings/useFormAction'
import {
  asProviderTestProbeResult,
  extractUpstreamError,
  type ProviderRecord,
  type ProviderTestProbeResult,
} from './gallery-sections'
import type { ModelsDetailViewProps } from './ModelsDetailView'
import { isLocalEndpoint } from './endpoint'
import { useProviderDraft } from './useProviderDraft'
import { matchFieldErrors, type FieldErrors } from './field-errors'
import { appliedCatalogRefresh } from './useProviderModelCatalog'
import { useProviderViewActive } from './useProviderViewActive'
import type { ProviderInput, ProviderUpdate } from '@/data/chat/provider-api'

export function useModelProviderEditor({
  provider, onProviderChange, onMaterialized, onDeleted, onDirtyChange,
}: ModelsDetailViewProps) {
  const m = useMessages()
  const isActive = useProviderViewActive()
  const create = useCreateProviderMutation()
  const update = useUpdateProviderMutation()
  const remove = useDeleteProviderMutation()
  const syncProvider = useSyncProviderMutation()
  const { pending, run } = useFormAction<'save' | 'enable' | 'delete'>()
  const [fieldErrors, setFieldErrors] = useState<FieldErrors>({})
  const editLoading = pending !== null || create.isPending || update.isPending

  async function createRecord(body: ProviderInput) {
    const created = await create.mutateAsync({ body })
    if (!created.id) throw new Error('provider creation returned no id')
    if (isActive()) onMaterialized(created)
    if (!created.enable || body.enable === false) return true
    try {
      return Boolean(appliedCatalogRefresh(await syncProvider.mutateAsync({ id: created.id })))
    } catch (error) {
      if (isActive()) toastApiError(error, m.models_importFailed())
      return false
    }
  }

  async function updateRecord(id: string, body: ProviderUpdate) {
    const saved = await update.mutateAsync({ id, body })
    if (isActive()) onProviderChange(saved)
  }

  function reportSaveError(error: unknown) {
    const matched = matchFieldErrors(error, m)
    setFieldErrors(matched)
    if (Object.keys(matched).length === 0) toastApiError(error, m.common_saveFailed())
  }

  async function saveProvider(payload: ProviderInput) {
    setFieldErrors({})
    try {
      let imported = true
      const saved = await run('save', async () => {
        if (!provider.id) {
          imported = await createRecord(payload)
        } else {
          await updateRecord(provider.id, payload)
        }
      })
      return saved && imported
    } catch (error) {
      if (isActive()) reportSaveError(error)
      return false
    }
  }

  const manual = useModelConfiguration({
    provider, editLoading, isActive, saveProvider, onDirtyChange, fieldErrors, setFieldErrors,
  })

  async function toggleEnable(next: boolean) {
    if (next && !provider.id && manual.validationError) {
      toast.error(manual.validationError)
      return
    }
    onProviderChange({ ...provider, enable: next })
    try {
      if (provider.id) await updateRecord(provider.id, { enable: next })
      else await createRecord({ ...manual.draftPayload(), enable: next })
    } catch (error) {
      if (!isActive()) return
      if (provider.id || next) onProviderChange(provider)
      reportSaveError(error)
    }
  }

  async function deleteProvider() {
    if (!provider.id) return
    try {
      await remove.mutateAsync({ id: provider.id })
      if (!isActive()) return
      toast.success(m.common_deleteSuccess())
      onDeleted()
    } catch (error) {
      toastApiError(error, m.common_deleteFailed())
    }
  }

  return {
    state: {
      configuration: manual.configuration,
    },
    editLoading,
    onToggle: (next: boolean) => run('enable', () => toggleEnable(next)),
    onDelete: () => run('delete', deleteProvider),
  }
}

export type ProviderFormState = ReturnType<typeof useModelProviderEditor>['state']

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
    },
  }
}

interface ConfigurationOptions {
  provider: ProviderRecord
  editLoading: boolean
  isActive: () => boolean
  saveProvider: (payload: ProviderInput) => Promise<boolean>
  onDirtyChange?: (dirty: boolean) => void
  fieldErrors: FieldErrors
  setFieldErrors: (errors: FieldErrors) => void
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
  provider, editLoading, isActive, saveProvider, onDirtyChange, fieldErrors, setFieldErrors,
}: ConfigurationOptions) {
  const m = useMessages()
  const testProviderMutation = useTestProviderMutation()
  const [testState, setTestState] = useState<TestState>(EMPTY_TEST_STATE)
  const isDraft = !provider.id
  const draft = useProviderDraft(provider.id ?? '', valuesFromProvider(provider))
  const { name, config: fields, baseline } = draft
  const hasStoredKey = provider.config?.has_secret === true
  const catalogEntry = provider.source
  const requiresApiKey = !isLocalEndpoint(fields.baseUrl) && provider.config?.no_auth !== true && (!catalogEntry || modelSourceNeedsApiKey(catalogEntry))

  const nameError = !name.trim() ? m.provider_nameRequired() : undefined
  const clientTypeError = !fields.clientType.trim() ? m.provider_clientTypeRequired() : undefined
  const baseUrlError = !fields.baseUrl.trim() ? m.provider_urlRequired() : undefined
  const apiKeyError = requiresApiKey && !fields.apiKey.trim() && !hasStoredKey ? m.provider_apiKeyRequired() : undefined
  const validationError = nameError || clientTypeError || baseUrlError || apiKeyError

  const hasChanges = name !== baseline.name
    || fields.clientType !== baseline.config.clientType
    || fields.baseUrl !== baseline.config.baseUrl
    || Boolean(fields.apiKey.trim())
  useEffect(() => {
    onDirtyChange?.(hasChanges)
  }, [hasChanges, onDirtyChange])

  function draftPayload(): ProviderInput {
    const config: ProviderInput['config'] = { base_url: fields.baseUrl.trim() }
    if (fields.apiKey.trim()) config.api_key = fields.apiKey.trim()
    return {
      name: name.trim(), client_type: fields.clientType, config,
      ...(isDraft ? { enable: provider.enable ?? true } : {}),
    }
  }

  function updateEndpoint(key: 'clientType' | 'baseUrl' | 'apiKey', value: string) {
    draft.setField(key, value)
    setFieldErrors({})
    setTestState(EMPTY_TEST_STATE)
  }

  const saveDisabled = editLoading || (!isDraft && !hasChanges) || Boolean(validationError)
  const testDisabled = !provider.id || provider.enable === false || hasChanges || editLoading || testState.loading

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
          error: getMessages().errors_llmrequests_upstream_failed(),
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
    const disabled = editLoading
    const showErrors = hasChanges || !isDraft
    const inputs: FormInput[] = [
      form.field('name', m.common_name(), name, value => {
        draft.setName(value)
        setFieldErrors({})
      }, {
        disabled, hint: m.common_namePlaceholder(), error: fieldErrors.name ?? (showErrors ? nameError : undefined),
      }),
      form.choice('type', m.provider_clientType(), fields.clientType, LLM_CLIENT_TYPE_LIST,
        value => updateEndpoint('clientType', value), {
          disabled, hint: m.models_clientTypePlaceholder(), error: showErrors ? clientTypeError : undefined,
        }),
      form.field('url', m.provider_url(), fields.baseUrl, value => updateEndpoint('baseUrl', value), {
        disabled, format: 'url', hint: m.provider_urlPlaceholder(), error: fieldErrors.baseUrl ?? (showErrors ? baseUrlError : undefined),
      }),
      form.field('key', m.provider_apiKey(), fields.apiKey, value => updateEndpoint('apiKey', value), {
        disabled, format: 'password', hint: hasStoredKey ? '••••••••' : m.provider_apiKeyPlaceholder(),
        error: fieldErrors.apiKey ?? (showErrors ? apiKeyError : undefined),
      }),
    ]
    const notice = provider.id && hasChanges ? m.provider_saveBeforeTest() : undefined
    return {
      title: m.provider_configurationTitle(), fields: inputs, notice, testState, testStatus,
      test: { label: m.provider_testConnection(), run: handleRunTest, disabled: testDisabled },
      save: { label: m.provider_saveChanges(), run: handleSubmit, disabled: saveDisabled },
      saving: editLoading,
    }
  }

  return {
    draftPayload,
    validationError,
    configuration: configuration(),
  }
}
