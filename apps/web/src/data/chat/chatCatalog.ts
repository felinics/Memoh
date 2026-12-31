import { ProviderTransport, type LlmProvider } from '@memoh/api-sdk'
import { queryOptions, useQuery } from '@tanstack/react-query'
import { providerClient } from '../v2'
import { readForTenant, type ChatSession } from './chatHistory'

export function useChatCatalog(session: ChatSession) {
  const query = useQuery({ ...chatCatalogOptions(session), select: chatModels })
  return query
}

export function chatCatalogOptions(session: Pick<ChatSession, 'tenantId' | 'userId'>) {
  const { tenantId, userId } = session
  return queryOptions({
    staleTime: 60_000,
    queryKey: ['v2', tenantId, 'chatProviders', userId],
    queryFn: async ({ signal }) => {
      const providers: LlmProvider[] = []
      let pageToken = ''
      do {
        const page = await readForTenant(session, signal, options =>
          providerClient.listProviders({ pageToken, pageSize: 100 }, options),
        )
        providers.push(...page.items)
        pageToken = page.nextPageToken
      } while (pageToken)
      return providers.filter(provider => provider.capabilities?.transport === ProviderTransport.HTTP && provider.protocolConfig.case !== 'acp')
    },
  })
}

function chatModels(providers: LlmProvider[]) {
  return providers.filter(provider => provider.enabled).flatMap(provider => {
    const config = provider.protocolConfig
    if (provider.capabilities?.transport !== ProviderTransport.HTTP || !config.case || config.case === 'acp') return []
    const fallback = config.value.defaultModel
    const models = provider.models.filter(model => model.supportsTools !== false).map(model => ({
      slug: model.id, name: model.displayName || model.id, effort: model.effort,
    })).sort((a, b) => Number(b.slug === fallback) - Number(a.slug === fallback))
    if (!provider.hasModelCatalog && !models.length && fallback) {
      models.push({ slug: fallback, name: fallback, effort: undefined })
    }
    return models.map(model => ({ ...model, providerId: provider.id, providerName: provider.displayName }))
  })
}
