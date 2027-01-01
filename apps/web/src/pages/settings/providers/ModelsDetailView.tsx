import {
  Button,
  CalloutBanner,
  InlineLoadingRow,
  SettingsSection,
} from '@memohai/ui'
import { toast } from 'sonner'
import {
  isMonochromeLogo,
  providerLogo,
  useDeleteModelMutation,
  useModelsQuery,
  useProviderModelsQuery,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'
import type { ProviderRecord } from './gallery-sections'
import { form } from '@/shared/settings/form'
import { ModelListSection, type ModelListSectionProps } from './ModelListSection'
import { ProviderFormSection } from './ProviderFormSection'
import { useModelProviderEditor } from './useModelProviderEditor'
import { ProviderHeading, type ProviderHeader } from './ProviderEditor'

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
  const deleteModelMutation = useDeleteModelMutation()

  const providerId = provider.id

  const providerModelsQuery = useProviderModelsQuery(providerId ?? '', {
    enabled: Boolean(providerId),
  })
  // New HTTP providers always start with a layered catalog.
  const layeredCatalog = !providerId || provider.layeredCatalog === true || providerModelsQuery.data?.layered === true
  const allModelsQuery = useModelsQuery({
    enabled: Boolean(providerId),
  })

  async function handleDeleteModel(modelId: string) {
    if (!modelId || layeredCatalog) return
    try {
      await deleteModelMutation.mutateAsync({ id: modelId, providerId })
      toast.success(m.common_deleteSuccess())
    } catch (error) {
      toastApiError(error, m.common_deleteFailed())
    }
  }

  const cachedProviderModels =
    providerId && Array.isArray(allModelsQuery.data)
      ? allModelsQuery.data.filter((item) => item.provider_id === providerId)
      : undefined
  const providerModels = providerModelsQuery.data?.models ?? cachedProviderModels ?? []
  const providerModelsLoading =
    Boolean(providerId)
    && providerModelsQuery.data === undefined
    && !(cachedProviderModels && cachedProviderModels.length > 0)
    && (providerModelsQuery.isLoading || (allModelsQuery.data === undefined && allModelsQuery.isLoading))
  const providerModelsFailed =
    Boolean(providerId)
    && !providerModelsLoading
    && providerModelsQuery.data === undefined
    && !(cachedProviderModels && cachedProviderModels.length > 0)
    && Boolean(providerModelsQuery.error)
  const providerModelsErrorDetail = providerModelsFailed
    ? formatLocalizedApiError(providerModelsQuery.error, m.models_loadFailed(), { m }).message
    : ''

  const modelProps: ModelListSectionProps = {
    providerId, layeredCatalog, models: providerId ? providerModels : [],
    deleteModelLoading: deleteModelMutation.isPending,
    remoteDisabled: provider.enable === false || editor.editLoading,
    clientType: provider.client_type,
    onDelete: handleDeleteModel,
  }

  const header: ProviderHeader = {
    name: provider.name ?? '',
    enable: form.toggle('enable', m.provider_enable(), provider.enable !== false, editor.onToggle,
      { disabled: editor.editLoading }),
    remove: providerId ? {
      label: m.common_delete(),
      confirmTitle: m.provider_deleteConfirm(),
      run: editor.onDelete,
      disabled: editor.editLoading,
    } : undefined,
  }

  const logo = providerLogo(provider)
  return (
    <div className="space-y-5">
      <ProviderHeading header={header} icon={logo} monochrome={isMonochromeLogo(logo)} />

      <ProviderFormSection state={editor.state} />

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
