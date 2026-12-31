import { create } from '@bufbuild/protobuf';
import { TimestampSchema } from '@bufbuild/protobuf/wkt';
import {
  AcpUsageStatus,
  AuthMode,
  LlmProviderService,
  MemohApiError,
  ModelSpecSchema,
  OwnerScope,
  ProviderTransport,
} from '@memoh/api-sdk';
import { QueryClient } from '@tanstack/react-query';
import { cleanup, fireEvent, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, expect, it, vi } from 'vitest';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { renderWithPortalProviders } from '#shared/api/testProviders';
import { getMessages, setPortalLocale } from '#shared/i18n';
import { setActiveTenantId } from '#shared/session/tenantStore';
import { ProviderManager } from './ProviderManager';
import { ModelFieldSource, ModelMemberAction, ModelOverrideClearField } from './modelSettings';
import {
  CatalogAdmissionMode,
  CatalogManagementState,
  CatalogRefreshOperation,
  CatalogRefreshStatus,
  modelCatalogKey,
  providerClient,
  providerKey,
} from './providerApi';

const m = getMessages();
const methods = LlmProviderService.method;
const providerId = 'provider';

function manager(models?: { id: string; contextWindow?: bigint; supportsTools?: boolean }[], defaultModel = '') {
  setActiveTenantId('team', { userId: 'user' });
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } });
  client.setQueryData(portalQueryKeys.me, { user: { id: 'user' } });
  client.setQueryData(portalQueryKeys.currentTenant('team'), { myRole: 'OWNER' });
  const list = create(methods.listProviders.output, {
    items: [
      {
        id: providerId,
        displayName: 'Provider',
        enabled: true,
        authMode: AuthMode.NONE,
        capabilities: { transport: ProviderTransport.HTTP },
        protocolConfig: { case: 'responses', value: { baseUrl: 'https://example.org', defaultModel } },
        hasModelCatalog: !!models,
        models,
        updatedAt: { seconds: 1n },
      },
    ],
  });
  const { catalog } = create(methods.getModelCatalog.output, {
    catalog: { case: 'http', value: { defaultModel, catalog: models && { models } } },
  });
  client.setQueryData(providerKey('team', 'user'), list.items);
  client.setQueryData(modelCatalogKey('team', 'user', providerId), catalog);
  vi.spyOn(providerClient, 'listProviders').mockResolvedValue(list);
  vi.spyOn(providerClient, 'getModelCatalog').mockResolvedValue(create(methods.getModelCatalog.output, { catalog }));
  renderWithPortalProviders(<ProviderManager />, client);
  return list.items[0];
}

afterEach(async () => {
  cleanup();
  setActiveTenantId(null);
  vi.restoreAllMocks();
  await setPortalLocale('en-US');
});

it.each(['en-US', 'ja-JP', 'zh-CN'] as const)(
  'changing locale preserves the missing-catalog constraints (%s)',
  async (locale) => {
    await setPortalLocale(locale);
    manager();
    const messages = getMessages(locale);
    const hint = screen.getByText(messages.chat_model_noCatalog()).textContent;
    expect(hint).toContain('CreateProviderRequest.models');
    expect(hint).toContain('UpdateProviderRequest.model_catalog.models');
    expect(hint).not.toContain(messages.chat_provider_fillWindows());
    expect(screen.queryByText(messages.chat_provider_fillWindows())).toBeNull();
  },
);

const ineligible = [
  { id: 'zero-window', contextWindow: 0n },
  { id: 'no-tools', contextWindow: 128000n, supportsTools: false },
];
const ready = { id: 'ready', contextWindow: 128000n };

it.each(['', 'missing', ready.id, ...ineligible.map((model) => model.id)])(
  'the warning is equivalent to an empty set of eligible defaults (%s)',
  (selected) => {
    for (const models of [ineligible, [...ineligible, ready], [ready, ...ineligible]]) {
      manager(models, selected);
      const usable = models.includes(ready) && (!selected || selected === ready.id);
      expect(screen.queryByText(m.chat_model_window()) === null).toBe(usable);
      cleanup();
    }
  },
);

it.each([true, false])('execution ineligibility does not restrict probe or edit (catalog: %s)', async (listed) => {
  manager(
    listed ? [{ id: 'no-tools', contextWindow: 32768n, supportsTools: false }] : undefined,
    listed ? 'no-tools' : '',
  );
  const probe = vi
    .spyOn(providerClient, 'probeProvider')
    .mockResolvedValue(create(methods.probeProvider.output, { ok: true }));
  expect(screen.getByText(listed ? m.chat_model_window() : m.chat_model_noCatalog())).toBeTruthy();
  expect(screen.queryByText(m.chat_provider_fillWindows())).toBeNull();
  expect(screen.getByRole('button', { name: m.common_edit() }).hasAttribute('disabled')).toBe(false);
  fireEvent.click(screen.getByRole('button', { name: m.chat_provider_probe() }));
  const dialog = within(await screen.findByRole('dialog'));
  if (!listed) fireEvent.change(dialog.getByRole('textbox'), { target: { value: 'custom' } });
  fireEvent.click(dialog.getByRole('button', { name: m.chat_provider_probe() }));
  await waitFor(() =>
    expect(probe).toHaveBeenCalledWith({ providerId, model: listed ? 'no-tools' : 'custom' }, expect.anything()),
  );
});

