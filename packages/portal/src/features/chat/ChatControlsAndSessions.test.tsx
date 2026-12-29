import { create } from '@bufbuild/protobuf';
import {
  AgentChatService,
  AgentObservationService,
  AgentStreamService,
  ChatOutcome,
  ConversationSummarySchema,
  EnvironmentAvailability,
  ListWorkspacesResponseSchema,
  ProviderTransport,
  WorkspaceLifecycle,
  WorkspaceService,
} from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { observationClient } from '#shared/api/clients';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { setActiveLocale } from '#shared/i18n';
import { setActiveTenantId } from '#shared/session/tenantStore';
import { ChatPage } from './ChatPage';
import { useChatSessions } from './ChatSessions';
import { computeContextUsageMetrics, formatCompactTokenCount } from './ChatStatusMetrics';
import { workspaceClient } from './ChatWorkspace';
import { ConversationBrowser, useConversationDirectory } from './ConversationBrowser';
import { chatClient, chatConversationsKey, chatStreamClient } from './chatHistory';
import { readUrlConversationId, rememberSession, syncUrlConversationId } from './chatTurn';
import { modelCatalogKey, providerKey } from './providerApi';

vi.mock('@tanstack/react-router', () => ({ useNavigate: () => vi.fn<() => void>() }));

const session = { userId: 'user', tenantId: 'team', conversationId: 'conv-1', resume: true };

function Harness() {
  const chats = useChatSessions(true, false);
  return chats ? <ChatPage chats={chats} /> : null;
}

function createTestClient() {
  const client = new QueryClient({
    defaultOptions: { queries: { staleTime: Infinity, gcTime: Infinity, retry: false } },
  });
  const models = [
    { id: 'model-a', contextWindow: 256000n },
    { id: 'model-b', contextWindow: 256000n },
  ];
  client.setQueryData(portalQueryKeys.me, {
    user: { id: session.userId, email: 'u@example.com' },
    tenants: [{ id: session.tenantId, name: 'Team', role: 'OWNER', status: 'ACTIVE' }],
  });
  client.setQueryData(portalQueryKeys.myTenants, {
    items: [
      {
        tenant: { id: session.tenantId, status: 'ACTIVE' },
        member: { tenantId: session.tenantId, userId: session.userId, role: 'OWNER' },
      },
    ],
  });
  client.setQueryData(portalQueryKeys.siteMeta, { capabilities: { features: ['workspace'] } });
  client.setQueryData(portalQueryKeys.currentTenant(session.tenantId), {
    tenant: { id: session.tenantId, status: 'ACTIVE' },
    permissions: ['workspace:use'],
  });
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
  return client;
}

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  rememberSession(session, true);
  setActiveTenantId(null);
  window.history.replaceState(null, '', '/');
});

describe('ChatStatusMetrics', () => {
  it('formats token counts matching Kodex compact rules', () => {
    expect(formatCompactTokenCount(500)).toBe('500t');
    expect(formatCompactTokenCount(12_400)).toBe('12k');
    expect(formatCompactTokenCount(256_000)).toBe('256k');
    expect(formatCompactTokenCount(1_000_000)).toBe('1M');
    expect(formatCompactTokenCount(1_250_000)).toBe('1.25M');
  });

  it('projects usage ratio and falls back to model context window', () => {
    const metrics = computeContextUsageMetrics(
      {
        $typeName: 'memoh.agentsession.v1.ObservedUsage',
        providerId: 'p',
        protocol: 'responses',
        model: 'm',
        totalTokens: 64_000n,
        durationMs: 100n,
        ttftMs: 20n,
        retries: 0,
      },
      256_000n,
    );
    expect(metrics?.label).toBe('64k/256k (25%)');
  });
});

