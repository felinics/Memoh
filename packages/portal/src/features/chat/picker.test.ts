import { create } from '@bufbuild/protobuf';
import { LlmProviderService, ProviderTransport } from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createElement } from 'react';
import { renderToStaticMarkup } from 'react-dom/server';
import { expect, it } from 'vitest';
import { modelCatalogKey, modelChange, providerKey, useChatProviders, useHttpModel } from './providerApi';

it.each([
  ['responses', undefined],
  ['deepSeekResponses', 'high'],
] as const)('%s persists an explicit effort even when it matches the catalog default', (protocol, effective) => {
  const model = { providerId: 'provider', model: 'model' };
  const choice = { ...model, reasoningEffort: 'high' };
  const models = [
    { id: model.model, contextWindow: 256000n, effort: { supportedLevels: ['high'], defaultLevel: 'high' } },
  ];
  const { items } = create(LlmProviderService.method.listProviders.output, {
    items: [
      {
        id: model.providerId,
        enabled: true,
        capabilities: { transport: ProviderTransport.HTTP },
        protocolConfig: { case: protocol, value: {} },
        hasModelCatalog: true,
        models,
      },
    ],
  });
  const { catalog } = create(LlmProviderService.method.getModelCatalog.output, {
    catalog: { case: 'http', value: { catalog: { models } } },
  });
  const client = new QueryClient();
  client.setQueryData(providerKey(null, null), items);
  client.setQueryData(modelCatalogKey(null, null, model.providerId), catalog);

  function Picker() {
    const providers = useChatProviders();
    const bound = useHttpModel(providers, model, 'bound');
    const selected = useHttpModel(providers, choice, 'bound');
    expect(bound.reasoningEffort).toBeUndefined();
    expect(bound.effectiveLevel).toBe(effective);
    expect(modelChange(bound, choice)).toStrictEqual({ ...choice, serviceTier: undefined });
    expect(selected.effectiveLevel).toBe(choice.reasoningEffort);
    expect(modelChange(selected, choice)).toBeUndefined();
    return null;
  }

  expect.assertions(5);
  renderToStaticMarkup(createElement(QueryClientProvider, { client }, createElement(Picker)));
});
it('supports selecting and switching ACP providers and config overrides in useHttpModel', () => {
  const acpId = 'acp-provider';
  const { items } = create(LlmProviderService.method.listProviders.output, {
    items: [
      {
        id: acpId,
        displayName: 'Local Claude ACP',
        enabled: true,
        capabilities: { transport: ProviderTransport.DEVICE_ACP, supportsContinuation: true },
        protocolConfig: {
          case: 'acp',
          value: {
            environmentId: 'wks_1',
            environmentName: 'MacBook',
            environmentOnline: true,
            command: 'claude',
            defaultConfigOverrides: { model: 'sonnet', thought_level: 'medium' },
            cachedConfigOptions: [
              {
                id: 'model',
                name: 'Model',
                type: 'select',
                currentValue: 'sonnet',
                choices: [
                  { value: 'sonnet', name: 'Sonnet' },
                  { value: 'opus', name: 'Opus' },
                ],
              },
              {
                id: 'thought_level',
                name: 'Thinking',
                type: 'select',
                currentValue: 'medium',
                choices: [
                  { value: 'medium', name: 'Medium' },
                  { value: 'high', name: 'High' },
                ],
              },
            ],
          },
        },
      },
    ],
  });
  const client = new QueryClient();
  client.setQueryData(providerKey(null, null), items);

  function Picker() {
    const providers = useChatProviders();
    const bound = useHttpModel(
      providers,
      { providerId: acpId, model: 'sonnet', acpConfigOverrides: { model: 'sonnet', thought_level: 'medium' } },
      'bound',
    );
    expect(bound.isAcp).toBe(true);
    expect(bound.valid).toBe(true);
    expect(bound.acpOptions).toHaveLength(2);
    expect(
      modelChange(bound, {
        providerId: acpId,
        model: 'sonnet',
        acpConfigOverrides: { model: 'sonnet', thought_level: 'medium' },
      }),
    ).toBeUndefined();
    expect(
      modelChange(bound, {
        providerId: acpId,
        model: 'opus',
        acpConfigOverrides: { model: 'opus', thought_level: 'high' },
      }),
    ).toStrictEqual({
      providerId: acpId,
      model: 'opus',
      acpConfigOverrides: { model: 'opus', thought_level: 'high' },
      replaceAcpConfigOverrides: true,
    });
    return null;
  }

  expect.assertions(5);
  renderToStaticMarkup(createElement(QueryClientProvider, { client }, createElement(Picker)));
});