it.each([true, false])(
  'catalog discovery and completion admit smaller and unknown windows (fill: %s)',
  async (fill) => {
    const provider = manager(fill ? [{ id: 'unknown' }] : undefined);
    const models = [{ id: 'unknown', contextWindow: 32768n }];
    const refreshed = {
      id: provider.id,
      displayName: provider.displayName,
      protocolConfig: provider.protocolConfig,
      enabled: provider.enabled,
      capabilities: provider.capabilities,
      authMode: provider.authMode,
      models,
      hasModelCatalog: true,
      updatedAt: { seconds: 2n },
    };
    vi.mocked(providerClient.getModelCatalog).mockResolvedValue(
      create(methods.getModelCatalog.output, {
        catalog: { case: 'http', value: { catalog: { models }, defaultModel: 'unknown' } },
      }),
    );
    const refresh = vi
      .spyOn(providerClient, 'refreshModelCatalog')
      .mockResolvedValue(create(methods.refreshModelCatalog.output, { provider: refreshed }));
    if (fill) {
      fireEvent.click(screen.getByRole('button', { name: m.chat_provider_fillWindows() }));
      const dialog = within(await screen.findByRole('dialog'));
      fireEvent.click(dialog.getByRole('button', { name: 'openai' }));
      fireEvent.click(dialog.getByRole('button', { name: m.chat_provider_fillWindows() }));
    } else {
      fireEvent.click(screen.getByRole('button', { name: m.chat_provider_refresh() }));
    }
    const expectedUpdatedAt = expect.objectContaining({ seconds: 1n, nanos: 0 });
    await waitFor(() =>
      expect(refresh).toHaveBeenCalledWith(
        expect.objectContaining(
          fill
            ? {
                providerId,
                modelsDevSource: 'openai',
                operation: CatalogRefreshOperation.SUPPLEMENT,
                expectedUpdatedAt,
              }
            : {
                providerId,
                operation: CatalogRefreshOperation.DISCOVER,
                expectedUpdatedAt,
              },
        ),
        expect.anything(),
      ),
    );
    await waitFor(() => expect(screen.queryByText(m.chat_provider_fillWindows())).toBeNull());
    expect(screen.queryByText(m.chat_model_window())).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: m.chat_provider_probe() }));
    const probe = within(await screen.findByRole('dialog'));
    expect(await probe.findByText('unknown')).toBeTruthy();
    expect(providerClient.getModelCatalog).toHaveBeenCalledWith({ providerId }, expect.anything());
  },
);

it('probe dialog preselects the first catalog model when default_model is unset', async () => {
  manager(
    [
      { id: 'gpt-4o-mini', contextWindow: 128000n },
      { id: 'gpt-5', contextWindow: 256000n },
    ],
    '',
  );
  const probe = vi
    .spyOn(providerClient, 'probeProvider')
    .mockResolvedValue(create(methods.probeProvider.output, { ok: true, model: 'gpt-4o-mini' }));
  fireEvent.click(screen.getByRole('button', { name: m.chat_provider_probe() }));
  const dialog = within(await screen.findByRole('dialog'));
  const probeBtn = dialog.getByRole('button', { name: m.chat_provider_probe() });
  expect(probeBtn.hasAttribute('disabled')).toBe(false);
  fireEvent.click(probeBtn);
  await waitFor(() => expect(probe).toHaveBeenCalledWith({ providerId, model: 'gpt-4o-mini' }, expect.anything()));
});

it.each(ineligible)('a rename preserves the saved binding outside the eligible set ($id)', async ({ id }) => {
  const provider = manager([...ineligible, ready], id);
  const update = vi
    .spyOn(providerClient, 'updateProvider')
    .mockResolvedValue(create(methods.updateProvider.output, { provider }));
  fireEvent.click(screen.getByRole('button', { name: m.common_edit() }));
  const dialog = within(await screen.findByRole('dialog'));
  const field = dialog.getByLabelText(m.chat_provider_model());
  expect(field.textContent).toBe(id);
  fireEvent.keyDown(field, { key: 'ArrowDown' });
  expect(await screen.findByRole('option', { name: ready.id })).toBeTruthy();
  for (const model of ineligible) expect(screen.queryByRole('option', { name: model.id })).toBeNull();
  fireEvent.keyDown(screen.getByRole('listbox'), { key: 'Escape' });
  fireEvent.change(dialog.getByLabelText(m.chat_provider_name()), { target: { value: 'Renamed' } });
  fireEvent.click(dialog.getByRole('button', { name: m.common_save() }));
  await waitFor(() => expect(update).toHaveBeenCalledTimes(1));
  expect(update.mock.calls[0][0].displayName).toBe('Renamed');
  expect(update.mock.calls[0][0].protocolConfig).toBeUndefined();
});

it('renders ACP provider controls and invokes probeAcpProvider', async () => {
  setActiveTenantId('team', { userId: 'user' });
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } });
  client.setQueryData(portalQueryKeys.me, { user: { id: 'user' } });
  client.setQueryData(portalQueryKeys.currentTenant('team'), { myRole: 'OWNER' });
  const acpProvider = create(methods.createProvider.output, {
    provider: {
      id: 'acp-prov',
      displayName: 'Local Claude ACP',
      enabled: true,
      authMode: AuthMode.NONE,
      capabilities: { transport: ProviderTransport.DEVICE_ACP, supportsContinuation: true },
      protocolConfig: {
        case: 'acp',
        value: {
          environmentId: 'wks_1',
          command: 'claude',
          args: ['--acp'],
          defaultConfigOverrides: { model: 'claude-sonnet-4-5' },
        },
      },
      updatedAt: { seconds: 2n },
    },
  }).provider!;
  client.setQueryData(providerKey('team', 'user'), [acpProvider]);
  vi.spyOn(providerClient, 'listProviders').mockResolvedValue(
    create(methods.listProviders.output, { items: [acpProvider] }),
  );
  const probeAcp = vi
    .spyOn(providerClient, 'probeAcpProvider')
    .mockResolvedValue(create(methods.probeAcpProvider.output, { provider: acpProvider }));

  renderWithPortalProviders(<ProviderManager />, client);
  expect(screen.getByText('Local Claude ACP')).toBeTruthy();
  expect(screen.getByText('claude')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: m.chat_provider_acpProbe() }));
  await waitFor(() => expect(probeAcp).toHaveBeenCalledWith({ providerId: 'acp-prov' }, expect.anything()));

  const transfer = vi.spyOn(providerClient, 'transferProviderScope').mockResolvedValue(
    create(methods.transferProviderScope.output, {
      provider: { ...acpProvider, ownerScope: OwnerScope.USER },
      changed: true,
    }),
  );
  fireEvent.click(screen.getByRole('button', { name: m.chat_provider_transferToPersonal() }));
  await waitFor(() =>
    expect(transfer).toHaveBeenCalledWith({ providerId: 'acp-prov', targetScope: OwnerScope.USER }, expect.anything()),
  );

  const usageSpy = vi.spyOn(providerClient, 'getAcpClientUsage').mockResolvedValue(
    create(methods.getAcpClientUsage.output, {
      usage: {
        providerId: 'acp-prov',
        status: AcpUsageStatus.AVAILABLE,
        fromCache: false,
        requestCount: 3n,
        inputTokens: 1200n,
        outputTokens: 300n,
        totalTokens: 1500n,
      },
    }),
  );
  fireEvent.click(screen.getByRole('button', { name: m.chat_provider_acpUsage() }));
  await waitFor(() =>
    expect(usageSpy).toHaveBeenCalledWith({ providerId: 'acp-prov', cached: false }, expect.anything()),
  );
  expect(await screen.findByText('1500')).toBeTruthy();
});

