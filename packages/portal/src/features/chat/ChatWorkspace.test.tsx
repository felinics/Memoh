import { create } from '@bufbuild/protobuf';
import {
  AgentChatService,
  AgentStreamService,
  EnvironmentAvailability,
  ListWorkspacesResponseSchema,
  ProviderTransport,
  WorkspaceLifecycle,
} from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { createMemoryHistory, createRootRoute, createRouter, RouterProvider } from '@tanstack/react-router';
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { useContext } from 'react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { PortalErrorProvider } from '#shared/api/errorContext';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { setActiveLocale } from '#shared/i18n';
import { setActiveTenantId } from '#shared/session/tenantStore';
import { ChatPage } from './ChatPage';
import { ChatSessions, useChatSessions } from './ChatSessions';
import { workspaceClient } from './ChatWorkspace';
import { chatClient, chatStreamClient } from './chatHistory';
import { rememberSession } from './chatTurn';
import { modelCatalogKey, providerKey } from './providerApi';

vi.mock('./ConversationBrowser', () => ({
  useConversationDirectory: () => ({ byId: new Map(), firstPageStartedAt: 0 }),
}));
vi.mock('#shared/api/transport', () => ({
  TENANT_ID_HEADER: 'X-Tenant-Id',
  portalTransport: {
    stream: (_method: unknown, signal: AbortSignal) =>
      new Promise((_, reject) => signal.addEventListener('abort', () => reject(signal.reason), { once: true })),
  },
}));

const tenant = { id: 'team', status: 'ACTIVE' };
const identity = { tenantId: tenant.id, userId: 'user' };
const target = { providerId: 'provider', model: 'model' };
const machine = {
  id: 'wks_01h455vb4pex5vsknk084sn02q',
  name: 'Project',
  lifecycle: WorkspaceLifecycle.REGISTERED,
  environment: { availability: EnvironmentAvailability.ONLINE },
};
const offline = {
  ...machine,
  environment: { availability: EnvironmentAvailability.OFFLINE },
};
const accessKey = portalQueryKeys.currentTenant(tenant.id);
const access = { tenant, permissions: ['workspace:use'] };

function ChatRoute() {
  const chats = useContext(ChatSessions);
  return chats && <ChatPage chats={chats} />;
}

function composer() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity } } });
  client.setQueryData(portalQueryKeys.siteMeta, { capabilities: { features: ['workspace'] } });
  client.setQueryData(portalQueryKeys.myTenants, { items: [{ tenant, member: { ...identity, role: 'MEMBER' } }] });
  client.setQueryData(accessKey, access);
  const models = [{ id: target.model, contextWindow: 256000n }];
  client.setQueryData(providerKey(tenant.id, identity.userId), [
    {
      id: target.providerId,
      displayName: 'Provider',
      enabled: true,
      capabilities: { transport: ProviderTransport.HTTP },
      protocolConfig: { case: 'responses', value: {} },
      hasModelCatalog: true,
      models,
    },
  ]);
  client.setQueryData(modelCatalogKey(tenant.id, identity.userId, target.providerId), {
    case: 'http',
    value: { catalog: { models } },
  });
  const router = createRouter({ routeTree: createRootRoute({ component: ChatRoute }), history: createMemoryHistory() });
  function Page({ conversationId }: { conversationId?: string }) {
    const chats = useChatSessions(true, false);
    if (!chats) return null;
    const session = conversationId ? { ...chats.session, conversationId } : chats.session;
    return (
      <ChatSessions value={{ ...chats, session, selection: target }}>
        <RouterProvider router={router} />
      </ChatSessions>
    );
  }
  const { rerender } = render(<Page />, {
    wrapper: ({ children }) => (
      <PortalErrorProvider>
        <QueryClientProvider client={client}>{children}</QueryClientProvider>
      </PortalErrorProvider>
    ),
  });
  return { client, switchTo: (id?: string) => rerender(<Page conversationId={id} />) };
}

