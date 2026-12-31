import { create, equals } from '@bufbuild/protobuf'
import { AuthMode, CatalogManagementState, CatalogRefreshStatus, ModelSpecSchema, type LlmProvider } from '@memoh/api-sdk'
import type { ModelsGetResponse, ModelsModelConfig, ProvidersCreateRequest, ProvidersGetResponse, ProvidersUpdateRequest } from '@memohai/sdk'
import { getMessages } from '@/infra/i18n'
import { UserFacingError } from '../transport/errors'
import { providerClient } from '../v2'

const protocols = {
  responses: 'openai-responses', chatCompletions: 'openai-completions', messages: 'anthropic-messages',
  geminiInteractions: 'google-generative-ai', deepSeekResponses: 'deepseek-responses',
} as const

export const supportedProtocols = new Set<string>(Object.values(protocols))

export function providerRecord(provider: LlmProvider): ProvidersGetResponse & { layeredCatalog?: boolean } {
  const config = provider.protocolConfig
  if (!config.case || config.case === 'acp') throw new Error('Unsupported provider protocol')
  return {
    id: provider.id, name: provider.displayName, client_type: protocols[config.case], enable: provider.enabled,
    layeredCatalog: provider.catalogState === CatalogManagementState.LAYERED,
    config: { base_url: config.value.baseUrl, has_secret: provider.hasSecret, no_auth: provider.authMode === AuthMode.NONE },
  }
}

type Spec = LlmProvider['models'][number]
export function modelRecord(providerId: string, spec: Spec): ModelsGetResponse {
  const levels = spec.effort?.supportedLevels ?? []
  const efforts = levels.filter(level => level !== 'none')
  const supportsReasoning = spec.supportsReasoning ?? levels.length > 0
  return {
    id: JSON.stringify([providerId, spec.id]), provider_id: providerId, model_id: spec.id,
    name: spec.displayName || spec.id, type: 'chat', enable: true,
    config: {
      context_window: spec.contextWindow === undefined ? undefined : Number(spec.contextWindow),
      max_output_tokens: spec.maxOutputTokens === undefined ? undefined : Number(spec.maxOutputTokens),
      modalities: { input: spec.supportsVision ? ['text', 'image'] : ['text'], output: ['text'] },
      tool_call: spec.supportsTools ?? true,
      reasoning: supportsReasoning ? {
        efforts, off: levels.includes('none') ? 'accepted' : 'rejected',
        default: { effort: spec.effort?.defaultLevel },
      } : undefined,
    },
    reasoning: { supported: supportsReasoning, efforts, default_effort: spec.effort?.defaultLevel, can_disable: levels.includes('none') },
  }
}

export function modelIdentity(id: string): [string, string] {
  return JSON.parse(id)
}

function options(teamId: string, signal?: AbortSignal) {
  return { headers: { 'X-Memoh-Tenant-ID': teamId }, signal }
}

export async function getProvider(teamId: string, providerId: string, signal?: AbortSignal) {
  const { provider } = await providerClient.getProvider({ providerId }, options(teamId, signal))
  if (!provider) throw new Error('Missing provider')
  return provider
}

export async function getCatalog(teamId: string, providerId: string, signal?: AbortSignal) {
  const { catalog } = await providerClient.getModelCatalog({ providerId }, options(teamId, signal))
  if (catalog.case !== 'http') throw new Error('Unsupported catalog')
  return {
    models: catalog.value.catalog?.models ?? [],
    layered: catalog.value.projection?.managementState === CatalogManagementState.LAYERED,
  }
}

function protocolConfig(body: ProvidersUpdateRequest, previous?: LlmProvider) {
  const key = Object.entries(protocols).find(([, name]) => name === body.client_type)?.[0]
  const baseUrl = String(body.config?.base_url ?? '').trim()
  const old = previous && structuredClone(previous.protocolConfig)
  if (old?.case && old.case !== 'acp' && old.case === key) {
    old.value.baseUrl = baseUrl
    return old
  }
  switch (key) {
    case 'responses': case 'messages': case 'chatCompletions': case 'geminiInteractions': case 'deepSeekResponses':
      return { case: key, value: { baseUrl } } as const
    default: throw new Error('Unsupported provider protocol')
  }
}

