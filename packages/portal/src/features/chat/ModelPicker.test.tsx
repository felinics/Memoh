import { ProviderTransport } from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { render } from '@testing-library/react';
import { expect, it, vi } from 'vitest';
import { getMessages } from '#shared/i18n';
import { TargetPicker } from './ModelPicker';
import { modelCatalogKey, providerKey, useChatProviders, useHttpModel, type ModelSelection } from './providerApi';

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
  const models = [{ id: selection.model, effort, serviceTiers: serviceTier ? [serviceTier] : [] }];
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
    return <TargetPicker target={target} onChange={vi.fn<(next: ModelSelection) => void>()} />;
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