it('edits ordered override rules and extra model IDs, allows new extra default, and clears all settings', async () => {
  setActiveTenantId('team', { userId: 'user' });
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } });
  client.setQueryData(portalQueryKeys.me, { user: { id: 'user' } });
  client.setQueryData(portalQueryKeys.currentTenant('team'), { myRole: 'OWNER' });
  const initialProvider = create(methods.listProviders.output, {
    items: [
      {
        id: providerId,
        displayName: 'Proxy',
        enabled: true,
        authMode: AuthMode.NONE,
        capabilities: { transport: ProviderTransport.HTTP },
        protocolConfig: { case: 'responses', value: { baseUrl: 'https://proxy.example.org', defaultModel: '' } },
        hasModelCatalog: false,
        models: [],
        updatedAt: { seconds: 1n },
      },
    ],
  }).items[0]!;
  const initialCatalog = create(methods.getModelCatalog.output, {
    catalog: { case: 'http', value: { defaultModel: '' } },
  }).catalog;
  client.setQueryData(providerKey('team', 'user'), [initialProvider]);
  client.setQueryData(modelCatalogKey('team', 'user', providerId), initialCatalog);
  vi.spyOn(providerClient, 'listProviders').mockResolvedValue(
    create(methods.listProviders.output, { items: [initialProvider] }),
  );
  vi.spyOn(providerClient, 'getModelCatalog').mockResolvedValue(
    create(methods.getModelCatalog.output, { catalog: initialCatalog }),
  );

  const savedProvider = create(methods.updateProvider.output, {
    provider: {
      id: providerId,
      displayName: 'Proxy',
      enabled: true,
      authMode: AuthMode.NONE,
      capabilities: { transport: ProviderTransport.HTTP },
      protocolConfig: {
        case: 'responses',
        value: { baseUrl: 'https://proxy.example.org', defaultModel: 'google/gemini-2.5-pro' },
      },
      hasModelCatalog: true,
      models: [
        {
          id: 'google/gemini-2.5-pro',
          contextWindow: 1000000n,
          maxOutputTokens: 65536n,
          effort: { supportedLevels: ['low', 'high'], defaultLevel: 'high' },
          serviceTiers: ['priority'],
        },
      ],
      modelSettings: {
        extraModelIds: ['google/gemini-2.5-pro'],
        modelOverrides: [
          { pattern: '*', contextWindow: 128000n },
          {
            pattern: 'google/*',
            contextWindow: 1000000n,
            maxOutputTokens: 65536n,
            effort: { supportedLevels: ['low', 'high'], defaultLevel: 'high' },
            serviceTiers: ['priority'],
          },
        ],
      },
      updatedAt: { seconds: 2n },
    },
  }).provider!;
  const updateSpy = vi
    .spyOn(providerClient, 'updateProvider')
    .mockResolvedValue(create(methods.updateProvider.output, { provider: savedProvider }));

  const user = userEvent.setup();
  renderWithPortalProviders(<ProviderManager />, client);
  await user.click(screen.getByRole('button', { name: m.common_edit() }));
  const dialog = within(await screen.findByRole('dialog'));
  expect(dialog.getByText(m.chat_provider_manualHint())).toBeTruthy();

  const extraInput = dialog.getByLabelText(m.chat_provider_extraModelPlaceholder());
  fireEvent.change(extraInput, { target: { value: 'google/*' } });
  await user.click(dialog.getByRole('button', { name: m.chat_provider_extraModelAdd() }));
  expect(dialog.getByText(m.chat_provider_extraModelWildcard())).toBeTruthy();

  fireEvent.change(extraInput, { target: { value: 'google/gemini-2.5-pro' } });
  await user.click(dialog.getByRole('button', { name: m.chat_provider_extraModelAdd() }));
  expect(dialog.getByText('google/gemini-2.5-pro')).toBeTruthy();

  // Select the newly added extra model as default without deadlock.
  const defaultField = dialog.getByLabelText(m.chat_provider_model());
  await user.click(defaultField);
  await user.click(await screen.findByRole('option', { name: /google\/gemini-2\.5-pro/ }));
  expect(defaultField.textContent).toContain('google/gemini-2.5-pro');

  // Add two overlapping rules and verify priority/overlap hint.
  await user.click(dialog.getByRole('button', { name: m.chat_provider_overrideRuleAdd() }));
  await user.click(dialog.getByRole('button', { name: m.chat_provider_overrideRuleAdd() }));
  const patterns = dialog.getAllByLabelText(m.chat_provider_rulePattern());
  const contexts = dialog.getAllByLabelText(m.chat_provider_ruleContextWindow());
  const maxOutputs = dialog.getAllByLabelText(m.chat_provider_ruleMaxOutputTokens());
  fireEvent.change(patterns[0]!, { target: { value: '*' } });
  fireEvent.change(contexts[0]!, { target: { value: '128000' } });
  fireEvent.change(patterns[1]!, { target: { value: 'google/*' } });
  fireEvent.change(contexts[1]!, { target: { value: '1000000' } });
  fireEvent.change(maxOutputs[1]!, { target: { value: '65536' } });

  expect(
    dialog.getByText(m.chat_provider_ruleOverriddenBy({ rules: '2', fields: m.chat_provider_ruleFieldContext() })),
  ).toBeTruthy();

  const rule2Card = patterns[1]!.closest('[data-slot="surface-card"]') as HTMLElement;
  const rule2 = within(rule2Card);
  const lowCb = rule2.getByRole('checkbox', { name: m.chat_control_low() });
  const highCb = rule2.getByRole('checkbox', { name: m.chat_control_high() });
  const fastCb = rule2.getByRole('checkbox', { name: m.chat_tier_fast() });
  await user.click(lowCb);
  await user.click(highCb);
  expect(lowCb.getAttribute('aria-checked')).toBe('true');
  expect(highCb.getAttribute('aria-checked')).toBe('true');
  const effortSelect = rule2.getByLabelText(m.chat_provider_ruleEffortDefault());
  await user.click(effortSelect);
  await user.click(await screen.findByRole('option', { name: m.chat_control_high() }));
  expect(effortSelect.textContent).toContain(m.chat_control_high());
  await user.click(fastCb);
  expect(fastCb.getAttribute('aria-checked')).toBe('true');

  vi.mocked(providerClient.getModelCatalog).mockResolvedValue(
    create(methods.getModelCatalog.output, {
      catalog: {
        case: 'http',
        value: {
          defaultModel: 'google/gemini-2.5-pro',
          catalog: { models: savedProvider.models },
          modelSettings: savedProvider.modelSettings,
        },
      },
    }),
  );
  await user.click(dialog.getByRole('button', { name: m.common_save() }));
  await waitFor(() => expect(updateSpy).toHaveBeenCalledTimes(1));
  const payload = updateSpy.mock.calls[0]![0];
  expect(payload.modelCatalog).toBeUndefined();
  expect(payload.protocolConfig).toMatchObject({
    case: 'responses',
    value: { baseUrl: 'https://proxy.example.org', defaultModel: 'google/gemini-2.5-pro' },
  });
  expect(payload.modelSettings).toEqual({
    extraModelIds: ['google/gemini-2.5-pro'],
    modelOverrides: [
      {
        pattern: '*',
        literal: false,
        set: { contextWindow: 128000n },
        clear: [],
        member: ModelMemberAction.UNSPECIFIED,
      },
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

  // Effective catalog badges appear on the provider row and in the Catalog dialog.
  await waitFor(() => expect(screen.getByText(m.chat_provider_extraCount({ count: 1 }))).toBeTruthy());
  expect(screen.getByText(m.chat_provider_ruleCount({ count: 2 }))).toBeTruthy();
  await user.click(screen.getByRole('button', { name: m.chat_provider_catalog() }));
  const catalogDialog = within(await screen.findByRole('dialog'));
  expect(catalogDialog.getByText(m.chat_provider_effectiveCatalogHint())).toBeTruthy();
  expect(catalogDialog.getByText(m.chat_provider_catalogSourceExtra())).toBeTruthy();
  expect(catalogDialog.getByText(m.chat_provider_catalogMatchedRules({ rules: '#1, #2' }))).toBeTruthy();
});

it('clears saved model settings with an empty message and hides service tiers for non-Responses protocols', async () => {
  setActiveTenantId('team', { userId: 'user' });
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } });
  client.setQueryData(portalQueryKeys.me, { user: { id: 'user' } });
  client.setQueryData(portalQueryKeys.currentTenant('team'), { myRole: 'OWNER' });
  const provider = create(methods.listProviders.output, {
    items: [
      {
        id: providerId,
        displayName: 'Gemini Proxy',
        enabled: true,
        authMode: AuthMode.NONE,
        capabilities: { transport: ProviderTransport.HTTP },
        protocolConfig: { case: 'geminiInteractions', value: { baseUrl: 'https://proxy.example.org' } },
        hasModelCatalog: true,
        models: [{ id: 'gemini-2.5-pro', contextWindow: 1000000n }],
        modelSettings: {
          extraModelIds: ['gemini-2.5-pro'],
          modelOverrides: [{ pattern: 'gemini-*', contextWindow: 1000000n }],
        },
        updatedAt: { seconds: 1n },
      },
    ],
  }).items[0]!;
  const catalog = create(methods.getModelCatalog.output, {
    catalog: {
      case: 'http',
      value: {
        defaultModel: '',
        catalog: { models: provider.models },
        modelSettings: provider.modelSettings,
      },
    },
  }).catalog;
  client.setQueryData(providerKey('team', 'user'), [provider]);
  client.setQueryData(modelCatalogKey('team', 'user', providerId), catalog);
  vi.spyOn(providerClient, 'listProviders').mockResolvedValue(
    create(methods.listProviders.output, { items: [provider] }),
  );
  vi.spyOn(providerClient, 'getModelCatalog').mockResolvedValue(create(methods.getModelCatalog.output, { catalog }));
  const updateSpy = vi.spyOn(providerClient, 'updateProvider').mockResolvedValue(
    create(methods.updateProvider.output, {
      provider: {
        id: providerId,
        displayName: 'Gemini Proxy',
        enabled: true,
        authMode: AuthMode.NONE,
        capabilities: { transport: ProviderTransport.HTTP },
        protocolConfig: { case: 'geminiInteractions', value: { baseUrl: 'https://proxy.example.org' } },
        hasModelCatalog: true,
        models: [{ id: 'gemini-2.5-pro', contextWindow: 1000000n }],
        modelSettings: { extraModelIds: [], modelOverrides: [] },
        updatedAt: { seconds: 2n },
      },
    }),
  );

  renderWithPortalProviders(<ProviderManager />, client);
  fireEvent.click(screen.getByRole('button', { name: m.common_edit() }));
  const dialog = within(await screen.findByRole('dialog'));
  expect(dialog.queryByText(m.chat_provider_ruleServiceTiers())).toBeNull();
  fireEvent.click(dialog.getByRole('button', { name: m.chat_provider_extraModelRemove({ id: 'gemini-2.5-pro' }) }));
  fireEvent.click(dialog.getByRole('button', { name: m.chat_provider_overrideRuleRemove({ index: 1 }) }));
  fireEvent.click(dialog.getByRole('button', { name: m.common_save() }));
  await waitFor(() => expect(updateSpy).toHaveBeenCalledTimes(1));
  expect(updateSpy.mock.calls[0]![0].modelSettings).toEqual({ extraModelIds: [], modelOverrides: [] });
  expect(updateSpy.mock.calls[0]![0].modelCatalog).toBeUndefined();
});

