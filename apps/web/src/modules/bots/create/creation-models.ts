import { useModelsQuery, useServerCapabilitiesQuery } from '@/data'
import type { ModelSelectItem } from '@/shared/model-select'

interface ChatModel {
  readonly id?: string | null
  readonly type?: string | null
  readonly enable?: boolean | null
  readonly enabled?: boolean | null
}

export function isAvailableChatModel(model: ChatModel) {
  return Boolean(typeof model?.id === 'string' && model.id.trim() && model.type === 'chat'
    && (model.enable ?? model.enabled) === true && model.enabled !== false)
}

function pickDefaultChatModelId(chat: readonly ModelSelectItem[], platformDefault?: string): string {
  if (chat.length === 0) return ''
  const preferred = platformDefault?.trim()
  if (preferred) {
    const match = chat.find((model) => model.model_id?.trim() === preferred || model.id === preferred)
    if (match?.id) return match.id.trim()
  }
  const flash = chat.find((model) => {
    const haystack = `${model.model_id ?? ''} ${model.name ?? ''}`.toLowerCase()
    return haystack.includes('flash')
  })
  const picked = flash ?? chat[0]
  return picked?.id?.trim() ?? ''
}

export function useCreationModels({ teamId, enabled, usePlatformDefault }: {
  teamId?: string
  enabled: boolean
  usePlatformDefault: boolean
}) {
  const modelsQuery = useModelsQuery({ teamId, enabled, verifyOnOpen: true })
  const capabilities = useServerCapabilitiesQuery({ teamId, enabled: enabled && usePlatformDefault })
  const catalogError = modelsQuery.isError || (modelsQuery.isSuccess && !Array.isArray(modelsQuery.data))
  const catalogReady = modelsQuery.isFetchedAfterMount && modelsQuery.isSuccess && !modelsQuery.isFetching && !catalogError
  const chatModels = catalogReady ? modelsQuery.data.filter(isAvailableChatModel) : []
  const preferred = usePlatformDefault && !capabilities.isPlaceholderData ? capabilities.data?.defaultChatModel : undefined
  return {
    modelsQuery,
    catalogError,
    catalogReady,
    chatModels,
    defaultModelId: pickDefaultChatModelId(chatModels, preferred),
  }
}
