import { getModelDescription, type ReasoningOptionsLike } from './reasoning-effort'

export type ModelType = 'chat' | 'embedding' | 'speech' | 'transcription' | 'video'

export interface ModelSelectItem {
  readonly id?: string
  readonly model_id?: string
  readonly name?: string
  readonly provider_id?: string
  readonly type?: ModelType | string
  readonly enable?: boolean
  readonly config?: {
    readonly description?: string
    readonly context_window?: number
    readonly [key: string]: unknown
  } | null
  readonly reasoning?: ReasoningOptionsLike | null
}

export interface ModelSelectProvider {
  readonly id?: string
  readonly name?: string
}

export interface CustomReasoningOption {
  readonly value: string
  readonly label: string
  readonly description?: string
}

export interface ModelOptionEntry {
  readonly value: string
  readonly label: string
  readonly modelId: string
  readonly description?: string
  readonly groupKey: string
  readonly groupLabel: string
  readonly keywords: readonly string[]
  readonly contextWindow?: number
  readonly providerId: string
  readonly reasoning?: ReasoningOptionsLike | null
}

export function modelOptionEntries(
  models: readonly ModelSelectItem[],
  providers: readonly ModelSelectProvider[],
  modelType?: ModelType,
): ModelOptionEntry[] {
  const providerMap = new Map<string, string>()
  for (const provider of providers) {
    const id = provider.id?.trim() ?? ''
    if (id) {
      providerMap.set(id, provider.name?.trim() || id)
    }
  }

  const typeFilteredModels = modelType
    ? models.filter((item) => item.type === modelType)
    : models

  return typeFilteredModels.map((model) => {
    const providerId = model.provider_id?.trim() ?? ''
    const modelId = model.model_id?.trim() ?? ''
    const entryValue = model.id?.trim() || modelId
    const label = model.name?.trim() || modelId || entryValue
    return {
      value: entryValue,
      label,
      modelId,
      description: getModelDescription(model.config),
      groupKey: providerId,
      groupLabel: providerMap.get(providerId) ?? providerId,
      keywords: [modelId, model.name ?? ''],
      contextWindow: typeof model.config?.context_window === 'number'
        ? model.config.context_window
        : undefined,
      providerId,
      reasoning: model.reasoning,
    }
  })
}