it('shows the missing-effort hint for deepSeekResponses providers without usable levels', () => {
  setActiveTenantId('team', { userId: 'user' });
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } });
  client.setQueryData(portalQueryKeys.me, { user: { id: 'user' } });
  client.setQueryData(portalQueryKeys.currentTenant('team'), { myRole: 'OWNER' });
  const provider = create(methods.listProviders.output, {
    items: [
      {
        id: providerId,
        displayName: 'DeepSeek Proxy',
        enabled: true,
        authMode: AuthMode.NONE,
        capabilities: { transport: ProviderTransport.HTTP },
        protocolConfig: { case: 'deepSeekResponses', value: { baseUrl: 'https://proxy.example.org' } },
        hasModelCatalog: true,
        models: [{ id: 'deepseek-reasoner', contextWindow: 128000n }],
        updatedAt: { seconds: 1n },
      },
    ],
  }).items[0]!;
  client.setQueryData(providerKey('team', 'user'), [provider]);
  vi.spyOn(providerClient, 'listProviders').mockResolvedValue(
    create(methods.listProviders.output, { items: [provider] }),
  );
  renderWithPortalProviders(<ProviderManager />, client);
  expect(screen.getByText(m.chat_model_effortRefresh())).toBeTruthy();
});

it('allows automatic metadata supplement without manual models_dev_source and preserves nanosecond updatedAt', async () => {
  setActiveTenantId('team', { userId: 'user' });
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } });
  client.setQueryData(portalQueryKeys.me, { user: { id: 'user' } });
  client.setQueryData(portalQueryKeys.currentTenant('team'), { myRole: 'OWNER' });
  const provider = create(methods.listProviders.output, {
    items: [
      {
        id: providerId,
        displayName: 'Auto Supplement Proxy',
        enabled: true,
        authMode: AuthMode.NONE,
        capabilities: { transport: ProviderTransport.HTTP },
        protocolConfig: { case: 'responses', value: { baseUrl: 'https://proxy.example.org' } },
        hasModelCatalog: true,
        models: [{ id: 'gpt-5' }],
        catalogState: CatalogManagementState.LAYERED,
        updatedAt: { seconds: 1700000000n, nanos: 123456789 },
      },
    ],
  }).items[0]!;
  client.setQueryData(providerKey('team', 'user'), [provider]);
  vi.spyOn(providerClient, 'listProviders').mockResolvedValue(
    create(methods.listProviders.output, { items: [provider] }),
  );
  const refreshSpy = vi.spyOn(providerClient, 'refreshModelCatalog').mockResolvedValue(
    create(methods.refreshModelCatalog.output, {
      provider: {
        ...provider,
        models: [create(ModelSpecSchema, { id: 'gpt-5', contextWindow: 400000n })],
        updatedAt: create(TimestampSchema, { seconds: 1700000001n, nanos: 123456789 }),
      },
      filledContextWindows: 1,
      status: CatalogRefreshStatus.APPLIED,
    }),
  );

  renderWithPortalProviders(<ProviderManager />, client);
  expect(screen.getByText(m.chat_provider_catalogStateLayered())).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: m.chat_provider_fillWindows() }));
  const dialog = within(await screen.findByRole('dialog'));
  const submitBtn = dialog.getByRole('button', { name: m.chat_provider_fillWindows() });
  expect(submitBtn.hasAttribute('disabled')).toBe(false);
  fireEvent.click(submitBtn);
  await waitFor(() => expect(refreshSpy).toHaveBeenCalledTimes(1));
  const call = refreshSpy.mock.calls[0]![0];
  expect(call.modelsDevSource).toBeUndefined();
  expect(call.operation).toBe(CatalogRefreshOperation.SUPPLEMENT);
  expect(call.expectedUpdatedAt?.seconds).toBe(1700000000n);
  expect(call.expectedUpdatedAt?.nanos).toBe(123456789);
});