describe('ChatPage controls, metrics, pending steer, live config, workspace switch, and URL deep link', () => {
  it('shows context usage metrics, idle Compact/Resume buttons, and submits Compact/Resume controls', async () => {
    setActiveLocale('en-US');
    setActiveTenantId(session.tenantId, { userId: session.userId });
    rememberSession(session);
    vi.spyOn(observationClient, 'listConversations').mockResolvedValue(
      create(AgentObservationService.method.listConversations.output, { items: [] }),
    );
    const page = create(AgentChatService.method.getConversation.output, {
      state: {
        conversationId: session.conversationId,
        initialized: true,
        turnClock: 2n,
        stage: 'completed_success',
        outcome: ChatOutcome.SUCCESS,
        settings: { providerId: 'provider', model: 'model-a' },
        latestUsage: { totalTokens: 64_000n, contextWindowTokens: 256_000n },
      },
    });
    vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page);
    vi.spyOn(chatStreamClient, 'observe').mockImplementation(async function* (_, options) {
      yield create(AgentStreamService.method.observe.output, { state: page.state });
      if (options?.signal && !options.signal.aborted) {
        await new Promise((resolve) => options.signal?.addEventListener('abort', resolve, { once: true }));
      }
    });
    vi.spyOn(chatStreamClient, 'watchTurn').mockImplementation(async function* () {
      yield create(AgentStreamService.method.watchTurn.output, {
        event: { case: 'controlApplied', value: {} },
      });
    });
    const submitSpy = vi.spyOn(chatClient, 'submitControl').mockImplementation(async (req) =>
      create(AgentChatService.method.submitControl.output, {
        conversationId: req.conversationId ?? '',
        messageId: req.messageId ?? '',
      }),
    );

    render(
      <QueryClientProvider client={createTestClient()}>
        <Harness />
      </QueryClientProvider>,
    );

    expect((await screen.findByTestId('chat-context-metrics')).textContent).toContain('64k/256k (25%)');
    const compactBtn = screen.getByRole('button', { name: 'Compact' });
    expect(screen.getByRole('button', { name: 'Resume' })).toBeTruthy();
    fireEvent.click(compactBtn);
    await waitFor(() => expect(submitSpy).toHaveBeenCalledTimes(1));
    expect(submitSpy.mock.calls[0][0].action).toEqual({ case: 'compact', value: { resume: false } });
  });

  it('shows pending steer summaries, cancels queued item, and keeps model picker enabled during active customer turn', async () => {
    setActiveLocale('en-US');
    setActiveTenantId(session.tenantId, { userId: session.userId });
    rememberSession(session);
    vi.spyOn(observationClient, 'listConversations').mockResolvedValue(
      create(AgentObservationService.method.listConversations.output, { items: [] }),
    );
    const page = create(AgentChatService.method.getConversation.output, {
      state: {
        conversationId: session.conversationId,
        initialized: true,
        turnClock: 3n,
        turnOpen: true,
        canAppend: true,
        phase: 'streaming',
        activeMessageId: 'active-1',
        pending: [{ messageId: 'queued-1', text: 'Follow up question' }],
        settings: { providerId: 'provider', model: 'model-a' },
      },
    });
    vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page);
    vi.spyOn(chatStreamClient, 'observe').mockImplementation(async function* (_, options) {
      yield create(AgentStreamService.method.observe.output, { state: page.state });
      if (options?.signal && !options.signal.aborted) {
        await new Promise((resolve) => options.signal?.addEventListener('abort', resolve, { once: true }));
      }
    });
    vi.spyOn(chatStreamClient, 'watchTurn').mockImplementation(async function* (_, options) {
      if (options?.signal && !options.signal.aborted) {
        await new Promise((resolve) => options.signal?.addEventListener('abort', resolve, { once: true }));
      }
      yield* [];
    });
    const cancelSpy = vi
      .spyOn(chatClient, 'cancelPendingInput')
      .mockResolvedValue(create(AgentChatService.method.cancelPendingInput.output, { removed: true }));

    render(
      <QueryClientProvider client={createTestClient()}>
        <Harness />
      </QueryClientProvider>,
    );

    const pendingCard = await screen.findByTestId('chat-pending-steer');
    expect(pendingCard.textContent).toContain('Follow up question');
    const picker = screen.getByRole('button', { name: /^Choose a model/ });
    expect(picker.hasAttribute('disabled')).toBe(false);

    fireEvent.click(screen.getByRole('button', { name: 'Cancel queued message' }));
    await waitFor(() =>
      expect(cancelSpy).toHaveBeenCalledWith(
        { conversationId: session.conversationId, messageId: 'queued-1' },
        expect.anything(),
      ),
    );
  });

  it('supports mid-session workspace switching with remote directory browsing', async () => {
    setActiveLocale('en-US');
    setActiveTenantId(session.tenantId, { userId: session.userId });
    rememberSession(session);
    vi.spyOn(observationClient, 'listConversations').mockResolvedValue(
      create(AgentObservationService.method.listConversations.output, { items: [] }),
    );
    const wsId = 'wks_01h455vb4pex5vsknk084sn02q';
    const page = create(AgentChatService.method.getConversation.output, {
      state: {
        conversationId: session.conversationId,
        initialized: true,
        turnClock: 2n,
        stage: 'completed_success',
        outcome: ChatOutcome.SUCCESS,
        settings: { providerId: 'provider', model: 'model-a' },
      },
    });
    vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page);
    vi.spyOn(chatStreamClient, 'observe').mockImplementation(async function* (_, options) {
      yield create(AgentStreamService.method.observe.output, { state: page.state });
      if (options?.signal && !options.signal.aborted) {
        await new Promise((resolve) => options.signal?.addEventListener('abort', resolve, { once: true }));
      }
    });
    vi.spyOn(workspaceClient, 'listWorkspaces').mockResolvedValue(
      create(ListWorkspacesResponseSchema, {
        items: [
          {
            id: wsId,
            name: 'DevBox',
            lifecycle: WorkspaceLifecycle.REGISTERED,
            environment: { availability: EnvironmentAvailability.ONLINE, files: true },
          },
        ],
      }),
    );
    vi.spyOn(workspaceClient, 'browseDirectory').mockResolvedValue(
      create(WorkspaceService.method.browseDirectory.output, {
        resolvedPath: '/home/dev',
        parentPath: '/home',
        entries: [{ name: 'repo', path: '/home/dev/repo', isDir: true }],
      }),
    );
    const submitSpy = vi.spyOn(chatClient, 'submitControl').mockImplementation(async (req) =>
      create(AgentChatService.method.submitControl.output, {
        conversationId: req.conversationId ?? '',
        messageId: req.messageId ?? '',
      }),
    );
    vi.spyOn(chatStreamClient, 'watchTurn').mockImplementation(async function* () {
      yield create(AgentStreamService.method.watchTurn.output, {
        event: { case: 'controlApplied', value: {} },
      });
    });

    render(
      <QueryClientProvider client={createTestClient()}>
        <Harness />
      </QueryClientProvider>,
    );

    fireEvent.click(await screen.findByRole('button', { name: 'Change workspace' }));
    const radio = await screen.findByRole('radio');
    fireEvent.click(radio);
    const repoBtn = await screen.findByRole('button', { name: 'repo' });
    fireEvent.click(repoBtn);
    fireEvent.click(screen.getByRole('button', { name: 'Use workspace' }));
    await waitFor(() => expect(submitSpy).toHaveBeenCalledTimes(1));
    expect(submitSpy.mock.calls[0][0].action).toEqual({
      case: 'config',
      value: { workspaceId: wsId, workingDirectory: '/home/dev/repo', clearWorkspace: false, resume: false },
    });
  });

  it('reads and syncs /chat?conversation=<id> URL query parameter', () => {
    window.history.replaceState(null, '', '/chat?conversation=deep-link-id');
    expect(readUrlConversationId()).toBe('deep-link-id');
    syncUrlConversationId('next-conv-id');
    expect(window.location.search).toBe('?conversation=next-conv-id');
    syncUrlConversationId(null);
    expect(window.location.search).toBe('');
  });

  it('supports Revert and Fork actions on committed history messages', async () => {
    setActiveLocale('en-US');
    setActiveTenantId(session.tenantId, { userId: session.userId });
    rememberSession(session);
    vi.spyOn(observationClient, 'listConversations').mockResolvedValue(
      create(AgentObservationService.method.listConversations.output, { items: [] }),
    );
    const page = create(AgentChatService.method.getConversation.output, {
      state: {
        conversationId: session.conversationId,
        initialized: true,
        revertClock: 1n,
        headCommitIndex: 3n,
        turnClock: 2n,
        stage: 'completed_success',
        outcome: ChatOutcome.SUCCESS,
        settings: { providerId: 'provider', model: 'model-a' },
      },
      items: [
        {
          pos: { commitIndex: 2n, partIndex: 0 },
          content: { case: 'user', value: { messageId: 'm-1', text: 'Original prompt' } },
        },
        {
          pos: { commitIndex: 3n, partIndex: 0 },
          content: { case: 'finalText', value: 'Assistant reply' },
        },
      ],
    });
    const revertedPage = create(AgentChatService.method.getConversation.output, {
      state: {
        conversationId: session.conversationId,
        initialized: true,
        revertClock: 2n,
        headCommitIndex: 2n,
        turnClock: 2n,
        stage: 'completed_success',
        outcome: ChatOutcome.SUCCESS,
        settings: { providerId: 'provider', model: 'model-a' },
      },
      items: [page.items[0]],
    });
    let reverted = false;
    vi.spyOn(chatClient, 'getConversation').mockImplementation(async () => (reverted ? revertedPage : page));
    vi.spyOn(chatStreamClient, 'observe').mockImplementation(async function* (_, options) {
      yield create(AgentStreamService.method.observe.output, { state: page.state });
      if (options?.signal && !options.signal.aborted) {
        await new Promise((resolve) => options.signal?.addEventListener('abort', resolve, { once: true }));
      }
    });
    const revertSpy = vi.spyOn(chatClient, 'revertConversation').mockImplementation(async () => {
      reverted = true;
      return create(AgentChatService.method.revertConversation.output, { state: revertedPage.state });
    });
    const forkSpy = vi.spyOn(chatClient, 'forkConversation').mockResolvedValue(
      create(AgentChatService.method.forkConversation.output, {
        conversationId: 'forked-conv',
        state: revertedPage.state,
      }),
    );

    render(
      <QueryClientProvider client={createTestClient()}>
        <Harness />
      </QueryClientProvider>,
    );

    const actionTriggers = await screen.findAllByRole('button', { name: 'Message actions' });
    expect(actionTriggers.length).toBeGreaterThanOrEqual(2);
    fireEvent.click(actionTriggers[0]);
    fireEvent.click(await screen.findByText('Revert to here'));
    fireEvent.click(await screen.findByRole('button', { name: 'Revert' }));
    await waitFor(() =>
      expect(revertSpy).toHaveBeenCalledWith(
        {
          conversationId: session.conversationId,
          expectedRevertClock: 1n,
          targetCommitIndex: 2n,
          resume: false,
        },
        expect.anything(),
      ),
    );

    await waitFor(() => expect(screen.queryByText('Assistant reply')).toBeNull());
    const nextTriggers = await screen.findAllByRole('button', { name: 'Message actions' });
    fireEvent.click(nextTriggers[0]);
    fireEvent.click(await screen.findByText('Fork from here'));
    await waitFor(() =>
      expect(forkSpy).toHaveBeenCalledWith(
        expect.objectContaining({
          conversationId: session.conversationId,
          expectedRevertClock: 2n,
          targetCommitIndex: 2n,
        }),
        expect.anything(),
      ),
    );
  });
});