beforeEach(() => {
  setActiveLocale('en-US');
  setActiveTenantId(tenant.id, { userId: identity.userId });
  vi.spyOn(workspaceClient, 'listWorkspaces').mockResolvedValue(
    create(ListWorkspacesResponseSchema, { items: [machine] }),
  );
});
afterEach(() => {
  cleanup();
  rememberSession({ ...identity, conversationId: '', resume: false }, true);
  setActiveTenantId(null);
  vi.restoreAllMocks();
});

async function click(name: string) {
  fireEvent.click(await screen.findByRole('button', { name }));
}

async function pick(connection = 'Connected') {
  const radio = await screen.findByRole('radio', { name: /Project/ });
  expect(radio.closest('label')?.textContent).toContain(connection);
  expect(radio).toHaveProperty('checked', false);
  fireEvent.click(radio);
  const path = screen.getByRole('textbox', { name: 'Working directory' });
  expect(path).toHaveProperty('value', '.');
  fireEvent.change(path, { target: { value: '/project source' } });
  await click('Use workspace');
  await screen.findByText('/project source');
  expect(screen.getByText(connection)).toBeTruthy();
}

function mockTurns() {
  const send = vi
    .spyOn(chatClient, 'submitControl')
    .mockImplementation(async ({ conversationId, messageId }) =>
      create(AgentChatService.method.submitControl.output, { conversationId, messageId }),
    );
  vi.spyOn(chatClient, 'getConversation').mockImplementation(async ({ conversationId }) =>
    create(AgentChatService.method.getConversation.output, {
      state: { conversationId, initialized: true, turnClock: BigInt(send.mock.calls.length), settings: target },
      recordedMessageIds: send.mock.calls.map(([request]) => request.messageId ?? ''),
    }),
  );
  vi.spyOn(chatStreamClient, 'watchTurn').mockImplementation(async function* () {
    yield create(AgentStreamService.method.watchTurn.output, {
      event: { case: 'completedTurnClock', value: BigInt(send.mock.calls.length) },
    });
  });
  return send;
}

it('pages through registrations and sends an offline workspace only with the first input', async () => {
  const list = vi
    .mocked(workspaceClient.listWorkspaces)
    .mockResolvedValueOnce(
      create(ListWorkspacesResponseSchema, {
        nextPageToken: 'next',
        items: [{ ...machine, id: 'disabled', lifecycle: WorkspaceLifecycle.DISABLED }],
      }),
    )
    .mockResolvedValueOnce(create(ListWorkspacesResponseSchema, { items: [offline] }));
  const send = mockTurns();
  composer();
  const input = await screen.findByRole('textbox', { name: 'Write a message' });
  fireEvent.change(input, { target: { value: 'first' } });
  expect(list).not.toHaveBeenCalled();
  await click('Choose a workspace');
  await screen.findByText('No workspaces on this page can be selected.');
  expect(screen.getByText('Workspace disabled')).toBeTruthy();
  expect(list).toHaveBeenCalledTimes(1);
  expect(screen.queryByRole('radio')).toBeNull();
  expect(screen.getByRole('button', { name: 'Use workspace' })).toHaveProperty('disabled', true);
  await click('Next');
  await pick('No active connection');
  expect(list.mock.calls.map(([request]) => request.pageToken)).toEqual(['', 'next']);
  expect(list.mock.calls[1][1]?.headers).toEqual({ 'X-Tenant-Id': tenant.id });
  expect(send).not.toHaveBeenCalled();
  await click('Send message');
  await waitFor(() => expect(send).toHaveBeenCalledTimes(1));
  expect(send.mock.calls[0][0].action).toEqual({
    case: 'input',
    value: { ...target, text: 'first', workspaceId: machine.id, workingDirectory: '/project source' },
  });
  expect(screen.queryByText('/project source')).toBeNull();
  expect(screen.queryByText('Choose a workspace')).toBeNull();
  fireEvent.change(input, { target: { value: 'second' } });
  await waitFor(() => expect(screen.getByRole('button', { name: 'Send message' })).toHaveProperty('disabled', false));
  await click('Send message');
  await waitFor(() => expect(send).toHaveBeenCalledTimes(2));
  expect(send.mock.calls[1][0].action).toEqual({ case: 'input', value: { text: 'second' } });
});

