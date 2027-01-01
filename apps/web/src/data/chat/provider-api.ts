import { create, equals } from '@bufbuild/protobuf'
import { AuthMode, CatalogAdmissionMode, CatalogRefreshStatus, ModelSpecSchema, type LlmProvider, type ModelSpec } from '@memoh/api-sdk'
import type { ModelConfig } from '../integrations/model-config'
import { getMessages } from '@/infra/i18n'
import { UserFacingError } from '../transport/errors'
import { providerClient } from '../v2'
import { deleteModelSettings, saveModelSettings, type ModelValues } from './model-settings'

const protocols = {
  responses: 'openai-responses', chatCompletions: 'openai-completions', messages: 'anthropic-messages',
  geminiInteractions: 'google-generative-ai', deepSeekResponses: 'deepseek-responses',
} as const

export interface ProviderInput {
  name: string
  client_type: string
  config: { base_url: string; api_key?: string }
  enable?: boolean
}

export type ProviderUpdate = ProviderInput | { enable: boolean; name?: never; config?: never }

export function providerRecord(provider: LlmProvider) {
  const config = provider.protocolConfig
  if (!config.case || config.case === 'acp') throw new Error('Unsupported provider protocol')
  return {
    id: provider.id, name: provider.displayName, client_type: protocols[config.case], enable: provider.enabled,
    config: { base_url: config.value.baseUrl, has_secret: provider.hasSecret, no_auth: provider.authMode === AuthMode.NONE },
  }
}

export function modelRecord(providerId: string, spec: ModelSpec) {
  const levels = spec.effort?.supportedLevels ?? []
  const efforts = levels.filter(level => level !== 'none')
  const supportsReasoning = spec.supportsReasoning ?? levels.length > 0
  return {
    id: JSON.stringify([providerId, spec.id]), provider_id: providerId, model_id: spec.id,
    name: spec.displayName || spec.id,
    config: {
      context_window: spec.contextWindow === undefined ? undefined : Number(spec.contextWindow),
      max_output_tokens: spec.maxOutputTokens === undefined ? undefined : Number(spec.maxOutputTokens),
      modalities: { input: spec.supportsVision ? ['text', 'image'] : ['text'] },
      tool_call: spec.supportsTools ?? true,
      reasoning: supportsReasoning ? {
        efforts, off: levels.includes('none') ? 'accepted' : 'rejected',
        default: { effort: spec.effort?.defaultLevel },
      } : undefined,
    } satisfies ModelConfig,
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

function protocolConfig(body: ProviderInput, previous?: LlmProvider) {
  const key = Object.entries(protocols).find(([, name]) => name === body.client_type)?.[0]
  const baseUrl = body.config.base_url.trim()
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

export async function createProvider(teamId: string, body: ProviderInput) {
  const apiKey = body.config?.api_key?.trim() ?? ''
  const { provider } = await providerClient.createProvider({
    displayName: body.name, protocolConfig: protocolConfig(body), enabled: body.enable ?? true,
    apiKey, authMode: apiKey ? AuthMode.API_KEY : AuthMode.NONE,
  }, options(teamId))
  if (!provider) throw new Error('Missing created provider')
  return providerRecord(provider)
}

export async function updateProvider(teamId: string, providerId: string, body: ProviderUpdate) {
  const apiKey = body.config?.api_key?.trim() ?? ''
  const previous = body.config ? await getProvider(teamId, providerId) : undefined
  const { provider, discoverModels } = await providerClient.updateProvider({
    providerId, displayName: body.name, enabled: body.enable,
    protocolConfig: body.config ? protocolConfig(body, previous) : undefined,
    ...(apiKey ? { apiKey, authMode: AuthMode.API_KEY } : {}),
  }, options(teamId))
  if (!provider) throw new Error('Missing updated provider')
  return { provider: providerRecord(provider), discoverModels }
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
  const { models: before } = await getProvider(teamId, providerId)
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

export type ModelInput = { model_id?: string; name?: string; config?: ModelConfig }
/** Without `input`, removes the model. Without `existingId`, adds one. */
export async function editCatalog(teamId: string, providerId: string, existingId?: string, input?: ModelInput) {
  if (!providerId) throw new Error('Missing provider')
  const provider = await getProvider(teamId, providerId)
  const previous = provider.models.find(model => model.id === existingId)
  if (existingId && !previous) throw new UserFacingError(getMessages().errors_model_not_found())
  const id = existingId ?? input?.model_id?.trim()
  if (!id) throw new UserFacingError(getMessages().models_modelIdRequired())
  if (!existingId && provider.models.some(model => model.id === id)) throw new UserFacingError(getMessages().errors_model_id_taken())
  const modelSettings = input
    ? saveModelSettings(provider.modelSettings, id, previous, changedValues(provider, id, previous, input))
    : deleteModelSettings(provider.modelSettings, id)
  return providerClient.updateProvider({
    providerId, modelSettings, expectedUpdatedAt: provider.updatedAt,
    ...(!existingId && await rejectsManualModels(teamId, provider)
      ? { catalogAdmission: { mode: CatalogAdmissionMode.OPEN } } : {}),
  }, options(teamId))
}

/** A provider whose own list came back empty ignores manual models until its catalog is open. */
async function rejectsManualModels(teamId: string, provider: LlmProvider) {
  if (!provider.hasModelCatalog || provider.models.length) return false
  const { catalog } = await providerClient.getModelCatalog({ providerId: provider.id }, options(teamId))
  return catalog.case === 'http' && catalog.value.projection?.admission === CatalogAdmissionMode.EMPTY
}

/** Compares what the form can show, so opening and saving a model does not freeze its other values. */
function changedValues(provider: LlmProvider, id: string, previous: ModelSpec | undefined, input: ModelInput) {
  const before = modelRecord(provider.id, previous ?? create(ModelSpecSchema, { id }))
  const after = { name: input.name ?? id, config: input.config ?? before.config }
  const changes: ModelValues = {}
  if (after.name !== before.name) changes.displayName = input.name
  if (after.config.context_window !== before.config.context_window) changes.contextWindow = tokens(after.config.context_window)
  if (after.config.max_output_tokens !== before.config.max_output_tokens) changes.maxOutputTokens = tokens(after.config.max_output_tokens)
  if (after.config.tool_call !== before.config.tool_call) changes.supportsTools = after.config.tool_call
  const vision = after.config.modalities.input.includes('image')
  if (vision !== before.config.modalities.input.includes('image')) changes.supportsVision = vision
  if (!after.config.reasoning !== !before.config.reasoning) changes.supportsReasoning = !!after.config.reasoning
  // Anthropic Messages has no effort levels to configure.
  if (provider.protocolConfig.case !== 'messages') {
    const levels = effortLevels(after.config)
    if (levels.toSorted().join() !== effortLevels(before.config).toSorted().join()) {
      changes.effortLevels = levels.length ? { values: levels } : undefined
    }
    const defaultEffort = after.config.reasoning?.default?.effort || undefined
    if (defaultEffort !== (before.config.reasoning?.default?.effort || undefined)) changes.defaultEffort = defaultEffort
  }
  return changes
}

function effortLevels({ reasoning }: ModelConfig) {
  return reasoning ? [...(reasoning.off === 'accepted' ? ['none'] : []), ...reasoning.efforts] : []
}

function tokens(value?: number) {
  return value === undefined ? undefined : BigInt(value)
}
