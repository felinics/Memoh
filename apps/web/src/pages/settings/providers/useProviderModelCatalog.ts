import { toast } from 'sonner'
import {
  CatalogRefreshStatus,
  type CatalogRefreshResult,
  providerSource,
  suggestedModelCompatibilities,
  useImportProviderCatalogModelsMutation,
  useImportProviderModelsMutation,
} from '@/data'
import { getMessages } from '@/infra/i18n'

export function appliedCatalogRefresh(result: CatalogRefreshResult) {
  if (result.status === CatalogRefreshStatus.APPLIED) return result
  const m = getMessages()
  toast.warning(result.status === CatalogRefreshStatus.TAKEOVER_REQUIRED
    ? m.models_catalogTakeoverRequired()
    : m.models_catalogNotApplied())
  return undefined
}

interface ImportableProvider {
  readonly id?: string
  readonly client_type?: string
  readonly metadata?: Record<string, unknown>
}

export function useProviderModelCatalog() {
  const importEndpointMutation = useImportProviderModelsMutation()
  const importCatalogMutation = useImportProviderCatalogModelsMutation()

  async function syncProviderModelCatalog(
    providerId: string,
    defaultCompatibilities?: string[],
    catalogOptions?: { readonly skipModelIds?: string[] },
  ) {
    return catalogOptions
      ? importCatalogMutation.mutateAsync({
          id: providerId,
          body: {
            ...(catalogOptions.skipModelIds && catalogOptions.skipModelIds.length > 0
              ? { skip_model_ids: catalogOptions.skipModelIds }
              : {}),
          },
        })
      : importEndpointMutation.mutateAsync({
          id: providerId,
          body: defaultCompatibilities ? { default_compatibilities: defaultCompatibilities } : {},
        })
  }

  async function importProviderModels(
    provider: ImportableProvider,
    options: { readonly fromEndpoint?: boolean; readonly skipModelIds?: string[] } = {},
  ) {
    if (!provider.id) {
      throw new Error('provider is missing')
    }
    const source = providerSource(provider)
    if (source && !options.fromEndpoint) {
      return syncProviderModelCatalog(provider.id, undefined, {
        skipModelIds: options.skipModelIds,
      })
    }
    return syncProviderModelCatalog(
      provider.id,
      source ? undefined : suggestedModelCompatibilities(provider.client_type),
    )
  }

  return {
    syncProviderModelCatalog,
    importProviderModels,
    isPending: importEndpointMutation.isPending || importCatalogMutation.isPending,
  }
}