it('offers every registered workspace regardless of connection details or supported operations', async () => {
  const files = { ...machine, environment: { ...machine.environment, files: true, os: 'windows' } };
  vi.mocked(workspaceClient.listWorkspaces).mockResolvedValueOnce(
    create(ListWorkspacesResponseSchema, {
      items: [
        files,
        { ...machine, id: 'unknown', name: 'Unknown', environment: { availability: EnvironmentAvailability.UNKNOWN } },
        { ...machine, id: 'missing', name: 'Missing', environment: undefined },
        { ...machine, id: 'neither', name: 'Neither' },
        {
          ...machine,
          id: 'commands',
          name: 'Commands',
          environment: { ...machine.environment, process: true, os: 'windows' },
        },
      ],
    }),
  );
  const send = mockTurns();
  composer();
  fireEvent.change(await screen.findByRole('textbox', { name: 'Write a message' }), { target: { value: 'edit' } });
  await click('Choose a workspace');
  const radios = await screen.findAllByRole('radio');
  expect(radios).toHaveLength(5);
  expect(screen.getAllByText('Connection status unknown')).toHaveLength(2);
  for (const radio of radios.slice(1)) {
    fireEvent.click(radio);
    expect(radio).toHaveProperty('checked', true);
    expect(screen.getByRole('button', { name: 'Use workspace' })).toHaveProperty('disabled', false);
  }
  await pick();
  expect(screen.queryByText(/edit files|run commands/i)).toBeNull();
  await click('Send message');
  await waitFor(() => expect(send).toHaveBeenCalledTimes(1));
  expect(send.mock.calls[0][0].action).toEqual({
    case: 'input',
    value: { ...target, text: 'edit', workspaceId: files.id, workingDirectory: '/project source' },
  });
});

it('keeps the confirmed directory when capabilities, member role and connectivity change', async () => {
  const both = {
    ...machine,
    environment: { ...machine.environment, files: true, process: true, os: 'darwin' },
  };
  const list = vi.mocked(workspaceClient.listWorkspaces);
  list.mockResolvedValueOnce(create(ListWorkspacesResponseSchema, { items: [both] }));
  const send = mockTurns();
  const { client } = composer();
  fireEvent.change(await screen.findByRole('textbox', { name: 'Write a message' }), { target: { value: 'hello' } });
  await click('Choose a workspace');
  await pick();
  list.mockResolvedValueOnce(
    create(ListWorkspacesResponseSchema, {
      items: [{ ...machine, name: 'Renamed' }],
    }),
  );
  await act(() => client.refetchQueries({ queryKey: [...accessKey, 'chatWorkspaces'] }));
  await screen.findByText('Working directory in Renamed:');
  act(() => {
    client.setQueryData(portalQueryKeys.myTenants, { items: [{ tenant, member: { ...identity, role: 'ADMIN' } }] });
  });
  list.mockResolvedValueOnce(create(ListWorkspacesResponseSchema, { items: [offline] }));
  await act(() => client.refetchQueries({ queryKey: [...accessKey, 'chatWorkspaces'] }));
  await screen.findByText('No active connection');
  expect(screen.getByText('/project source')).toBeTruthy();
  await click('Send message');
  await waitFor(() => expect(send).toHaveBeenCalledTimes(1));
  expect(send.mock.calls[0][0].action).toEqual({
    case: 'input',
    value: { ...target, text: 'hello', workspaceId: machine.id, workingDirectory: '/project source' },
  });
});