it('preserves unsaved editor draft on CAS conflict, reloads latest nanosecond timestamp, and retries cleanly', async () => {
  setActiveTenantId('team', { userId: 'user' });
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } });
  client.setQueryData(portalQueryKeys.me, { user: { id: 'user' } });
  client.setQueryData(portalQueryKeys.currentTenant('team'), { myRole: 'OWNER' });
  const v1 = create(methods.listProviders.output, {
    items: [
      {
        id: providerId,
        displayName: 'Original Name',
        enabled: true,
        authMode: AuthMode.NONE,
        capabilities: { transport: ProviderTransport.HTTP },
        protocolConfig: { case: 'responses', value: { baseUrl: 'https://proxy.example.org' } },
        hasModelCatalog: true,
        models: [{ id: 'gpt-5', contextWindow: 256000n }],
        updatedAt: { seconds: 50n, nanos: 111222333 },
      },
    ],
  }).items[0]!;
  const v2 = create(methods.getProvider.output, {
    provider: {
      ...v1,
      displayName: 'Remote Update',
      updatedAt: create(TimestampSchema, { seconds: 55n, nanos: 444555666 }),
    },
  }).provider!;
  const v3 = create(methods.updateProvider.output, {
    provider: {
      ...v2,
      displayName: 'My Preserved Draft',
      updatedAt: create(TimestampSchema, { seconds: 60n, nanos: 777888999 }),
    },
  }).provider!;
  const catalog = create(methods.getModelCatalog.output, {
    catalog: { case: 'http', value: { catalog: { models: v1.models } } },
  }).catalog;
  client.setQueryData(providerKey('team', 'user'), [v1]);
  client.setQueryData(modelCatalogKey('team', 'user', providerId), catalog);
  vi.spyOn(providerClient, 'listProviders').mockResolvedValue(create(methods.listProviders.output, { items: [v1] }));
  vi.spyOn(providerClient, 'getModelCatalog').mockResolvedValue(create(methods.getModelCatalog.output, { catalog }));
  const getSpy = vi
    .spyOn(providerClient, 'getProvider')
    .mockResolvedValue(create(methods.getProvider.output, { provider: v2 }));
  const conflictError = new MemohApiError({
    code: 'llmrequests.provider_conflict',
    kind: 'conflict',
    status: 409,
    message: 'stale version',
    retryable: false,
    retryAfterMs: null,
    requestId: null,
    traceId: null,
    fieldViolations: [],
    metadata: {},
    cause: undefined,
  });
  const updateSpy = vi
    .spyOn(providerClient, 'updateProvider')
    .mockRejectedValueOnce(conflictError)
    .mockResolvedValueOnce(create(methods.updateProvider.output, { provider: v3 }));

  renderWithPortalProviders(<ProviderManager />, client);
  fireEvent.click(screen.getByRole('button', { name: m.common_edit() }));
  const dialog = within(await screen.findByRole('dialog'));
  const nameInput = dialog.getByLabelText(m.chat_provider_name()) as HTMLInputElement;
  fireEvent.change(nameInput, { target: { value: 'My Preserved Draft' } });
  fireEvent.click(dialog.getByRole('button', { name: m.common_save() }));

  // First save hits CAS conflict -> draft is preserved and reload prompt appears.
  expect(await dialog.findByText(m.chat_provider_casConflictTitle())).toBeTruthy();
  expect(nameInput.value).toBe('My Preserved Draft');
  expect(updateSpy.mock.calls[0]![0].expectedUpdatedAt?.seconds).toBe(50n);
  expect(updateSpy.mock.calls[0]![0].expectedUpdatedAt?.nanos).toBe(111222333);

  // Reload latest advances CAS baseline while preserving unsaved draft.
  fireEvent.click(dialog.getByRole('button', { name: m.chat_provider_casConflictReload() }));
  await waitFor(() => expect(getSpy).toHaveBeenCalledWith({ providerId }, expect.anything()));
  expect(await dialog.findByText(m.chat_provider_casConflictReloaded())).toBeTruthy();
  expect(nameInput.value).toBe('My Preserved Draft');

  // Saving again sends the refreshed nanosecond timestamp.
  fireEvent.click(dialog.getByRole('button', { name: m.common_save() }));
  await waitFor(() => expect(updateSpy).toHaveBeenCalledTimes(2));
  expect(updateSpy.mock.calls[1]![0].displayName).toBe('My Preserved Draft');
  expect(updateSpy.mock.calls[1]![0].expectedUpdatedAt?.seconds).toBe(55n);
  expect(updateSpy.mock.calls[1]![0].expectedUpdatedAt?.nanos).toBe(444555666);
});

