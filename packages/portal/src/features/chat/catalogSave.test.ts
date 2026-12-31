import { create } from '@bufbuild/protobuf';
import { TimestampSchema } from '@bufbuild/protobuf/wkt';
import { AuthMode, LlmProviderService } from '@memoh/api-sdk';
import { QueryClient } from '@tanstack/react-query';
import { afterEach, expect, it, vi } from 'vitest';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { setActiveTenantId } from '#shared/session/tenantStore';
import { chatOptions } from './chatHistory';
import { createRuleDraft, ModelMemberAction, ModelOverrideClearField } from './modelSettings';
import {
  CatalogAdmissionMode,
  modelCatalogKey,
  providerClient,
  providerDefaults,
  providerKey,
  reconcileProviderUpdate,
  reconcileSavedCatalog,
  saveProvider,
} from './providerApi';

const response = LlmProviderService.method.updateProvider.output;
const baseUrl = 'https://one.example.com/v1';
const options = chatOptions({ tenantId: 'tenant', userId: 'user' }, new AbortController().signal);
const preciseUpdatedAt = { seconds: 1735689600n, nanos: 987654321 };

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
      updatedAt: preciseUpdatedAt,
    },
  });
  if (!provider) throw new Error('Missing fixture provider');
  return provider;
}