it('does not send a workspace after cancelling or clearing the selection', async () => {
  const send = mockTurns();
  composer();
  fireEvent.change(await screen.findByRole('textbox', { name: 'Write a message' }), { target: { value: 'hello' } });
  await click('Choose a workspace');
  fireEvent.click(await screen.findByRole('radio', { name: /Project/ }));
  const path = screen.getByRole('textbox', { name: 'Working directory' });
  for (const value of ['  ', 'a\0b', '\u00e9'.repeat(2049)]) {
    fireEvent.change(path, { target: { value } });
    expect(screen.getByRole('button', { name: 'Use workspace' })).toHaveProperty('disabled', true);
  }
  await click('Cancel');
  await click('Choose a workspace');
  await pick();
  await click('Clear');
  await click('Send message');
  await waitFor(() => expect(send).toHaveBeenCalledTimes(1));
  expect(send.mock.calls[0][0].action).toEqual({ case: 'input', value: { ...target, text: 'hello' } });
});

it.each([
  { tenantId: 'other', userId: identity.userId },
  { tenantId: tenant.id, userId: 'other' },
])('discards late pages and confirmed choices after switching to $tenantId/$userId', async ({ tenantId, userId }) => {
  let finish!: () => void;
  const pending = new Promise<void>((resolve) => {
    finish = resolve;
  });
  const list = vi.mocked(workspaceClient.listWorkspaces).mockImplementationOnce(async () => {
    await pending;
    return create(ListWorkspacesResponseSchema, { items: [machine] });
  });
  const { client } = composer();
  client.setQueryData(providerKey(tenantId, userId), []);
  await click('Choose a workspace');
  await waitFor(() => expect(list).toHaveBeenCalledTimes(1));
  act(() => setActiveTenantId(tenantId, { userId }));
  expect(list.mock.calls[0][1]?.signal?.aborted).toBe(true);
  await act(async () => finish());
  expect(screen.queryByText(machine.name)).toBeNull();
  act(() => setActiveTenantId(tenant.id, { userId: identity.userId }));
  await screen.findByText('Choose a workspace');
  expect(screen.queryByRole('dialog')).toBeNull();
  expect(list).toHaveBeenCalledTimes(1);
  await click('Choose a workspace');
  await pick();
  act(() => setActiveTenantId(tenantId, { userId }));
  expect(screen.queryByText('/project source')).toBeNull();
  act(() => setActiveTenantId(tenant.id, { userId: identity.userId }));
  await screen.findByText('Choose a workspace');
  expect(screen.queryByText('/project source')).toBeNull();
});

it('drops the choice on a session change or loss of the workspace scope', async () => {
  const send = mockTurns();
  const { client, switchTo } = composer();
  await click('Choose a workspace');
  await pick();
  switchTo('other');
  expect(screen.queryByText('/project source')).toBeNull();
  switchTo();
  fireEvent.change(await screen.findByRole('textbox', { name: 'Write a message' }), { target: { value: 'hello' } });
  await click('Choose a workspace');
  await pick();
  act(() => {
    client.setQueryData(accessKey, { tenant, permissions: [] });
  });
  await waitFor(() => expect(screen.queryByText('/project source')).toBeNull());
  expect(screen.queryByText('Choose a workspace')).toBeNull();
  await click('Send message');
  await waitFor(() => expect(send).toHaveBeenCalledTimes(1));
  expect(send.mock.calls[0][0].action).toEqual({ case: 'input', value: { ...target, text: 'hello' } });
});

it.each([
  { reason: 'no longer visible', items: [] },
  { reason: 'disabled', items: [{ ...machine, lifecycle: WorkspaceLifecycle.DISABLED }] },
])('sends an unbound message when the selected workspace is $reason', async ({ items }) => {
  const send = mockTurns();
  const { client } = composer();
  fireEvent.change(await screen.findByRole('textbox', { name: 'Write a message' }), { target: { value: 'hello' } });
  await click('Choose a workspace');
  await pick();
  vi.mocked(workspaceClient.listWorkspaces).mockResolvedValueOnce(create(ListWorkspacesResponseSchema, { items }));
  await act(() => client.refetchQueries({ queryKey: [...accessKey, 'chatWorkspaces'] }));
  await screen.findByText('Choose a workspace');
  expect(screen.queryByText('/project source')).toBeNull();
  await click('Send message');
  await waitFor(() => expect(send).toHaveBeenCalledTimes(1));
  expect(send.mock.calls[0][0].action).toEqual({ case: 'input', value: { ...target, text: 'hello' } });
});
