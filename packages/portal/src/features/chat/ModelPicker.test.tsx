import { ProviderTransport } from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, fireEvent, render, renderHook, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { useState } from 'react';
import { afterEach, expect, it } from 'vitest';
import { getMessages } from '#shared/i18n';
import { setActiveTenantId } from '#shared/session/tenantStore';
import { ModelPicker, ModelStatus, TargetPicker } from './ModelPicker';
import { ModelMemberAction } from './modelSettings';
import {
  CatalogAdmissionMode,
  CatalogManagementState,
  modelCatalogKey,
  modelChange,
  modelOptions,
  providerKey,
  useChatProviders,
  useHttpModel,
  type ModelSelection,
} from './providerApi';

const m = getMessages();

it.each([
  ['responses', 'none', '', undefined],
  ['responses', 'none', 'auto', undefined],
  ['responses', 'none', 'none', m.chat_control_none()],
  ['responses', 'auto', 'auto', m.chat_control_auto()],
  ['responses', undefined, 'high', m.chat_control_high()],
  ['chatCompletions', 'high', '', undefined],
  ['deepSeekResponses', 'high', '', m.chat_control_high()],
  ['deepSeekResponses', 'high', 'auto', m.chat_control_high()],
] as const)('shows the effort for %s, default %s, saved "%s"', (protocol, defaultLevel, reasoningEffort, label) => {
  const client = new QueryClient();
  const providerId = 'provider';
  const serviceTier = protocol === 'responses' ? 'priority' : undefined;
  const selection = { providerId, model: 'model', reasoningEffort, serviceTier };
  const effort = defaultLevel ? { supportedLevels: [defaultLevel], defaultLevel } : undefined;
  const models = [
    { id: selection.model, contextWindow: 256000n, effort, serviceTiers: serviceTier ? [serviceTier] : [] },
  ];
  client.setQueryData(providerKey(null, null), [
    {
      id: providerId,
      displayName: 'Provider',
      enabled: true,
      capabilities: { transport: ProviderTransport.HTTP },
      protocolConfig: { case: protocol, value: {} },
      hasModelCatalog: true,
      models,
    },
  ]);
  client.setQueryData(modelCatalogKey(null, null, providerId), { case: 'http', value: { catalog: { models } } });

  function Picker() {
    const target = useHttpModel(useChatProviders(), selection, 'bound');
    return <TargetPicker target={target} onChange={() => undefined} />;
  }

  const { getByRole } = render(
    <QueryClientProvider client={client}>
      <Picker />
    </QueryClientProvider>,
  );
  const summary = [selection.model, label, serviceTier && m.chat_tier_fast()].filter(Boolean);
  const title = [...summary, 'Provider'].join('\n');
  const button = getByRole('button');
  expect(button.textContent).toBe(summary.join(''));
  expect(button.title).toBe(title);
  expect(button.getAttribute('aria-label')).toBe(`${m.chat_model_choose()} ${title}`);
});

afterEach(() => {
  cleanup();
  setActiveTenantId(null);
});

const catalog = [undefined, 0n, 128000n, 200000n, 255999n, 256000n, 1000000n].flatMap((contextWindow) =>
  [undefined, false, true].map((supportsTools) => ({
    id: `${contextWindow}-${supportsTools}`,
    contextWindow,
    supportsTools,
  })),
);

it.each([undefined, [], catalog, catalog.toReversed()].map((entries) => ({ entries })))(
  'the current catalog alone determines execution and probe eligibility (%#)',
  ({ entries }) => {
    setActiveTenantId('team', { userId: 'user' });
    const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity } } });
    const selection = { providerId: 'provider', model: entries?.[0]?.id ?? 'custom' };
    const eligible = entries?.filter(
      (entry) => (entry.contextWindow === undefined || entry.contextWindow > 0n) && entry.supportsTools !== false,
    );
    client.setQueryData(providerKey('team', 'user'), [
      {
        id: selection.providerId,
        enabled: true,
        capabilities: { transport: ProviderTransport.HTTP },
        protocolConfig: { case: 'responses', value: {} },
        hasModelCatalog: true,
        models: [{ id: selection.model, contextWindow: 512000n, supportsTools: true }],
      },
    ]);
    client.setQueryData(modelCatalogKey('team', 'user', selection.providerId), {
      case: 'http',
      value: { defaultModel: selection.model, catalog: entries && { models: entries } },
    });
    const { result } = renderHook(
      () => {
        const providers = useChatProviders();
        const chat = useHttpModel(providers, selection, 'chat');
        const bound = useHttpModel(providers, selection, 'bound');
        const probe = useHttpModel(providers, selection, 'probe');
        return { chat, bound, probe };
      },
      { wrapper: ({ children }) => <QueryClientProvider client={client}>{children}</QueryClientProvider> },
    );
    const { chat, bound, probe } = result.current;
    expect([chat.custom, bound.custom]).toEqual([false, false]);
    for (const target of [chat, bound, probe]) {
      const domain = target === probe ? entries : eligible;
      const allowed = domain?.some((entry) => entry.id === selection.model) ?? target === probe;
      expect(target.model).toBe(selection.model);
      expect(target.defaultModel).toBe(allowed ? selection.model : '');
      expect(target.models && [...target.models.keys()]).toEqual(domain?.map((entry) => entry.id));
      expect(target.valid).toBe(allowed);
      expect(target.unavailable).toBe(!allowed);
      expect(target.canSubmit()).toBe(allowed);
    }
  },
);

