import { toast } from 'sonner'
import {
  providerSource,
  suggestedModelCompatibilities,
  useImportProviderCatalogModelsMutation,
  useImportProviderModelsMutation,
} from '@/data'
import { useMessages } from '@/infra/i18n'

export interface ImportModelsSummary {
  readonly created?: number
  readonly skipped?: number
  readonly updated?: number
  readonly catalog?: { readonly stale?: boolean }
}

interface ImportableProvider {
  readonly id?: string
  readonly client_type?: string
  readonly metadata?: Record<string, unknown>
}

export function useProviderModelCatalog() {
  const m = useMessages()
  const importEndpointMutation = useImportProviderModelsMutation()
  const importCatalogMutation = useImportProviderCatalogModelsMutation()

  async function syncProviderModelCatalog(
    providerId: string,
    defaultCompatibilities?: string[],
    catalogOptions?: { readonly skipModelIds?: string[] },
  ): Promise<ImportModelsSummary | undefined> {
    const raw = catalogOptions
      ? await importCatalogMutation.mutateAsync({
          id: providerId,
          body: {
            ...(catalogOptions.skipModelIds && catalogOptions.skipModelIds.length > 0
              ? { skip_model_ids: catalogOptions.skipModelIds }
              : {}),
          },
        })
      : await importEndpointMutation.mutateAsync({
          id: providerId,
          body: defaultCompatibilities ? { default_compatibilities: defaultCompatibilities } : {},
        })

    const data =
      raw && typeof raw === 'object' && !Array.isArray(raw)
        ? (raw as ImportModelsSummary)
        : undefined
    if (data?.catalog?.stale) {
      toast.warning(m.models_catalogStale())
    }
    return data
  }

  async function importProviderModels(
    provider: ImportableProvider,
    options: { readonly fromEndpoint?: boolean; readonly skipModelIds?: string[] } = {},
  ): Promise<ImportModelsSummary | undefined> {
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