afterEach(() => {
  setActiveTenantId(null);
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
  // Preserve nanosecond precision on expectedUpdatedAt without JS Date millisecond truncation.
  expect(update.mock.calls[0][0].expectedUpdatedAt?.seconds).toBe(1735689600n);
  expect(update.mock.calls[0][0].expectedUpdatedAt?.nanos).toBe(987654321);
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

it('preserves, replaces, clears, and skips modelSettings appropriately without writing back resolved models', async () => {
  const createResp = LlmProviderService.method.createProvider.output;
  const created = connection();
  const createSpy = vi
    .spyOn(providerClient, 'createProvider')
    .mockResolvedValue(create(createResp, { provider: created }));

  await saveProvider(options, undefined, { ...providerDefaults(), displayName: 'New HTTP', baseUrl }, undefined);
  expect(createSpy.mock.calls[0]?.[0].modelSettings).toBeUndefined();

  await saveProvider(
    options,
    undefined,
    {
      ...providerDefaults(),
      displayName: 'With Settings',
      baseUrl,
      extraModelIds: ['google/gemini-2.5-pro'],
      modelOverrides: [
        createRuleDraft({
          pattern: 'google/*',
          contextWindow: '1000000',
          maxOutputTokens: '65536',
          effortLevels: ['low', 'high'],
          effortDefault: 'high',
          serviceTiers: ['priority'],
        }),
      ],
    },
    undefined,
  );
  expect(createSpy.mock.calls[1]?.[0].modelSettings).toEqual({
    extraModelIds: ['google/gemini-2.5-pro'],
    modelOverrides: [
      {
        pattern: 'google/*',
        literal: false,
        set: {
          contextWindow: 1000000n,
          maxOutputTokens: 65536n,
          effortLevels: { values: ['low', 'high'] },
          defaultEffort: 'high',
          serviceTiers: { values: ['priority'] },
        },
        clear: [],
        member: ModelMemberAction.UNSPECIFIED,
      },
    ],
  });

  await saveProvider(
    options,
    undefined,
    {
      ...providerDefaults(),
      displayName: 'ACP',
      protocol: 'acp',
      auth: 'none',
      acpEnvironmentId: 'wks_1',
      acpCommand: 'claude',
      extraModelIds: ['should-be-ignored'],
    },
    undefined,
  );
  expect(createSpy.mock.calls[2]?.[0].modelSettings).toBeUndefined();

  const withSettings = create(response, {
    provider: {
      id: 'one',
      displayName: 'One',
      enabled: true,
      authMode: AuthMode.NONE,
      protocolConfig: { case: 'responses', value: { baseUrl, compactionStrategy: { summaryModel: 'retired' } } },
      hasModelCatalog: true,
      models: [{ id: 'first', contextWindow: 8192n }],
      modelSettings: {
        extraModelIds: ['custom-a'],
        modelOverrides: [{ pattern: 'custom-*', contextWindow: 256000n, serviceTiers: ['flex'] }],
      },
      updatedAt: preciseUpdatedAt,
    },
  }).provider!;
  const updateSpy = vi
    .spyOn(providerClient, 'updateProvider')
    .mockResolvedValue(create(response, { provider: withSettings }));

  await saveProvider(
    options,
    withSettings,
    { ...providerDefaults(withSettings), displayName: 'Renamed With Settings' },
    undefined,
  );
  expect(updateSpy.mock.calls[0]?.[0].modelSettings).toBeUndefined();
  expect(updateSpy.mock.calls[0]?.[0].modelCatalog).toBeUndefined();
  expect(updateSpy.mock.calls[0]?.[0].expectedUpdatedAt?.seconds).toBe(1735689600n);
  expect(updateSpy.mock.calls[0]?.[0].expectedUpdatedAt?.nanos).toBe(987654321);

  await saveProvider(
    options,
    withSettings,
    { ...providerDefaults(withSettings), extraModelIds: [], modelOverrides: [] },
    undefined,
  );
  expect(updateSpy.mock.calls[1]?.[0].modelSettings).toEqual({ extraModelIds: [], modelOverrides: [] });
  expect(updateSpy.mock.calls[1]?.[0].modelCatalog).toBeUndefined();

  // Detect layered rule edits (literal, set, clear, member) and explicit catalogAdmission changes.
  await saveProvider(
    options,
    withSettings,
    {
      ...providerDefaults(withSettings),
      catalogAdmission: 'open',
      modelOverrides: [
        createRuleDraft({
          pattern: 'custom-*',
          literal: true,
          inputTokenLimit: '180000',
          effectiveContextWindowPercent: '85',
          autoCompactionTokenLimit: '140000',
          clearFields: [ModelOverrideClearField.MAX_OUTPUT_TOKENS],
          member: ModelMemberAction.DISABLE,
        }),
      ],
    },
    undefined,
    { currentAdmission: CatalogAdmissionMode.RESTRICTED },
  );
  expect(updateSpy.mock.calls[2]?.[0].catalogAdmission).toEqual({ mode: CatalogAdmissionMode.OPEN });
  expect(updateSpy.mock.calls[2]?.[0].modelCatalog).toBeUndefined();
  expect(updateSpy.mock.calls[2]?.[0].modelSettings).toEqual({
    extraModelIds: ['custom-a'],
    modelOverrides: [
      {
        pattern: 'custom-*',
        literal: true,
        set: {
          inputTokenLimit: 180000n,
          effectiveContextWindowPercent: 85,
          autoCompactionTokenLimit: 140000n,
        },
        clear: [ModelOverrideClearField.MAX_OUTPUT_TOKENS],
        member: ModelMemberAction.DISABLE,
      },
    ],
  });
});

it('guards provider cache updates against stale tenant, user, and sub-millisecond version responses', () => {
  setActiveTenantId('tenant-a', { userId: 'user-a' });
  const client = new QueryClient();
  client.setQueryData(portalQueryKeys.me, { user: { id: 'user-a' } });
  const current = create(response, {
    provider: {
      id: 'one',
      displayName: 'Current',
      enabled: true,
      authMode: AuthMode.NONE,
      protocolConfig: { case: 'responses', value: { baseUrl } },
      updatedAt: { seconds: 100n, nanos: 500000200 },
    },
  }).provider!;
  const staleNanos = create(response, {
    provider: {
      ...current,
      displayName: 'Stale',
      updatedAt: create(TimestampSchema, { seconds: 100n, nanos: 500000100 }),
    },
  }).provider!;
  const newerNanos = create(response, {
    provider: {
      ...current,
      displayName: 'Newer',
      updatedAt: create(TimestampSchema, { seconds: 100n, nanos: 500000300 }),
    },
  }).provider!;
  client.setQueryData(providerKey('tenant-a', 'user-a'), [current]);

  // Stale sub-millisecond response must be ignored.
  expect(reconcileProviderUpdate(client, 'tenant-a', 'user-a', staleNanos)).toBe(false);
  expect(client.getQueryData<(typeof current)[]>(providerKey('tenant-a', 'user-a'))?.[0]?.displayName).toBe('Current');

  // Wrong tenant or wrong user must be ignored.
  expect(reconcileProviderUpdate(client, 'tenant-b', 'user-a', newerNanos)).toBe(false);
  expect(reconcileProviderUpdate(client, 'tenant-a', 'user-b', newerNanos)).toBe(false);
  expect(client.getQueryData<(typeof current)[]>(providerKey('tenant-a', 'user-a'))?.[0]?.displayName).toBe('Current');

  // Newer nanosecond version updates in place.
  expect(reconcileProviderUpdate(client, 'tenant-a', 'user-a', newerNanos)).toBe(true);
  expect(client.getQueryData<(typeof current)[]>(providerKey('tenant-a', 'user-a'))?.[0]?.displayName).toBe('Newer');
  client.clear();
});
