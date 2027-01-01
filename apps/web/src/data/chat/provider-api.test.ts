import { create, fromBinary, toBinary, type MessageInitShape } from '@bufbuild/protobuf'
import {
  CatalogAdmissionMode, CatalogRefreshStatus, LlmProviderSchema, LlmProviderService, ModelMemberAction, ModelOverrideClearField,
} from '@memoh/api-sdk'
import { expect, it, vi } from 'vitest'
import { buildModelConfig, defaultCapabilityForm, defaultReasoningForm } from '../integrations/model-config'
import { providerClient } from '../v2'
import { UserFacingError } from '../transport/errors'
import { editCatalog, refreshCatalog } from './provider-api'

vi.mock('../v2', () => ({ providerClient: { getProvider: vi.fn(), getModelCatalog: vi.fn(), refreshModelCatalog: vi.fn(), updateProvider: vi.fn() } }))

const update = vi.mocked(providerClient.updateProvider)

function mockProvider(init: MessageInitShape<typeof LlmProviderSchema>) {
  const provider = create(LlmProviderSchema, { id: 'provider', protocolConfig: { case: 'responses', value: {} }, ...init })
  vi.mocked(providerClient.getProvider).mockResolvedValue(create(LlmProviderService.method.getProvider.output, { provider }))
}

/** Round-trips the last request, as the server would read it. */
function savedRequest() {
  const schema = LlmProviderService.method.updateProvider.input
  return fromBinary(schema, toBinary(schema, create(schema, update.mock.lastCall![0])))
}

function config(change: { contextWindow?: number; image?: boolean; efforts?: string[] } = {}) {
  return buildModelConfig({
    contextWindow: change.contextWindow,
    capabilities: { ...defaultCapabilityForm(), input: change.image ? ['text', 'image'] : ['text'] },
    reasoning: { ...defaultReasoningForm(), enabled: !!change.efforts, efforts: change.efforts ?? [] },
  })
}

it('adds a model by ID and only overrides the values that were filled in', async () => {
  mockProvider({ models: [{ id: 'listed' }] })
  await editCatalog('team', 'provider', undefined, { model_id: ' new ', config: config() })
  expect(savedRequest().modelSettings).toMatchObject({ extraModelIds: ['new'], modelOverrides: [] })
  expect(savedRequest().catalogAdmission).toBeUndefined()

  await editCatalog('team', 'provider', undefined, { model_id: 'new', name: 'New', config: config({ contextWindow: 32768, efforts: ['low'] }) })
  expect(savedRequest().modelSettings!.modelOverrides).toMatchObject([{
    pattern: 'new', literal: true, clear: [],
    set: { displayName: 'New', contextWindow: 32768n, supportsReasoning: true, effortLevels: { values: ['low'] } },
  }])
  await expect(editCatalog('team', 'provider', undefined, { model_id: 'listed' })).rejects.toBeInstanceOf(UserFacingError)
})

it('keeps other rules and the values this model already had when one field is edited', async () => {
  mockProvider({
    models: [{ id: 'chat', contextWindow: 1000n, maxOutputTokens: 100n, serviceTiers: ['priority'], supportsVision: true }],
    modelSettings: {
      extraModelIds: ['other'],
      modelOverrides: [
        { pattern: 'chat', maxOutputTokens: 200n, serviceTiers: ['priority'] },
        { pattern: '*', set: { maxOutputTokens: 100n } },
      ],
    },
  })
  await editCatalog('team', 'provider', 'chat', { model_id: 'chat', config: { ...config({ image: true }), max_output_tokens: 100 } })
  const { extraModelIds, modelOverrides } = savedRequest().modelSettings!
  expect(extraModelIds).toEqual(['other'])
  expect(modelOverrides.map(rule => rule.pattern)).toEqual(['*', 'chat'])
  expect(modelOverrides[1]).toMatchObject({
    set: { maxOutputTokens: 100n, serviceTiers: { values: ['priority'] } },
    clear: [ModelOverrideClearField.CONTEXT_WINDOW],
  })
  expect(modelOverrides[1]!.maxOutputTokens).toBeUndefined()
  expect(modelOverrides[1]!.set!.supportsVision).toBeUndefined()
})

it('hides a deleted model and lets it be added again', async () => {
  mockProvider({ models: [{ id: 'chat' }], modelSettings: { extraModelIds: ['chat'] } })
  await editCatalog('team', 'provider', 'chat')
  const deleted = savedRequest().modelSettings!
  expect(deleted).toMatchObject({ extraModelIds: [], modelOverrides: [{ pattern: 'chat', member: ModelMemberAction.DISABLE }] })
  mockProvider({ models: [], modelSettings: deleted })
  await editCatalog('team', 'provider', undefined, { model_id: 'chat', config: config() })
  expect(savedRequest().modelSettings).toMatchObject({ extraModelIds: ['chat'], modelOverrides: [] })
})

it('opens a catalog that the provider reported as empty', async () => {
  for (const mode of [CatalogAdmissionMode.EMPTY, CatalogAdmissionMode.RESTRICTED]) {
    mockProvider({ models: [], hasModelCatalog: true })
    vi.mocked(providerClient.getModelCatalog).mockResolvedValue(create(LlmProviderService.method.getModelCatalog.output, {
      catalog: { case: 'http', value: { projection: { admission: mode } } },
    }))
    await editCatalog('team', 'provider', undefined, { model_id: 'chat', config: config() })
    expect(savedRequest().catalogAdmission?.mode).toBe(mode === CatalogAdmissionMode.EMPTY ? CatalogAdmissionMode.OPEN : undefined)
  }
})

it('reports the refresh status and only counts applied changes', async () => {
  mockProvider({ models: [{ id: 'chat' }] })
  const refresh = vi.mocked(providerClient.refreshModelCatalog)
  const response = LlmProviderService.method.refreshModelCatalog.output
  for (const status of [CatalogRefreshStatus.TAKEOVER_REQUIRED, CatalogRefreshStatus.PREVIEW_READY, CatalogRefreshStatus.UNSPECIFIED]) {
    refresh.mockResolvedValueOnce(create(response, { status }))
    expect(await refreshCatalog('team', 'provider')).toEqual({ status })
  }
  const status = CatalogRefreshStatus.APPLIED
  refresh.mockResolvedValueOnce(create(response, { status, provider: { models: [{ id: 'chat' }, { id: 'new' }] } }))
  expect(await refreshCatalog('team', 'provider')).toEqual({ status, created: 1, updated: 0, skipped: 1, synced: 2, deleted: 0 })
})
