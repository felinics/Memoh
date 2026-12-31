import { create, fromBinary, toBinary } from '@bufbuild/protobuf'
import { CatalogManagementState, CatalogRefreshStatus, LlmProviderSchema, LlmProviderService, ModelSpecSchema } from '@memoh/api-sdk'
import { expect, it, vi } from 'vitest'
import { buildModelConfig, defaultCapabilityForm, defaultReasoningForm } from '../integrations/model-config'
import { providerClient } from '../v2'
import { UserFacingError } from '../transport/errors'
import { editCatalog, modelRecord, providerRecord, refreshCatalog } from './provider-api'

vi.mock('../v2', () => ({ providerClient: { getModelCatalog: vi.fn(), refreshModelCatalog: vi.fn(), updateProvider: vi.fn() } }))

it('serializes imported and manual model capabilities and nested effort defaults', async () => {
  const sibling = create(ModelSpecSchema, { id: 'other', supportsVision: true })
  const imported = create(ModelSpecSchema, { id: 'chat', serviceTiers: ['priority'] })
  const request = LlmProviderService.method.updateProvider.input
  for (const edit of [false, true]) {
    const models = edit ? [imported, sibling] : [sibling]
    vi.mocked(providerClient.getModelCatalog).mockResolvedValue(create(LlmProviderService.method.getModelCatalog.output, {
      catalog: { case: 'http', value: { catalog: { models } } },
    }))
    for (const toolCall of [false, true]) for (const image of [false, true]) {
      for (const enabled of [false, true]) for (const off of ['accepted', 'rejected']) {
        for (const defaultEffort of ['', 'high', 'none']) {
          const config = buildModelConfig({
            type: 'chat', contextWindow: 32768, maxOutputTokens: 4096,
            capabilities: { ...defaultCapabilityForm(), toolCall, input: image ? ['text', 'image'] : ['text'] },
            reasoning: { ...defaultReasoningForm(), enabled, off, defaultEffort },
          })
          await editCatalog('team', 'provider', edit ? 'chat' : undefined, { model_id: 'chat', config })
          const payload = vi.mocked(providerClient.updateProvider).mock.lastCall![0]
          const result = fromBinary(request, toBinary(request, create(request, payload))).modelCatalog!.models
          expect(result[edit ? 1 : 0]).toEqual(sibling)
          const spec = result[edit ? 0 : 1]!
          expect(spec.serviceTiers).toEqual(edit ? ['priority'] : [])
          expect(spec.supportsTools).toBe(edit && toolCall ? undefined : toolCall)
          expect(spec.supportsVision).toBe(edit && !image ? undefined : image)
          expect(spec.supportsReasoning).toBe(edit && !enabled ? undefined : enabled)
          expect(spec.effort?.supportedLevels).toEqual(enabled
            ? [...(off === 'accepted' ? ['none'] : []), 'low', 'medium', 'high'] : undefined)
          expect(spec.effort?.defaultLevel).toBe(enabled
            ? defaultEffort === 'none' && off !== 'accepted' ? '' : defaultEffort : undefined)
          expect(modelRecord('provider', spec).config).toMatchObject({
            tool_call: toolCall, modalities: { input: image ? ['text', 'image'] : ['text'] },
            context_window: 32768, max_output_tokens: 4096,
          })
        }
      }
    }
  }
})

function mockCatalog(managementState: CatalogManagementState) {
  vi.mocked(providerClient.getModelCatalog).mockResolvedValue(create(LlmProviderService.method.getModelCatalog.output, {
    catalog: { case: 'http', value: { catalog: { models: [{ id: 'chat' }] }, projection: { managementState } } },
  }))
}

it('blocks full catalog writes after a switch to layered management but keeps legacy catalogs editable', async () => {
  const update = vi.mocked(providerClient.updateProvider).mockClear()
  for (const catalogState of [CatalogManagementState.LAYERED, CatalogManagementState.LEGACY]) {
    const provider = create(LlmProviderSchema, { catalogState, protocolConfig: { case: 'responses', value: {} } })
    expect(providerRecord(provider).layeredCatalog).toBe(catalogState === CatalogManagementState.LAYERED)
  }
  mockCatalog(CatalogManagementState.LAYERED)
  await expect(editCatalog('team', 'provider', undefined, { model_id: 'new' })).rejects.toBeInstanceOf(UserFacingError)
  await expect(editCatalog('team', 'provider', 'chat', { name: 'edited' })).rejects.toBeInstanceOf(UserFacingError)
  await expect(editCatalog('team', 'provider', 'chat')).rejects.toBeInstanceOf(UserFacingError)
  expect(update).not.toHaveBeenCalled()
  mockCatalog(CatalogManagementState.LEGACY)
  await editCatalog('team', 'provider', 'chat')
  expect(update.mock.lastCall?.[0].modelCatalog?.models).toEqual([])
})

it('reports the refresh status and only counts applied changes', async () => {
  mockCatalog(CatalogManagementState.LEGACY)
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