it('handles legacy takeover preview, converts legacy manual models, and confirms with nanosecond CAS', async () => {
  setActiveTenantId('team', { userId: 'user' });
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } });
  client.setQueryData(portalQueryKeys.me, { user: { id: 'user' } });
  client.setQueryData(portalQueryKeys.currentTenant('team'), { myRole: 'OWNER' });
  const legacyProvider = create(methods.listProviders.output, {
    items: [
      {
        id: providerId,
        displayName: 'Legacy Gateway',
        enabled: true,
        authMode: AuthMode.NONE,
        capabilities: { transport: ProviderTransport.HTTP },
        protocolConfig: {
          case: 'responses',
          value: { baseUrl: 'https://legacy.example.org', defaultModel: 'manual-1' },
        },
        hasModelCatalog: true,
        models: [{ id: 'manual-1', contextWindow: 128000n, inputTokenLimit: 100000n }],
        catalogState: CatalogManagementState.LEGACY,
        updatedAt: { seconds: 10n, nanos: 123000456 },
      },
    ],
  }).items[0]!;
  client.setQueryData(providerKey('team', 'user'), [legacyProvider]);
  vi.spyOn(providerClient, 'listProviders').mockResolvedValue(
    create(methods.listProviders.output, { items: [legacyProvider] }),
  );
  const refreshSpy = vi
    .spyOn(providerClient, 'refreshModelCatalog')
    .mockResolvedValueOnce(
      create(methods.refreshModelCatalog.output, {
        provider: legacyProvider,
        status: CatalogRefreshStatus.TAKEOVER_REQUIRED,
        preview: {
          previewToken: 'tok-v1',
          expectedUpdatedAt: { seconds: 10n, nanos: 123000456 },
          addedModelIds: ['gpt-5'],
          removedModelIds: ['old-model'],
          changedModelIds: ['gpt-4o'],
          legacyManualModelIds: ['manual-1'],
          defaultModelChanged: true,
        },
      }),
    )
    .mockResolvedValueOnce(
      create(methods.refreshModelCatalog.output, {
        provider: {
          ...legacyProvider,
          catalogState: CatalogManagementState.LAYERED,
          updatedAt: create(TimestampSchema, { seconds: 20n, nanos: 654321000 }),
        },
        status: CatalogRefreshStatus.APPLIED,
      }),
    );

  renderWithPortalProviders(<ProviderManager />, client);
  expect(screen.getByText(m.chat_provider_catalogStateLegacy())).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: m.chat_provider_refresh() }));

  const dialog = within(await screen.findByRole('dialog'));
  expect(dialog.getByText(m.chat_provider_takeoverTitle())).toBeTruthy();
  expect(dialog.getByText(m.chat_provider_takeoverDefaultChanged())).toBeTruthy();
  expect(dialog.getByText('gpt-5')).toBeTruthy();
  expect(dialog.getByText('old-model')).toBeTruthy();
  expect(dialog.getByText('gpt-4o')).toBeTruthy();
  expect(dialog.getByText('manual-1')).toBeTruthy();

  fireEvent.click(dialog.getByRole('button', { name: m.chat_provider_takeoverKeepExtra() }));
  fireEvent.click(dialog.getByRole('button', { name: m.chat_provider_takeoverConvertRule() }));
  fireEvent.click(dialog.getByRole('button', { name: m.chat_provider_takeoverConfirm() }));

  await waitFor(() => expect(refreshSpy).toHaveBeenCalledTimes(2));
  const confirmCall = refreshSpy.mock.calls[1]![0];
  expect(confirmCall.operation).toBe(CatalogRefreshOperation.CONFIRM_TAKEOVER);
  expect(confirmCall.expectedUpdatedAt?.seconds).toBe(10n);
  expect(confirmCall.expectedUpdatedAt?.nanos).toBe(123000456);
  expect(confirmCall.confirmation).toMatchObject({
    previewToken: 'tok-v1',
    extraModelIds: ['manual-1'],
    modelOverrides: [
      {
        pattern: 'manual-1',
        literal: true,
        set: { contextWindow: 128000n, inputTokenLimit: 100000n },
      },
    ],
  });
});

