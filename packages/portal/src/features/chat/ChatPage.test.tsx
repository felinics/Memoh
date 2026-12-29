import { create } from '@bufbuild/protobuf';
import { AgentChatService, AgentStreamService, ChatOutcome, ProviderTransport } from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, render, screen } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { getMessages, setActiveLocale } from '#shared/i18n';
import { setActiveTenantId } from '#shared/session/tenantStore';
import { ChatPage } from './ChatPage';
import { useChatSessions } from './ChatSessions';
import { chatClient, chatStreamClient } from './chatHistory';
import { rememberSession } from './chatTurn';
import { modelCatalogKey, providerKey } from './providerApi';

vi.mock('@tanstack/react-router', () => ({ useNavigate: () => vi.fn<() => void>() }));

const session = { userId: 'user', tenantId: 'team', conversationId: 'saved', resume: true };
const m = getMessages('en-US');

function Harness() {
  const chats = useChatSessions(true, false);
  return chats ? <ChatPage chats={chats} /> : null;
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  rememberSession(session, true);
  setActiveTenantId(null);
});

it.each([
  { state: { stage: 'await_pending' }, status: m.chat_turn_waiting(), locked: true },
  { state: { turnOpen: true, phase: 'running' }, status: m.chat_turn_continuing(), locked: true },
  { state: { turnOpen: true, phase: '' }, status: m.chat_turn_open(), locked: true },
  { state: { stage: 'completed_success', outcome: ChatOutcome.SUCCESS }, status: '', locked: false },
])('wait projection: page status and model lock for $state', async ({ state, status, locked }) => {
  setActiveLocale('en-US');
  setActiveTenantId(session.tenantId, { userId: session.userId });
  rememberSession(session);
  const page = create(AgentChatService.method.getConversation.output, {
    state: {
      conversationId: session.conversationId,
      initialized: true,
      turnClock: 2n,
      stage: 'tool_completed',
      settings: { providerId: 'provider', model: 'model-a' },
      ...state,
    },
  });
  vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page);
  vi.spyOn(chatStreamClient, 'observe').mockImplementation(async function* (_, options) {
    yield create(AgentStreamService.method.observe.output, { state: page.state });
    const signal = options?.signal;
    if (signal && !signal.aborted) {
      await new Promise((resolve) => signal.addEventListener('abort', resolve, { once: true }));
    }
  });
  const client = new QueryClient({ defaultOptions: { queries: { staleTime: Infinity, gcTime: Infinity } } });
  const models = [
    { id: 'model-a', contextWindow: 256000n },
    { id: 'model-b', contextWindow: 256000n },
  ];
  client.setQueryData(providerKey(session.tenantId, session.userId), [
    {
      id: 'provider',
      displayName: 'Provider',
      enabled: true,
      capabilities: { transport: ProviderTransport.HTTP },
      protocolConfig: { case: 'responses', value: {} },
      hasModelCatalog: true,
      models,
    },
  ]);
  client.setQueryData(modelCatalogKey(session.tenantId, session.userId, 'provider'), {
    case: 'http',
    value: { catalog: { models } },
  });
  render(
    <QueryClientProvider client={client}>
      <Harness />
    </QueryClientProvider>,
  );

  const picker = await screen.findByRole('button', { name: new RegExp(`^${m.chat_model_choose()}`) });
  expect(picker.hasAttribute('disabled')).toBe(locked);
  expect(screen.getByRole('log').textContent).toBe(status);
  const alert = screen.queryByRole('alert');
  expect(alert?.textContent).toBe(status === m.chat_turn_open() ? status + m.common_refresh() : undefined);
});
