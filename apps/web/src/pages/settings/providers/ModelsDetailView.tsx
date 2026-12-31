import {
  Button,
  CalloutBanner,
  InlineLoadingRow,
  SettingsSection,
} from '@memohai/ui'
import { toast } from 'sonner'
import {
  isManagedModelCatalogClientType,
  isMonochromeLogo,
  providerLogo,
  providerSource,
  useDeleteModelMutation,
  useModelsDevCatalog,
  useModelsQuery,
  useProviderModelsQuery,
  useSyncProviderMutation,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'
import type { ModelRecord, ProviderRecord } from './gallery-sections'
import { form } from '@/shared/settings/form'
import { settings } from '@/shared/settings/native-panel'
import { ModelListSection, type ModelListSectionProps } from './ModelListSection'
import { useNativeProvider } from './native-providers'
import { NativeProviderForm } from './NativeProviderForm'
import { ProviderFormSection } from './ProviderFormSection'
import { appliedCatalogRefresh } from './useProviderModelCatalog'
import { useModelProviderEditor } from './useModelProviderEditor'
import { nativeProviderPage, providerDelete, ProviderHeading, type ProviderHeader } from './ProviderEditor'

export interface ModelsDetailViewProps {
  readonly provider: ProviderRecord
  readonly onProviderChange: (provider: ProviderRecord) => void
  readonly onMaterialized: (provider: ProviderRecord) => void
  readonly onDeleted: () => void
  readonly onDirtyChange?: (dirty: boolean) => void
}

export function ModelsDetailView(props: ModelsDetailViewProps) {
  const { provider } = props
  const editor = useModelProviderEditor(props)
  const m = useMessages()
  const native = useNativeProvider()
  const deleteModelMutation = useDeleteModelMutation()
  const syncProviderMutation = useSyncProviderMutation()

  const providerId = provider.id
  const isManaged = provider.managed === true
  const canSyncManaged = isManaged && provider.enable !== false
  const source = providerSource(provider)
  const isSourcePreview = !providerId

  const providerModelsQuery = useProviderModelsQuery(providerId ?? '', {
    enabled: Boolean(providerId),
  })
  // New HTTP providers always start with a layered catalog.
  const layeredCatalog = isSourcePreview || provider.layeredCatalog === true || providerModelsQuery.data?.layered === true
  const allModelsQuery = useModelsQuery({
    enabled: Boolean(providerId),
  })
  const catalogQuery = useModelsDevCatalog(source, provider.client_type ?? '', {
    enabled: false,
  })

  async function syncManagedModels() {
    if (!canSyncManaged || !providerId) return
    try {
      const summary = appliedCatalogRefresh(await syncProviderMutation.mutateAsync({ id: providerId }))
      if (summary) {
        toast.success(m.models_syncSuccess({ synced: String(summary.synced), deleted: String(summary.deleted) }))
      }
    } catch (error) {
      toastApiError(error, m.models_syncFailed(), { prefixFallback: true })
    }
  }

  async function handleDeleteModel(modelId: string) {
    if (!modelId || layeredCatalog) return
    try {
      await deleteModelMutation.mutateAsync({ id: modelId, providerId })
      toast.success(m.common_deleteSuccess())
    } catch (error) {
      toastApiError(error, m.common_deleteFailed())
    }
  }

  const previewModels: ModelRecord[] = (catalogQuery.data?.models ?? []).map((item) => ({
    model_id: item.model_id,
    name: item.name,
    type: item.type,
    enable: false,
    config: item.config,
  }))

  const cachedProviderModels =
    providerId && Array.isArray(allModelsQuery.data)
      ? allModelsQuery.data.filter((item) => item.provider_id === providerId)
      : undefined
  const providerModels = providerModelsQuery.data?.models ?? cachedProviderModels ?? []
  const providerModelsLoading =
    !isSourcePreview
    && Boolean(providerId)
    && providerModelsQuery.data === undefined
    && !(cachedProviderModels && cachedProviderModels.length > 0)
    && (providerModelsQuery.isLoading || (allModelsQuery.data === undefined && allModelsQuery.isLoading))
  const providerModelsFailed =
    !isSourcePreview
    && Boolean(providerId)
    && !providerModelsLoading
    && providerModelsQuery.data === undefined
    && !(cachedProviderModels && cachedProviderModels.length > 0)
    && Boolean(providerModelsQuery.error)
  const providerModelsErrorDetail = providerModelsFailed
    ? formatLocalizedApiError(providerModelsQuery.error, m.models_loadFailed(), { m }).message
    : ''

  const displayedModels = isSourcePreview ? previewModels : providerModels
  const modelProps: ModelListSectionProps = {
    providerId, layeredCatalog, models: displayedModels, deleteModelLoading: deleteModelMutation.isPending,
    remoteDisabled: provider.enable === false || editor.editLoading,
    managed: isManaged, catalogManaged: isManagedModelCatalogClientType(provider.client_type),
    clientType: provider.client_type, syncModelsLoading: syncProviderMutation.isPending,
    preview: isSourcePreview,
    previewLoading: isSourcePreview && catalogQuery.isLoading,
    previewError: isSourcePreview && !catalogQuery.isLoading && Boolean(catalogQuery.error),
    onDelete: handleDeleteModel, onSync: () => syncManagedModels(),
  }

  const header: ProviderHeader = {
    name: provider.name ?? '',
    enable: form.toggle('enable', m.provider_enable(), provider.enable !== false, editor.onToggle,
      { disabled: editor.editLoading }),
    remove: providerId && !isManaged
      ? providerDelete(provider.name ?? '', editor.onDelete, editor.editLoading)
      : undefined,
  }
  if (native) {
    const page = nativeProviderPage(native, header)
    const models = {
      ...modelProps,
      nativeFallback: providerModelsLoading ? settings.group(m.models_title(), settings.info(m.common_loading()))
        : providerModelsFailed ? settings.group(m.models_title(),
          settings.info(m.models_loadFailed(), providerModelsErrorDetail),
          settings.action('retry', m.common_retry(), () => void providerModelsQuery.refetch(),
            { disabled: providerModelsQuery.isFetching })) : undefined,
    }
    return isManaged
      ? <ModelListSection {...models} nativePage={page} />
      : <NativeProviderForm page={page} models={models} state={editor.state} />
  }

  const logo = providerLogo(provider)
  return (
    <div className="space-y-5">
      <ProviderHeading header={header} icon={logo} monochrome={isMonochromeLogo(logo)} />

      {!isManaged && <ProviderFormSection state={editor.state} />}

      <ModelListSection
        fallback={providerModelsLoading ? (
          <SettingsSection title={m.models_title()}>
            <InlineLoadingRow surface="card-row">{m.common_loading()}</InlineLoadingRow>
          </SettingsSection>
        ) : providerModelsFailed ? (
          <SettingsSection title={m.models_title()}>
            <div className="p-3.5">
              <CalloutBanner
                tone="danger"
                title={m.models_loadFailed()}
                description={providerModelsErrorDetail || undefined}
                details={<ErrorCorrelation error={providerModelsQuery.error} compact />}
                action={
                  <Button
                    variant="secondary"
                    size="sm"
                    loading={providerModelsQuery.isFetching}
                    onClick={() => void providerModelsQuery.refetch()}
                  >
                    {m.common_retry()}
                  </Button>
                }
              />
            </div>
          </SettingsSection>
        ) : null}
        {...modelProps}
      />
    </div>
  )
}