it('renders provenance badges in EffectiveCatalogList and preserves read-only restrictions', async () => {
  setActiveTenantId('team', { userId: 'user' });
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } });
  client.setQueryData(portalQueryKeys.me, { user: { id: 'user' } });
  client.setQueryData(portalQueryKeys.currentTenant('team'), { myRole: 'OWNER' });
  const readOnlyProvider = create(methods.listProviders.output, {
    items: [
      {
        id: providerId,
        displayName: 'Shared ReadOnly Provider',
        enabled: true,
        readOnly: true,
        authMode: AuthMode.NONE,
        capabilities: { transport: ProviderTransport.HTTP },
        protocolConfig: { case: 'responses', value: { baseUrl: 'https://ro.example.org' } },
        hasModelCatalog: true,
        models: [
          {
            id: 'gpt-5',
            contextWindow: 400000n,
            inputTokenLimit: 272000n,
            maxOutputTokens: 128000n,
            effectiveContextWindowPercent: 90,
            autoCompactionTokenLimit: 240000n,
          },
        ],
        catalogState: CatalogManagementState.LAYERED,
        updatedAt: { seconds: 1n },
      },
    ],
  }).items[0]!;
  const catalog = create(methods.getModelCatalog.output, {
    catalog: {
      case: 'http',
      value: {
        defaultModel: 'gpt-5',
        catalog: { models: readOnlyProvider.models },
        projection: {
          admission: CatalogAdmissionMode.RESTRICTED,
          managementState: CatalogManagementState.LAYERED,
          knownModels: [readOnlyProvider.models[0]!, { id: 'disabled-model', contextWindow: 128000n }],
          provenance: [
            {
              modelId: 'gpt-5',
              fields: {
                context_window: ModelFieldSource.UPSTREAM,
                input_token_limit: ModelFieldSource.REFERENCE,
                supports_reasoning: ModelFieldSource.BUILTIN,
                effective_context_window_percent: ModelFieldSource.OVERRIDE,
                display_name: ModelFieldSource.CLEARED,
              },
            },
          ],
        },
      },
    },
  }).catalog;
  client.setQueryData(providerKey('team', 'user'), [readOnlyProvider]);
  client.setQueryData(modelCatalogKey('team', 'user', providerId), catalog);
  vi.spyOn(providerClient, 'listProviders').mockResolvedValue(
    create(methods.listProviders.output, { items: [readOnlyProvider] }),
  );
  vi.spyOn(providerClient, 'getModelCatalog').mockResolvedValue(create(methods.getModelCatalog.output, { catalog }));

  renderWithPortalProviders(<ProviderManager />, client);
  expect(screen.getByText(m.chat_provider_readOnly())).toBeTruthy();
  expect(screen.queryByRole('button', { name: m.common_edit() })).toBeNull();
  expect(screen.queryByRole('button', { name: m.chat_provider_refresh() })).toBeNull();

  fireEvent.click(screen.getByRole('button', { name: m.chat_provider_catalog() }));
  const dialog = within(await screen.findByRole('dialog'));
  expect(dialog.getByText(`${m.chat_provider_ruleFieldContext()}: ${m.chat_provider_sourceUpstream()}`)).toBeTruthy();
  expect(
    dialog.getByText(`${m.chat_provider_ruleFieldInputLimit()}: ${m.chat_provider_sourceReference()}`),
  ).toBeTruthy();
  expect(
    dialog.getByText(`${m.chat_provider_ruleFieldSupportsReasoning()}: ${m.chat_provider_sourceBuiltin()}`),
  ).toBeTruthy();
  expect(
    dialog.getByText(`${m.chat_provider_ruleFieldEffectivePercent()}: ${m.chat_provider_sourceOverride()}`),
  ).toBeTruthy();
  expect(
    dialog.getByText(`${m.chat_provider_ruleFieldDisplayName()}: ${m.chat_provider_sourceCleared()}`),
  ).toBeTruthy();
  expect(dialog.getByText(m.chat_provider_catalogDisabled())).toBeTruthy();
});

it('recovers from stale takeover confirmation conflict via PREVIEW_TAKEOVER while keeping admin choices', async () => {
  setActiveTenantId('team', { userId: 'user' });
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } });
  client.setQueryData(portalQueryKeys.me, { user: { id: 'user' } });
  client.setQueryData(portalQueryKeys.currentTenant('team'), { myRole: 'OWNER' });
  const legacyProvider = create(methods.listProviders.output, {
    items: [
      {
        id: providerId,
        displayName: 'Legacy Conflict',
        enabled: true,
        authMode: AuthMode.NONE,
        capabilities: { transport: ProviderTransport.HTTP },
        protocolConfig: { case: 'responses', value: { baseUrl: 'https://legacy.example.org' } },
        hasModelCatalog: true,
        models: [{ id: 'manual-keep', contextWindow: 64000n }],
        catalogState: CatalogManagementState.LEGACY,
        updatedAt: { seconds: 10n, nanos: 100 },
      },
    ],
  }).items[0]!;
  client.setQueryData(providerKey('team', 'user'), [legacyProvider]);
  vi.spyOn(providerClient, 'listProviders').mockResolvedValue(
    create(methods.listProviders.output, { items: [legacyProvider] }),
  );
  const staleConflict = new MemohApiError({
    code: 'llmrequests.provider_conflict',
    kind: 'conflict',
    status: 409,
    message: 'stale preview',
    retryable: false,
    retryAfterMs: null,
    requestId: null,
    traceId: null,
    fieldViolations: [],
    metadata: {},
    cause: undefined,
  });
  const refreshSpy = vi
    .spyOn(providerClient, 'refreshModelCatalog')
    .mockResolvedValueOnce(
      create(methods.refreshModelCatalog.output, {
        provider: legacyProvider,
        status: CatalogRefreshStatus.TAKEOVER_REQUIRED,
        preview: {
          previewToken: 'tok-stale',
          expectedUpdatedAt: { seconds: 10n, nanos: 100 },
          legacyManualModelIds: ['manual-keep'],
        },
      }),
    )
    .mockRejectedValueOnce(staleConflict)
    .mockResolvedValueOnce(
      create(methods.refreshModelCatalog.output, {
        provider: {
          ...legacyProvider,
          updatedAt: create(TimestampSchema, { seconds: 12n, nanos: 999888777 }),
        },
        status: CatalogRefreshStatus.PREVIEW_READY,
        preview: {
          previewToken: 'tok-fresh',
          expectedUpdatedAt: { seconds: 12n, nanos: 999888777 },
          legacyManualModelIds: ['manual-keep'],
        },
      }),
    )
    .mockResolvedValueOnce(
      create(methods.refreshModelCatalog.output, {
        provider: {
          ...legacyProvider,
          catalogState: CatalogManagementState.LAYERED,
          updatedAt: create(TimestampSchema, { seconds: 15n, nanos: 1 }),
        },
        status: CatalogRefreshStatus.APPLIED,
      }),
    );

  renderWithPortalProviders(<ProviderManager />, client);
  fireEvent.click(screen.getByRole('button', { name: m.chat_provider_refresh() }));
  const dialog = within(await screen.findByRole('dialog'));
  fireEvent.click(dialog.getByRole('button', { name: m.chat_provider_takeoverKeepExtra() }));
  fireEvent.click(dialog.getByRole('button', { name: m.chat_provider_takeoverConfirm() }));

  // Stale conflict disables confirm and prompts preview refresh while keeping chosen extra ID.
  expect(await dialog.findByText(m.chat_provider_takeoverPreviewStale())).toBeTruthy();
  expect(dialog.getByRole('button', { name: m.chat_provider_takeoverConfirm() }).hasAttribute('disabled')).toBe(true);

  const refreshPreviewBtns = dialog.getAllByRole('button', { name: m.chat_provider_takeoverPreview() });
  fireEvent.click(refreshPreviewBtns[0]!);
  await waitFor(() => expect(refreshSpy).toHaveBeenCalledTimes(3));
  expect(refreshSpy.mock.calls[2]![0].operation).toBe(CatalogRefreshOperation.PREVIEW_TAKEOVER);

  await waitFor(() =>
    expect(dialog.getByRole('button', { name: m.chat_provider_takeoverConfirm() }).hasAttribute('disabled')).toBe(
      false,
    ),
  );
  fireEvent.click(dialog.getByRole('button', { name: m.chat_provider_takeoverConfirm() }));
  await waitFor(() => expect(refreshSpy).toHaveBeenCalledTimes(4));
  expect(refreshSpy.mock.calls[3]![0].expectedUpdatedAt?.seconds).toBe(12n);
  expect(refreshSpy.mock.calls[3]![0].expectedUpdatedAt?.nanos).toBe(999888777);
  expect(refreshSpy.mock.calls[3]![0].confirmation).toMatchObject({
    previewToken: 'tok-fresh',
    extraModelIds: ['manual-keep'],
  });
});

