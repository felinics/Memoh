import { create } from '@bufbuild/protobuf';
import { AuthMode, LlmProviderService } from '@memoh/api-sdk';
import { QueryClient } from '@tanstack/react-query';
import { afterEach, expect, it, vi } from 'vitest';
import { chatOptions } from './chatHistory';
import { modelCatalogKey, providerClient, providerDefaults, reconcileSavedCatalog, saveProvider } from './providerApi';

const response = LlmProviderService.method.updateProvider.output;
const baseUrl = 'https://one.example.com/v1';
const options = chatOptions({ tenantId: 'tenant', userId: 'user' }, new AbortController().signal);

function connection() {
  const { provider } = create(response, {
    provider: {
      id: 'one',
      displayName: 'One',
      enabled: true,
      authMode: AuthMode.NONE,
      protocolConfig: { case: 'responses', value: { baseUrl, compactionStrategy: { summaryModel: 'retired' } } },
      hasModelCatalog: true,
      models: [{ id: 'first', contextWindow: 8192n }],
    },
  });
  if (!provider) throw new Error('Missing fixture provider');
  return provider;
}

afterEach(() => {
  vi.restoreAllMocks();
});

it('keeps the server discovery decision for an equivalent URL and a stale whole-config replacement', async () => {
  const provider = connection();
  const fields = providerDefaults(provider);
  const update = vi.spyOn(providerClient, 'updateProvider');
  update.mockResolvedValueOnce(create(response, { provider }));
  const slash = await saveProvider(options, provider, { ...fields, baseUrl: `${baseUrl}/` }, undefined);
  expect(slash?.discoverModels).toBe(false);
  expect(slash?.provider?.models[0]?.contextWindow).toBe(8192n);
  expect(update.mock.calls[0][0].modelCatalog).toBeUndefined();
  expect(update.mock.calls[0][0].protocolConfig).toMatchObject({
    value: { compactionStrategy: { summaryModel: 'retired' } },
  });

  update.mockResolvedValueOnce(
    create(response, { provider: { ...provider, hasModelCatalog: false, models: [] }, discoverModels: true }),
  );
  const stale = await saveProvider(options, provider, { ...fields, defaultModel: 'first' }, undefined);
  expect(update.mock.calls[1]?.[0].protocolConfig).toMatchObject({ value: { baseUrl, defaultModel: 'first' } });
  expect(stale?.discoverModels).toBe(true);
});

it('drops only the saved connection cache when a rename returns an empty catalog saved elsewhere', async () => {
  const provider = connection();
  const client = new QueryClient();
  const key = modelCatalogKey('tenant', 'user', provider.id);
  const other = modelCatalogKey('tenant', 'user', 'other');
  const { catalog } = create(LlmProviderService.method.getModelCatalog.output, {
    catalog: { case: 'http', value: { catalog: { models: provider.models } } },
  });
  client.setQueryData(key, catalog);
  client.setQueryData(other, catalog);
  const renamed = { ...provider, displayName: 'Renamed', models: [] };
  const update = vi.spyOn(providerClient, 'updateProvider').mockResolvedValue(create(response, { provider: renamed }));
  const saved = await saveProvider(options, provider, providerDefaults(renamed), undefined);
  expect(update.mock.calls[0]?.[0].protocolConfig).toBeUndefined();
  if (!saved) throw new Error('Missing save receipt');
  expect(saved.discoverModels).toBe(false);
  expect(saved.provider?.hasModelCatalog).toBe(true);
  reconcileSavedCatalog(client, key, saved);
  expect(client.getQueryData(key)).toBeUndefined();
  expect(client.getQueryData(other)).toEqual(catalog);
  client.clear();
});