describe('ConversationBrowser session management', () => {
  it('prefers custom title over preview and toggles archived filter', async () => {
    setActiveLocale('en-US');
    setActiveTenantId(session.tenantId, { userId: session.userId });
    const client = new QueryClient({ defaultOptions: { queries: { gcTime: 0, retry: false } } });
    const item = create(ConversationSummarySchema, {
      conversationId: 'c1',
      title: 'Custom Session Name',
      preview: 'First message text',
    });
    client.setQueryData(chatConversationsKey(session), {
      pages: [{ items: [item], nextPageToken: '', startedAt: 1 }],
      pageParams: [''],
    });
    const listSpy = vi
      .spyOn(observationClient, 'listConversations')
      .mockResolvedValue(create(AgentObservationService.method.listConversations.output, { items: [item] }));
    const setIncludeArchived = vi.fn<(value: boolean) => void>();
    function BrowserHarness() {
      const directory = useConversationDirectory(session, true, 0, new Map(), false, setIncludeArchived);
      return <ConversationBrowser conversationID="c1" directory={directory} onSelect={() => {}} />;
    }
    render(
      <QueryClientProvider client={client}>
        <BrowserHarness />
      </QueryClientProvider>,
    );
    expect(screen.getByText('Custom Session Name')).toBeTruthy();
    expect(screen.queryByText('First message text')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Show archived sessions' }));
    expect(setIncludeArchived).toHaveBeenCalledWith(true);
    expect(listSpy).not.toHaveBeenCalled();
  });
});