it('edits literal, disable, A+B+C set/clear fields, empty effort wrapper, and rule order in ProviderEditor', async () => {
  setActiveTenantId('team', { userId: 'user' });
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, retry: false } } });
  client.setQueryData(portalQueryKeys.me, { user: { id: 'user' } });
  client.setQueryData(portalQueryKeys.currentTenant('team'), { myRole: 'OWNER' });
  const initialProvider = create(methods.listProviders.output, {
    items: [
      {
        id: providerId,
        displayName: 'Layered Proxy',
        enabled: true,
        authMode: AuthMode.NONE,
        capabilities: { transport: ProviderTransport.HTTP },
        protocolConfig: { case: 'responses', value: { baseUrl: 'https://proxy.example.org' } },
        hasModelCatalog: true,
        models: [{ id: 'vendor/model*', contextWindow: 128000n }],
        catalogState: CatalogManagementState.LAYERED,
        updatedAt: { seconds: 30n, nanos: 222333444 },
      },
    ],
  }).items[0]!;
  const catalog = create(methods.getModelCatalog.output, {
    catalog: {
      case: 'http',
      value: {
        catalog: { models: initialProvider.models },
        projection: {
          admission: CatalogAdmissionMode.RESTRICTED,
          managementState: CatalogManagementState.LAYERED,
          knownModels: initialProvider.models,
        },
      },
    },
  }).catalog;
  client.setQueryData(providerKey('team', 'user'), [initialProvider]);
  client.setQueryData(modelCatalogKey('team', 'user', providerId), catalog);
  vi.spyOn(providerClient, 'listProviders').mockResolvedValue(
    create(methods.listProviders.output, { items: [initialProvider] }),
  );
  vi.spyOn(providerClient, 'getModelCatalog').mockResolvedValue(create(methods.getModelCatalog.output, { catalog }));
  const updateSpy = vi
    .spyOn(providerClient, 'updateProvider')
    .mockResolvedValue(create(methods.updateProvider.output, { provider: initialProvider }));

  const user = userEvent.setup();
  renderWithPortalProviders(<ProviderManager />, client);
  await user.click(screen.getByRole('button', { name: m.common_edit() }));
  const dialog = within(await screen.findByRole('dialog'));
  await user.click(dialog.getByRole('button', { name: m.chat_provider_overrideRuleAdd() }));
  await user.click(dialog.getByRole('button', { name: m.chat_provider_overrideRuleAdd() }));

  const patterns = dialog.getAllByLabelText(m.chat_provider_rulePattern());
  const rule1 = within(patterns[0]!.closest('[data-slot="surface-card"]') as HTMLElement);
  const rule2 = within(patterns[1]!.closest('[data-slot="surface-card"]') as HTMLElement);

  fireEvent.change(patterns[0]!, { target: { value: 'vendor/model*' } });
  await user.click(rule1.getByRole('checkbox', { name: m.chat_provider_ruleLiteral() }));
  await user.click(rule1.getByRole('checkbox', { name: m.chat_provider_ruleDisable() }));
  fireEvent.change(rule1.getByLabelText(m.chat_provider_ruleInputTokenLimit()), { target: { value: '96000' } });
  fireEvent.change(rule1.getByLabelText(m.chat_provider_ruleEffectivePercent()), { target: { value: '85' } });
  fireEvent.change(rule1.getByLabelText(m.chat_provider_ruleAutoCompactionLimit()), { target: { value: '80000' } });
  fireEvent.change(rule1.getByLabelText(m.chat_provider_ruleDisplayName()), { target: { value: 'Exact Star Model' } });
  await user.click(
    rule1.getByRole('button', { name: `${m.chat_provider_ruleStateClear()} ${m.chat_provider_ruleMaxOutputTokens()}` }),
  );
  await user.click(rule1.getAllByRole('button', { name: m.chat_provider_ruleStateSetEmpty() })[0]!);

  fireEvent.change(patterns[1]!, { target: { value: 'second-*' } });
  fireEvent.change(rule2.getByLabelText(m.chat_provider_ruleContextWindow()), { target: { value: '200000' } });
  // Move rule #2 up above rule #1.
  await user.click(rule2.getByRole('button', { name: m.chat_provider_overrideRuleMoveUp({ index: 2 }) }));

  await user.click(dialog.getByRole('button', { name: m.common_save() }));
  await waitFor(() => expect(updateSpy).toHaveBeenCalledTimes(1));
  const req = updateSpy.mock.calls[0]![0];
  expect(req.expectedUpdatedAt?.seconds).toBe(30n);
  expect(req.expectedUpdatedAt?.nanos).toBe(222333444);
  expect(req.modelSettings).toEqual({
    extraModelIds: [],
    modelOverrides: [
      {
        pattern: 'second-*',
        literal: false,
        set: { contextWindow: 200000n },
        clear: [],
        member: ModelMemberAction.UNSPECIFIED,
      },
      {
        pattern: 'vendor/model*',
        literal: true,
        set: {
          inputTokenLimit: 96000n,
          effectiveContextWindowPercent: 85,
          autoCompactionTokenLimit: 80000n,
          displayName: 'Exact Star Model',
          effortLevels: { values: [] },
        },
        clear: [ModelOverrideClearField.MAX_OUTPUT_TOKENS],
        member: ModelMemberAction.DISABLE,
      },
    ],
  });
});
