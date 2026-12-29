import { create } from '@bufbuild/protobuf';
import { AcpUsageStatus, AuthMode, LlmProviderService, OwnerScope, ProviderTransport } from '@memoh/api-sdk';
import { QueryClient } from '@tanstack/react-query';
import { cleanup, fireEvent, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, expect, it, vi } from 'vitest';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { renderWithPortalProviders } from '#shared/api/testProviders';
import { getMessages, setPortalLocale } from '#shared/i18n';
import { setActiveTenantId } from '#shared/session/tenantStore';
import { ProviderManager } from './ProviderManager';
import { modelCatalogKey, providerClient, providerKey } from './providerApi';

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
    await waitFor(() =>
      expect(refresh).toHaveBeenCalledWith(
        fill ? { providerId, modelsDevSource: 'openai' } : { providerId },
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
        contextWindow: 128000n,
        maxOutputTokens: undefined,
        effort: undefined,
        serviceTiers: [],
      },
      {
        pattern: 'google/*',
        contextWindow: 1000000n,
        maxOutputTokens: 65536n,
        effort: { supportedLevels: ['low', 'high'], defaultLevel: 'high' },
        serviceTiers: ['priority'],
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