it.each(['missing', 'empty', 'invalidWindow'])('binding identity survives loss of eligibility (%s)', async (state) => {
  setActiveTenantId('team', { userId: 'user' });
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity } } });
  const providers = ['legacy', 'replacement'].map((id) => {
    const legacy = id === 'legacy';
    const hasModelCatalog = !legacy || state !== 'missing';
    const contextWindow = !legacy ? 128000n : state === 'invalidWindow' ? 0n : 128000n;
    const models = !hasModelCatalog || (legacy && state === 'empty') ? [] : [{ id, contextWindow }];
    client.setQueryData(modelCatalogKey('team', 'user', id), {
      case: 'http',
      value: { defaultModel: id, catalog: hasModelCatalog ? { models } : undefined },
    });
    return {
      id,
      displayName: `${id} connection`,
      enabled: true,
      capabilities: { transport: ProviderTransport.HTTP },
      protocolConfig: { case: 'responses', value: {} },
      hasModelCatalog,
      models,
    };
  });
  client.setQueryData(providerKey('team', 'user'), providers);
  const initial = { providerId: 'legacy', model: 'legacy' };
  function Picker() {
    const [selection, setSelection] = useState<ModelSelection>(initial);
    const providersQuery = useChatProviders();
    const target = useHttpModel(providersQuery, selection, 'bound');
    return (
      <>
        <ModelStatus target={target} bound />
        <TargetPicker target={target} onChange={setSelection} />
        <button disabled={!target.canSubmit()}>Send</button>
      </>
    );
  }
  render(
    <QueryClientProvider client={client}>
      <Picker />
    </QueryClientProvider>,
  );
  const send = screen.getByRole('button', { name: 'Send' });
  expect(send.hasAttribute('disabled')).toBe(true);
  const alert = screen.getByRole('alert');
  expect(alert.textContent?.includes(m.chat_model_noCatalog())).toBe(state === 'missing');
  expect(alert.textContent?.includes(m.chat_model_window())).toBe(state === 'invalidWindow');
  expect(screen.getByRole('button', { name: /legacy/ }).textContent).toContain(initial.model);
  fireEvent.click(screen.getByRole('button', { name: /legacy/ }));
  fireEvent.keyDown(await screen.findByText('replacement connection'), { key: 'ArrowRight' });
  fireEvent.click(await screen.findByText('replacement'));
  await waitFor(() => expect(send.hasAttribute('disabled')).toBe(false));
  expect(screen.queryByRole('alert')).toBeNull();
  expect(screen.getByRole('button', { name: /replacement/ }).textContent).toBe('replacement');
});