export async function createProvider(teamId: string, body: ProvidersCreateRequest & { enable?: boolean }) {
  const apiKey = String(body.config?.api_key ?? '').trim()
  const { provider } = await providerClient.createProvider({
    displayName: body.name, protocolConfig: protocolConfig(body), enabled: body.enable ?? true,
    apiKey, authMode: apiKey ? AuthMode.API_KEY : AuthMode.NONE,
  }, options(teamId))
  if (!provider) throw new Error('Missing created provider')
  return providerRecord(provider)
}

export async function updateProvider(teamId: string, providerId: string, body: ProvidersUpdateRequest) {
  const apiKey = String(body.config?.api_key ?? '').trim()
  const previous = body.config ? await getProvider(teamId, providerId) : undefined
  const { provider } = await providerClient.updateProvider({
    providerId, displayName: body.name, enabled: body.enable,
    protocolConfig: previous ? protocolConfig(body, previous) : undefined,
    ...(apiKey ? { apiKey, authMode: AuthMode.API_KEY } : {}),
  }, options(teamId))
  if (!provider) throw new Error('Missing updated provider')
  return providerRecord(provider)
}

export async function probe(teamId: string, providerId: string, model?: string) {
  if (!model) {
    const provider = await getProvider(teamId, providerId)
    const config = provider.protocolConfig
    if (!config.case || config.case === 'acp') throw new Error('Unsupported provider protocol')
    model = config.value.defaultModel || provider.models.find(item => item.supportsTools !== false)?.id
    if (!model) throw new UserFacingError(getMessages().models_emptyTitle())
  }
  const result = await providerClient.probeProvider({ providerId, model }, options(teamId))
  return { status: result.ok ? 'ok' : 'error', model: result.model, latency_ms: Number(result.elapsedMs), message: result.message }
}

export async function refreshCatalog(teamId: string, providerId: string) {
  const { models: before } = await getCatalog(teamId, providerId)
  const { provider, status } = await providerClient.refreshModelCatalog({ providerId }, options(teamId))
  if (status !== CatalogRefreshStatus.APPLIED) return { status }
  if (!provider) throw new Error('Missing refreshed provider')
  const previous = new Map(before.map(item => [item.id, item]))
  let created = 0
  let updated = 0
  for (const model of provider.models) {
    const original = previous.get(model.id)
    if (!original) created++
    else if (!equals(ModelSpecSchema, original, model)) updated++
    previous.delete(model.id)
  }
  const synced = provider.models.length
  return { status, created, updated, skipped: synced - created - updated, synced, deleted: previous.size }
}

type ModelInput = { model_id?: string; name?: string; config?: ModelsModelConfig }
export async function editCatalog(teamId: string, providerId: string | undefined, existingId?: string, input?: ModelInput) {
  if (!providerId) throw new Error('Missing provider')
  const { models, layered } = await getCatalog(teamId, providerId)
  if (layered) throw new UserFacingError(getMessages().models_layeredCatalogHint())
  const old = models.find(model => model.id === existingId)
  if (existingId && !old) throw new UserFacingError(getMessages().errors_model_not_found())
  const updated = models.filter(model => model !== old)
  if (input) {
    const id = input.model_id?.trim() || existingId
    if (!id) throw new UserFacingError(getMessages().models_modelIdRequired())
    if (models.some(model => model !== old && model.id === id)) throw new UserFacingError(getMessages().errors_model_id_taken())
    const config = input.config
    const reasoning = config?.reasoning
    const levels = reasoning?.efforts ?? []
    const supportedLevels = reasoning?.off === 'accepted' ? ['none', ...levels] : levels
    // Spreading a decoded message also copies $typeName, bypassing protobuf's nested message initializer.
    updated.splice(old ? models.indexOf(old) : models.length, 0, create(ModelSpecSchema, {
      id, displayName: input.name ?? id, serviceTiers: old?.serviceTiers,
      supportsTools: old && old.supportsTools === undefined && config?.tool_call ? undefined : !!config?.tool_call,
      supportsVision: config?.modalities?.input?.includes('image') || (old && old.supportsVision === undefined ? undefined : false),
      contextWindow: config?.context_window ? BigInt(config.context_window) : undefined,
      maxOutputTokens: config?.max_output_tokens ? BigInt(config.max_output_tokens) : undefined,
      supportsReasoning: old && old.supportsReasoning === undefined && !!old.effort?.supportedLevels.length === !!reasoning
        ? undefined : !!reasoning,
      effort: supportedLevels.length ? { supportedLevels, defaultLevel: reasoning?.default?.effort } : undefined,
    }))
  }
  return providerClient.updateProvider({ providerId, modelCatalog: { models: updated } }, options(teamId))
}