it('deduplicates repeated effort levels and service tiers and clears withdrawn options without deadlock', async () => {
  const deduped = modelOptions('responses', {
    $typeName: 'memoh.llmrequests.v1.ModelSpec',
    id: 'gpt-5',
    displayName: 'GPT-5',
    contextWindow: 256000n,
    effort: {
      $typeName: 'memoh.llmrequests.v1.ModelEffort',
      supportedLevels: ['low', 'high', 'high'],
      defaultLevel: 'high',
    },
    serviceTiers: ['default', 'priority', 'priority'],
  });
  expect(deduped.levels.map((item) => item.value)).toEqual(['low', 'high']);
  expect(deduped.defaultLevel).toBe('high');
  expect(deduped.tiers).toEqual(['default', 'priority']);

  setActiveTenantId('team', { userId: 'user' });
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity } } });
  const models = [
    {
      id: 'gpt-5',
      contextWindow: 256000n,
      effort: { supportedLevels: ['low', 'medium'], defaultLevel: 'medium' },
      serviceTiers: ['flex'],
    },
  ];
  client.setQueryData(providerKey('team', 'user'), [
    {
      id: 'prov',
      displayName: 'Proxy',
      enabled: true,
      capabilities: { transport: ProviderTransport.HTTP },
      protocolConfig: { case: 'responses', value: {} },
      hasModelCatalog: true,
      models,
    },
  ]);
  client.setQueryData(modelCatalogKey('team', 'user', 'prov'), {
    case: 'http',
    value: { defaultModel: 'gpt-5', catalog: { models } },
  });

  const changes: unknown[] = [];
  function Picker() {
    const [selection, setSelection] = useState<ModelSelection>({
      providerId: 'prov',
      model: 'gpt-5',
      reasoningEffort: 'high',
      serviceTier: 'priority',
    });
    const target = useHttpModel(useChatProviders(), selection, 'bound');
    return (
      <>
        <ModelStatus target={target} bound />
        <TargetPicker
          target={target}
          onChange={(next) => {
            const delta = modelChange(target, next);
            changes.push(delta);
            setSelection(next);
          }}
        />
      </>
    );
  }

  render(
    <QueryClientProvider client={client}>
      <Picker />
    </QueryClientProvider>,
  );
  expect(screen.getByRole('alert')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: /gpt-5/ }));
  const providerMenu = within(await screen.findByRole('menu'));
  fireEvent.keyDown(providerMenu.getByText('Proxy'), { key: 'ArrowRight' });
  fireEvent.keyDown(await screen.findByRole('menuitem', { name: /gpt-5/ }), { key: 'ArrowRight' });
  fireEvent.keyDown(await screen.findByRole('menuitem', { name: new RegExp(m.chat_control_low()) }), {
    key: 'ArrowRight',
  });
  fireEvent.click(await screen.findByRole('menuitem', { name: m.chat_model_default() }));
  await waitFor(() => expect(screen.queryByRole('alert')).toBeNull());
  expect(changes).toEqual([{ providerId: 'prov', model: 'gpt-5', reasoningEffort: 'low', serviceTier: 'default' }]);
});

function EmptyProbeHarness({ providerId }: { providerId: string }) {
  const target = useHttpModel(useChatProviders(), { providerId }, 'probe');
  return (
    <>
      <ModelStatus target={target} />
      <ModelPicker target={target} onChange={() => undefined} />
    </>
  );
}

function OpenPickerHarness({ providerId }: { providerId: string }) {
  const [selection, setSelection] = useState<ModelSelection>({ providerId });
  const target = useHttpModel(useChatProviders(), selection, 'chat');
  return (
    <>
      <ModelStatus target={target} />
      <ModelPicker target={target} onChange={setSelection} />
      <output data-testid="selected-model">{target.model}</output>
    </>
  );
}

it('distinguishes OPEN custom input, authoritative EMPTY catalog, and RESTRICTED disabled models without silent fallback', async () => {
  setActiveTenantId('team', { userId: 'user' });
  const user = userEvent.setup();

  // 1. OPEN admission allows custom input and still rejects explicitly disabled models.
  const openClient = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity } } });
  openClient.setQueryData(providerKey('team', 'user'), [
    {
      id: 'open-prov',
      displayName: 'Open Proxy',
      enabled: true,
      capabilities: { transport: ProviderTransport.HTTP },
      protocolConfig: { case: 'responses', value: { defaultModel: '' } },
      hasModelCatalog: false,
      models: [],
      modelSettings: {
        extraModelIds: ['known-active'],
        modelOverrides: [{ pattern: 'blocked-model', literal: true, clear: [], member: ModelMemberAction.DISABLE }],
      },
    },
  ]);
  openClient.setQueryData(modelCatalogKey('team', 'user', 'open-prov'), {
    case: 'http',
    value: {
      defaultModel: '',
      modelSettings: {
        extraModelIds: ['known-active'],
        modelOverrides: [{ pattern: 'blocked-model', literal: true, clear: [], member: ModelMemberAction.DISABLE }],
      },
      projection: {
        admission: CatalogAdmissionMode.OPEN,
        managementState: CatalogManagementState.LAYERED,
        knownModels: [{ id: 'known-active', contextWindow: 128000n }],
        provenance: [],
      },
    },
  });
  const openRender = renderHook(
    () => {
      const providers = useChatProviders();
      const adHoc = useHttpModel(providers, { providerId: 'open-prov', model: 'ad-hoc-v2', custom: true }, 'chat');
      const blocked = useHttpModel(
        providers,
        { providerId: 'open-prov', model: 'blocked-model', custom: true },
        'chat',
      );
      return { adHoc, blocked };
    },
    { wrapper: ({ children }) => <QueryClientProvider client={openClient}>{children}</QueryClientProvider> },
  );
  expect(openRender.result.current.adHoc.admission).toBe(CatalogAdmissionMode.OPEN);
  expect(openRender.result.current.adHoc.custom).toBe(true);
  expect(openRender.result.current.adHoc.valid).toBe(true);
  expect(openRender.result.current.blocked.model).toBe('blocked-model');
  expect(openRender.result.current.blocked.modelDisabled).toBe(true);
  expect(openRender.result.current.blocked.valid).toBe(false);

  // OPEN admission renders known choice + custom entry option and switches cleanly into custom input.
  render(
    <QueryClientProvider client={openClient}>
      <OpenPickerHarness providerId="open-prov" />
    </QueryClientProvider>,
  );
  const openSelect = screen.getByRole('combobox');
  await user.click(openSelect);
  await user.click(await screen.findByRole('option', { name: m.chat_model_custom() }));
  const customBox = await screen.findByRole('textbox', { name: m.chat_provider_probeModel() });
  fireEvent.change(customBox, { target: { value: 'ad-hoc-open-model' } });
  expect(screen.getByTestId('selected-model').textContent).toBe('ad-hoc-open-model');
  cleanup();

  // 2. EMPTY admission denies all models and disables ModelPicker even if extraModelIds exist.
  const emptyClient = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity } } });
  emptyClient.setQueryData(providerKey('team', 'user'), [
    {
      id: 'empty-prov',
      displayName: 'Empty Proxy',
      enabled: true,
      capabilities: { transport: ProviderTransport.HTTP },
      protocolConfig: { case: 'responses', value: { defaultModel: 'extra-1' } },
      hasModelCatalog: true,
      models: [],
      modelSettings: { extraModelIds: ['extra-1'], modelOverrides: [] },
    },
  ]);
  emptyClient.setQueryData(modelCatalogKey('team', 'user', 'empty-prov'), {
    case: 'http',
    value: {
      defaultModel: '',
      catalog: { models: [] },
      modelSettings: { extraModelIds: ['extra-1'], modelOverrides: [] },
      projection: {
        admission: CatalogAdmissionMode.EMPTY,
        managementState: CatalogManagementState.LAYERED,
        knownModels: [],
        provenance: [],
      },
    },
  });
  render(
    <QueryClientProvider client={emptyClient}>
      <EmptyProbeHarness providerId="empty-prov" />
    </QueryClientProvider>,
  );
  expect(screen.getByRole('alert').textContent).toContain(m.chat_model_empty());
  expect(
    screen.getByRole('combobox').hasAttribute('disabled') ||
      screen.getByRole('combobox').getAttribute('aria-disabled') === 'true',
  ).toBe(true);
  cleanup();

  // 3. RESTRICTED admission keeps a disabled configured default instead of silently switching to the first active model.
  const restrictedClient = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity } } });
  restrictedClient.setQueryData(providerKey('team', 'user'), [
    {
      id: 'rest-prov',
      displayName: 'Restricted Proxy',
      enabled: true,
      capabilities: { transport: ProviderTransport.HTTP },
      protocolConfig: { case: 'responses', value: { defaultModel: 'disabled-default' } },
      hasModelCatalog: true,
      models: [{ id: 'first-active', contextWindow: 128000n }],
      modelSettings: {
        extraModelIds: [],
        modelOverrides: [{ pattern: 'disabled-default', literal: true, clear: [], member: ModelMemberAction.DISABLE }],
      },
    },
  ]);
  restrictedClient.setQueryData(modelCatalogKey('team', 'user', 'rest-prov'), {
    case: 'http',
    value: {
      defaultModel: '',
      catalog: { models: [{ id: 'first-active', contextWindow: 128000n }] },
      modelSettings: {
        extraModelIds: [],
        modelOverrides: [{ pattern: 'disabled-default', literal: true, clear: [], member: ModelMemberAction.DISABLE }],
      },
      projection: {
        admission: CatalogAdmissionMode.RESTRICTED,
        managementState: CatalogManagementState.LAYERED,
        knownModels: [
          { id: 'disabled-default', contextWindow: 128000n },
          { id: 'first-active', contextWindow: 128000n },
        ],
        provenance: [],
      },
    },
  });
  const onChangeSpy: ModelSelection[] = [];
  function RestrictedHarness() {
    const target = useHttpModel(useChatProviders(), { providerId: 'rest-prov' }, 'probe');
    return (
      <>
        <ModelStatus target={target} />
        <ModelPicker target={target} onChange={(next) => onChangeSpy.push(next)} />
        <button disabled={!target.valid}>Probe</button>
      </>
    );
  }
  render(
    <QueryClientProvider client={restrictedClient}>
      <RestrictedHarness />
    </QueryClientProvider>,
  );
  expect(screen.getByRole('alert').textContent).toContain(m.chat_model_disabled());
  expect(screen.getByRole('combobox').textContent).toContain('disabled-default');
  expect(screen.getByRole('combobox').textContent).not.toContain('first-active');
  expect(screen.getByRole('button', { name: 'Probe' }).hasAttribute('disabled')).toBe(true);
  expect(onChangeSpy).toHaveLength(0);
});
