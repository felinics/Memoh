import { create } from '@bufbuild/protobuf';
import {
  AgentChatService,
  AgentObservationService,
  AgentStreamService,
  ChatItemSchema,
  ChatPositionSchema,
  ChatSubagentEventKind,
  ChatWorkGroupSchema,
  ConversationSummarySchema,
  ConversationStateSchema,
  type ConversationState,
  type ChatPosition,
  GetChatWorkResponseSchema,
  MemohApiError,
  ObservedSettingsSchema,
  PendingAskSchema,
  ProviderTransport,
  type ApiErrorKind,
  type ChatItem,
} from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { StrictMode, useContext, useEffect, type ReactNode } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { observationClient } from '#shared/api/clients';
import { PortalErrorProvider } from '#shared/api/errorContext';
import { getMessages, setActiveLocale } from '#shared/i18n';
import { setActiveTenantId } from '#shared/session/tenantStore';
import { ChatPage } from './ChatPage';
import { ChatSessions, useChatSessions } from './ChatSessions';
import {
  chatClient,
  chatStreamClient,
  isAccessLostError,
  isReturnWithdrawalError,
  type ChatSession,
  type ConversationView,
  type DirectoryItem,
} from './chatHistory';
import {
  RETURN_SNAPSHOT_MAX_BYTES,
  RETURN_SNAPSHOT_MAX_ITEMS,
  RETURN_SNAPSHOT_TTL_MS,
  captureReturnSnapshot,
  isReturnSnapshotFresh,
  type ChatReturnSnapshot,
} from './chatReturn';
import { rememberSession } from './chatTurn';
import { modelCatalogKey, providerClient, providerKey } from './providerApi';

const directory = vi.hoisted(() => new Map<string, DirectoryItem>());

vi.mock('@tanstack/react-router', () => ({ useNavigate: () => vi.fn<() => void>() }));
vi.mock('./ConversationBrowser', () => ({
  useConversationDirectory: () => ({ byId: directory, firstPageStartedAt: 0 }),
}));
vi.mock('#shared/api/transport', () => ({
  TENANT_ID_HEADER: 'X-Tenant-Id',
  portalTransport: {
    stream: (_method: unknown, signal: AbortSignal) =>
      new Promise((_, reject) => signal.addEventListener('abort', () => reject(signal.reason), { once: true })),
  },
}));

const m = getMessages('en-US');
const convOutput = AgentChatService.method.getConversation.output;
const observeOutput = AgentStreamService.method.observe.output;
const baseSession: ChatSession = {
  tenantId: 'tenant-a',
  userId: 'user-a',
  conversationId: 'conv-a',
  resume: true,
  listed: true,
};
const target = { providerId: 'provider-1', model: 'model-1' };

function apiError(kind: ApiErrorKind, code: string, status: number) {
  return new MemohApiError({
    kind,
    code,
    status,
    message: code,
    retryable: false,
    retryAfterMs: null,
    requestId: null,
    traceId: null,
    fieldViolations: [],
    metadata: {},
    cause: undefined,
  });
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (error: unknown) => void;
  const promise = new Promise<T>((res, rej) => {
    resolve = res;
    reject = rej;
  });
  return { promise, resolve, reject };
}

function userItem(commitIndex: bigint, text: string, partIndex = 0): ChatItem {
  return create(ChatItemSchema, {
    pos: { commitIndex, partIndex },
    content: { case: 'user', value: { messageId: `msg-${commitIndex}`, text } },
  });
}

function workItem(commitIndex: bigint, withOpenPage = false): ChatItem {
  return create(ChatItemSchema, {
    pos: { commitIndex, partIndex: 0 },
    content: {
      case: 'work',
      value: create(ChatWorkGroupSchema, {
        first: create(ChatPositionSchema, { commitIndex: commitIndex - 1n, partIndex: 0 }),
        last: create(ChatPositionSchema, { commitIndex, partIndex: 0 }),
        toolCount: 1n,
        progressCount: 1n,
        openPage: withOpenPage
          ? create(GetChatWorkResponseSchema, {
              items: [
                create(ChatItemSchema, {
                  pos: { commitIndex: commitIndex - 1n, partIndex: 0 },
                  content: { case: 'progress', value: 'nested detail' },
                }),
              ],
            })
          : undefined,
      }),
    },
  });
}

function savedPage(
  conversationId: string,
  text: string,
  overrides: { items?: ChatItem[]; state?: Partial<ConversationState>; nextBefore?: ChatPosition } = {},
) {
  const items = overrides.items ?? [userItem(1n, text)];
  return create(convOutput, {
    nextBefore: overrides.nextBefore,
    items,
    state: {
      ...create(ConversationStateSchema),
      conversationId,
      initialized: true,
      revertClock: 2n,
      headCommitIndex: BigInt(items.length),
      turnClock: 3n,
      settings: create(ObservedSettingsSchema, target),
      ...overrides.state,
    },
  });
}

function savedView(overrides: Partial<ConversationView> = {}): ConversationView {
  return {
    stage: '',
    outcome: 0,
    items: [userItem(1n, 'hello')],
    nextBefore: undefined,
    recordedMessageIds: [],
    revertClock: 2n,
    headCommitIndex: 1n,
    turnClock: 3n,
    turnOpen: false,
    activeMessageId: '',
    pending: [],
    phase: '',
    canAppend: false,
    errorCode: '',
    ...target,
    ...overrides,
  };
}

function seedProviders(client: QueryClient, session = baseSession, empty = false) {
  const models = [{ id: target.model, contextWindow: 256000n }];
  client.setQueryData(
    providerKey(session.tenantId, session.userId),
    empty
      ? []
      : [
          {
            id: target.providerId,
            displayName: 'Provider',
            enabled: true,
            capabilities: { transport: ProviderTransport.HTTP },
            protocolConfig: { case: 'responses', value: {} },
            hasModelCatalog: true,
            models,
          },
        ],
  );
  if (!empty) {
    client.setQueryData(modelCatalogKey(session.tenantId, session.userId, target.providerId), {
      case: 'http',
      value: { catalog: { models } },
    });
  }
}

function mockObserveSilent() {
  return vi.spyOn(chatStreamClient, 'observe').mockImplementation((_, options) => {
    const signal = options?.signal;
    const done = new Promise<IteratorResult<never>>((resolve) => {
      if (!signal || signal.aborted) {
        resolve({ done: true, value: undefined });
        return;
      }
      signal.addEventListener('abort', () => resolve({ done: true, value: undefined }), { once: true });
    });
    return { [Symbol.asyncIterator]: () => ({ next: () => done }) };
  });
}

function makeClient() {
  return new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: Infinity, gcTime: Infinity } } });
}

function ChatRouteView({ show }: { show: boolean }) {
  const chats = useContext(ChatSessions);
  if (!show || !chats) return null;
  return <ChatPage key={`${chats.session.userId}:${chats.session.tenantId}:${chats.editorKey}`} chats={chats} />;
}

let latestChats: NonNullable<React.ContextType<typeof ChatSessions>> | null = null;

function ShellInner({ enabled, show }: { enabled: boolean; show: boolean }) {
  const chats = useChatSessions(enabled, false);
  useEffect(() => {
    latestChats = chats;
  });
  return (
    <ChatSessions value={chats}>
      <ChatRouteView show={show} />
    </ChatSessions>
  );
}

function Shell({
  enabled = true,
  show = true,
  client,
  strict = false,
}: {
  enabled?: boolean;
  show?: boolean;
  client: QueryClient;
  strict?: boolean;
}) {
  const tree: ReactNode = (
    <QueryClientProvider client={client}>
      <PortalErrorProvider>
        <ShellInner enabled={enabled} show={show} />
      </PortalErrorProvider>
    </QueryClientProvider>
  );
  return strict ? <StrictMode>{tree}</StrictMode> : tree;
}

function seedListed(ids: string[]) {
  directory.clear();
  for (const id of ids) {
    directory.set(id, create(ConversationSummarySchema, { conversationId: id, preview: id }));
  }
}

function mountReal(session: ChatSession = baseSession, opts: { strict?: boolean; seedModels?: boolean } = {}) {
  setActiveTenantId(session.tenantId, { userId: session.userId });
  rememberSession(session, !session.resume);
  const client = makeClient();
  if (opts.seedModels !== false) seedProviders(client, session);
  const rendered = render(<Shell client={client} strict={opts.strict} />);
  return {
    client,
    ...rendered,
    show: (show: boolean, enabled = true) =>
      rendered.rerender(<Shell client={client} show={show} enabled={enabled} strict={opts.strict} />),
  };
}

beforeEach(() => {
  setActiveLocale('en-US');
  latestChats = null;
  directory.clear();
  seedListed(['conv-a', 'conv-b', 'conv-c']);
  setActiveTenantId(baseSession.tenantId, { userId: baseSession.userId });
  mockObserveSilent();
  vi.spyOn(providerClient, 'listProviders').mockResolvedValue({ items: [] } as never);
});

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
  sessionStorage.clear();
  localStorage.clear();
  setActiveTenantId(null);
});

describe('chatReturn helpers', () => {
  it('keeps only committed positioned items, strips openPage subtrees, and clones deeply', () => {
    const pendingTool = create(ChatItemSchema, {
      content: { case: 'tool', value: { instanceId: 'pending-1', name: 'bash', argumentsJson: '{}', resultJson: '' } },
    });
    const emptyItem = create(ChatItemSchema, {});
    const progressWithOpen = create(ChatItemSchema, {
      pos: { commitIndex: 4n, partIndex: 0 },
      progressWork: create(ChatWorkGroupSchema, {
        first: create(ChatPositionSchema, { commitIndex: 3n, partIndex: 0 }),
        last: create(ChatPositionSchema, { commitIndex: 4n, partIndex: 0 }),
        toolCount: 1n,
        openPage: create(GetChatWorkResponseSchema, { items: [userItem(3n, 'nested')] }),
      }),
      content: { case: 'progress', value: 'step' },
    });
    const source = [userItem(1n, 'first'), workItem(3n, true), progressWithOpen, pendingTool, emptyItem];
    const snapshot = captureReturnSnapshot(baseSession, savedView({ items: source }), 1000);
    expect(snapshot?.items).toHaveLength(3);
    expect(snapshot?.items[0].pos?.commitIndex).toBe(1n);
    const savedWork = snapshot?.items[1];
    expect(savedWork?.content).toMatchObject({ case: 'work', value: { toolCount: 1n, progressCount: 1n } });
    expect(savedWork?.content.case === 'work' ? savedWork.content.value.openPage : null).toBeUndefined();
    expect(snapshot?.items[2].progressWork?.openPage).toBeUndefined();
    if (source[0].content.case === 'user') source[0].content.value.text = 'mutated';
    expect(snapshot?.items[0].content).toMatchObject({ case: 'user', value: { text: 'first' } });
  });

  it('caps the tail at 32 items and 128 KiB without creating gaps', () => {
    const many = Array.from({ length: 40 }, (_, i) => userItem(BigInt(i + 1), `row-${i + 1}`));
    const cappedCount = captureReturnSnapshot(baseSession, savedView({ items: many, headCommitIndex: 40n }), 1000);
    expect(cappedCount?.items).toHaveLength(RETURN_SNAPSHOT_MAX_ITEMS);
    expect(cappedCount?.items[0].pos?.commitIndex).toBe(9n);
    expect(cappedCount?.items.at(-1)?.pos?.commitIndex).toBe(40n);

    const large = [
      userItem(1n, 'small-before-gap'),
      userItem(2n, '\u4e2d'.repeat(45_000)),
      userItem(3n, 'latest-small'),
    ];
    const cappedBytes = captureReturnSnapshot(baseSession, savedView({ items: large, headCommitIndex: 3n }), 1000);
    expect(cappedBytes?.items.map((item) => item.pos?.commitIndex)).toEqual([3n]);

    expect(
      captureReturnSnapshot(
        baseSession,
        savedView({ items: [userItem(1n, 'x'.repeat(RETURN_SNAPSHOT_MAX_BYTES))] }),
        1000,
      ),
    ).toBeNull();
  });

  it('rejects uninitialized, failed, draft, superseded, and empty snapshots', () => {
    expect(captureReturnSnapshot({ ...baseSession, resume: false }, savedView(), 1000)).toBeNull();
    expect(captureReturnSnapshot(baseSession, savedView({ turnClock: 0n }), 1000)).toBeNull();
    expect(captureReturnSnapshot(baseSession, savedView({ turnClock: 0n, phase: 'failed' }), 1000)).toBeNull();
    expect(captureReturnSnapshot(baseSession, savedView({ revertClock: 2n }), 1000, 3n)).toBeNull();
    expect(captureReturnSnapshot(baseSession, savedView({ items: [] }), 1000)).toBeNull();
  });

  it('checks freshness TTL, principal match, and revision floor', () => {
    const snap: ChatReturnSnapshot = {
      tenantId: baseSession.tenantId,
      userId: baseSession.userId,
      conversationId: baseSession.conversationId,
      revertClock: 5n,
      headCommitIndex: 10n,
      items: [userItem(10n, 'saved reply')],
      savedAt: 10_000,
    };
    expect(isReturnSnapshotFresh(snap, baseSession, 10_000 + RETURN_SNAPSHOT_TTL_MS - 1, 5n)).toBe(true);
    expect(isReturnSnapshotFresh(snap, baseSession, 10_000 + RETURN_SNAPSHOT_TTL_MS, 5n)).toBe(false);
    expect(isReturnSnapshotFresh(snap, baseSession, 9_999, 5n)).toBe(false);
    expect(isReturnSnapshotFresh(snap, baseSession, 10_000, 6n)).toBe(false);
    expect(isReturnSnapshotFresh(snap, { ...baseSession, userId: 'other' }, 10_000)).toBe(false);
    expect(isReturnSnapshotFresh(snap, { ...baseSession, tenantId: 'other' }, 10_000)).toBe(false);
    expect(isReturnSnapshotFresh(snap, { ...baseSession, conversationId: 'other' }, 10_000)).toBe(false);
    expect(isReturnSnapshotFresh(snap, { ...baseSession, resume: false }, 10_000)).toBe(false);
  });

  it('classifies access loss and not_found as withdrawals while keeping transient and unimplemented errors', () => {
    expect(isAccessLostError(apiError('unauthenticated', 'auth.unauthenticated', 401))).toBe(true);
    expect(isAccessLostError(apiError('unauthenticated', 'iam.invalid_credentials', 401))).toBe(false);
    expect(isAccessLostError(apiError('permission_denied', 'auth.forbidden', 403))).toBe(true);
    expect(isAccessLostError(apiError('failed_precondition', 'auth.tenant_required', 400))).toBe(true);
    expect(isReturnWithdrawalError(apiError('not_found', 'agentcore.session_not_found', 404))).toBe(true);
    expect(isReturnWithdrawalError(apiError('not_found', 'rpc.unimplemented', 501))).toBe(false);
    expect(isReturnWithdrawalError(apiError('network', 'rpc.network', 0))).toBe(false);
    expect(isReturnWithdrawalError(apiError('timeout', 'rpc.timeout', 504))).toBe(false);
    expect(isReturnWithdrawalError(apiError('internal', 'rpc.internal', 500))).toBe(false);
    expect(isReturnWithdrawalError(apiError('rate_limited', 'rate_limited', 429))).toBe(false);
  });
});

async function flushGc() {
  await act(async () => {
    await new Promise((resolve) => setTimeout(resolve, 0));
  });
}

describe('single-slot return lifecycle with real ChatSessions and ChatPage', () => {
  it('opens an unlisted child from an ask card and returns to the parent without offering a direct reply', async () => {
    const parentConversationId = baseSession.conversationId;
    const childConversationId = 'conv-child';
    const parent = savedPage(parentConversationId, '', {
      items: [
        create(ChatItemSchema, {
          pos: { commitIndex: 1n },
          content: {
            case: 'subagentEvent',
            value: { kind: ChatSubagentEventKind.ASK, subagentId: 'agent-1', childConversationId, askId: 7n },
          },
        }),
      ],
    });
    const child = savedPage(childConversationId, 'Child task', {
      state: { sessionType: 'subagent', parentConversationId, title: 'Auditor' },
    });
    child.pendingAsks.push(create(PendingAskSchema, { askId: 7n, questions: [{ id: 'q', question: 'Proceed?' }] }));
    vi.spyOn(chatClient, 'getConversation').mockImplementation(async ({ conversationId }) =>
      conversationId === parentConversationId ? parent : child,
    );
    const list = vi.spyOn(observationClient, 'listConversations').mockResolvedValue(
      create(AgentObservationService.method.listConversations.output, {
        items: [{ conversationId: childConversationId, parentConversationId, title: 'Auditor', hasPendingAsk: true }],
      }),
    );

    mountReal();
    const strip = within(await screen.findByTestId('subagent-strip'));
    expect(strip.getByText(m.chat_subagent_statusAsking())).toBeTruthy();
    expect(list).toHaveBeenCalledWith(expect.objectContaining({ parentConversationId }), expect.anything());
    const card = within(screen.getByTestId('history-subagent-card'));
    expect(card.getByText(m.chat_event_subagentAskRef({ id: '7' }))).toBeTruthy();
    fireEvent.click(card.getByRole('button', { name: m.chat_subagent_open() }));

    await screen.findByText(m.chat_subagent_pendingAskNotice());
    expect(latestChats?.session.conversationId).toBe(childConversationId);
    expect(screen.getByRole('heading', { name: 'Auditor' })).toBeTruthy();
    expect(screen.queryByText('Proceed?')).toBeNull();
    expect(screen.queryByRole('button', { name: m.chat_ask_submit() })).toBeNull();
    fireEvent.click(screen.getByTestId('subagent-back-to-parent'));
    await screen.findByTestId('history-subagent-card');
    expect(latestChats?.session.conversationId).toBe(parentConversationId);
  });

  it('reads A before a loaded or still loading B leaves and never writes to storage', async () => {
    const bLoad = deferred<ReturnType<typeof savedPage>>();
    const aReturn = deferred<ReturnType<typeof savedPage>>();
    let aReads = 0;
    vi.spyOn(chatClient, 'getConversation').mockImplementation(({ conversationId }) => {
      if (conversationId === 'conv-a')
        return ++aReads === 1 ? Promise.resolve(savedPage('conv-a', 'alpha')) : aReturn.promise;
      return bLoad.promise;
    });

    mountReal();
    await screen.findByText('alpha');
    const keysBefore = Object.keys(sessionStorage).toSorted();
    const localBefore = Object.keys(localStorage).toSorted();

    act(() => latestChats?.select('conv-b'));
    expect(screen.queryByText('alpha')).toBeNull();
    expect(Object.keys(sessionStorage).toSorted()).toEqual(keysBefore);
    expect(Object.keys(localStorage).toSorted()).toEqual(localBefore);
    await flushGc();

    // A -> unloaded B -> A keeps A's snapshot read-only while verifying.
    act(() => latestChats?.select('conv-a'));
    expect(await screen.findByText('alpha')).toBeTruthy();
    expect(screen.getByText(m.chat_turn_verifying())).toBeTruthy();
    expect(screen.getByRole('button', { name: m.chat_turn_send() }).hasAttribute('disabled')).toBe(true);
    aReturn.resolve(savedPage('conv-a', 'alpha fresh'));
    await screen.findByText('alpha fresh');

    // The new editor must read A before the outgoing editor publishes B.
    act(() => latestChats?.select('conv-b'));
    await act(async () => bLoad.resolve(savedPage('conv-b', 'beta')));
    await screen.findByText('beta');
    const aMiss = deferred<ReturnType<typeof savedPage>>();
    vi.mocked(chatClient.getConversation).mockReturnValue(aMiss.promise);
    act(() => latestChats?.select('conv-a'));
    expect(screen.getByText('alpha fresh')).toBeTruthy();
    expect(screen.getByText(m.chat_turn_verifying())).toBeTruthy();
    expect(latestChats?.returnStore.read({ ...baseSession, conversationId: 'conv-b' })?.items).toHaveLength(1);
    expect(screen.queryByText('beta')).toBeNull();
    aMiss.resolve(savedPage('conv-a', 'alpha reloaded'));
    await screen.findByText('alpha reloaded');
  });

  it('clears the return slot on disable, tenant switch, and user switch', async () => {
    const pending = deferred<ReturnType<typeof savedPage>>();
    vi.spyOn(chatClient, 'getConversation')
      .mockResolvedValueOnce(savedPage('conv-a', 'alpha'))
      .mockReturnValue(pending.promise);
    const { show } = mountReal();
    await screen.findByText('alpha');

    show(false, false);
    await flushGc();
    show(true, true);
    expect(screen.queryByText('alpha')).toBeNull();

    vi.mocked(chatClient.getConversation).mockResolvedValueOnce(savedPage('conv-a', 'alpha-2'));
    show(false, true);
    show(true, true);
    await screen.findByText('alpha-2');
    act(() => setActiveTenantId('tenant-b', { userId: baseSession.userId }));
    act(() => setActiveTenantId(baseSession.tenantId, { userId: baseSession.userId }));
    expect(latestChats?.returnStore.read(baseSession)).toBeNull();

    vi.mocked(chatClient.getConversation).mockResolvedValueOnce(savedPage('conv-a', 'alpha-3'));
    show(false, true);
    show(true, true);
    await screen.findByText('alpha-3');
    act(() => setActiveTenantId(baseSession.tenantId, { userId: 'user-b' }));
    expect(latestChats?.returnStore.read(baseSession)).toBeNull();
  });

  it('retires the previous snapshot when its replacement exceeds the byte budget', async () => {
    const large = 'x'.repeat(RETURN_SNAPSHOT_MAX_BYTES + 1);
    vi.spyOn(chatClient, 'getConversation')
      .mockResolvedValueOnce(savedPage('conv-a', 'obsolete'))
      .mockResolvedValueOnce(savedPage('conv-a', large))
      .mockReturnValue(deferred<ReturnType<typeof savedPage>>().promise);
    const { show } = mountReal();
    await screen.findByText('obsolete');
    show(false);
    await flushGc();
    show(true);
    await waitFor(() => expect(screen.queryByText('obsolete')).toBeNull());
    expect(document.body.textContent?.includes(large)).toBe(true);
    show(false);
    await flushGc();
    show(true);
    expect(screen.queryByText('obsolete')).toBeNull();
  });

  it('handles StrictMode without refreshing savedAt and flushes on real route unmount', async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    vi.setSystemTime(new Date('2026-12-28T10:00:00Z'));
    const nextRead = deferred<ReturnType<typeof savedPage>>();
    vi.spyOn(chatClient, 'getConversation')
      .mockResolvedValueOnce(savedPage('conv-a', 'saved-msg'))
      .mockReturnValue(nextRead.promise);

    const { show } = mountReal(baseSession, { strict: true });
    await screen.findByText('saved-msg');
    expect(latestChats?.returnStore.read(baseSession)).toBeNull();

    vi.setSystemTime(new Date('2026-12-28T10:00:10Z'));
    show(false);
    await act(async () => {
      await Promise.resolve();
    });
    const savedAt = latestChats?.returnStore.read(baseSession)?.savedAt;
    expect(savedAt).toBe(Date.parse('2026-12-28T10:00:10Z'));

    act(() => {
      vi.advanceTimersByTime(15_000);
    });
    show(true);
    await screen.findByText('saved-msg');
    expect(screen.getByText(m.chat_turn_verifying())).toBeTruthy();
    expect(latestChats?.returnStore.read(baseSession)?.savedAt).toBe(savedAt);

    // Expires 60s after the original leave timestamp (45s left from 10:00:25).
    act(() => {
      vi.advanceTimersByTime(45_000);
    });
    expect(screen.queryByText('saved-msg')).toBeNull();
    expect(latestChats?.returnStore.read(baseSession)).toBeNull();
  });

  it('supports synchronous route swap and revision-scoped clear', async () => {
    vi.spyOn(chatClient, 'getConversation').mockResolvedValue(
      savedPage('conv-a', 'swap-msg', { state: { revertClock: 4n } }),
    );
    const { client, show } = mountReal();
    await screen.findByText('swap-msg');
    const nextRead = deferred<ReturnType<typeof savedPage>>();
    vi.mocked(chatClient.getConversation).mockReturnValue(nextRead.promise);

    show(false);
    // Clear the query cache synchronously without flushing microtasks so the hit must come from the pending leave.
    client.removeQueries({ predicate: (query) => query.queryKey.includes('chat') });
    show(true);
    expect(screen.getByText('swap-msg')).toBeTruthy();
    expect(screen.getByText(m.chat_turn_verifying())).toBeTruthy();

    await act(async () => {
      await Promise.resolve();
    });
    act(() => latestChats?.returnStore.clear(baseSession, 4n));
    expect(latestChats?.returnStore.read(baseSession)).not.toBeNull();
    act(() => latestChats?.returnStore.clear(baseSession, 5n));
    expect(latestChats?.returnStore.read(baseSession)).toBeNull();
    expect(screen.queryByText('swap-msg')).toBeNull();
  });

  it('keeps the read-only snapshot on transient errors with retry and blocks mutating controls', async () => {
    const retryRead = deferred<ReturnType<typeof savedPage>>();
    const read = vi
      .spyOn(chatClient, 'getConversation')
      .mockResolvedValueOnce(
        savedPage('conv-a', 'cached-reply', {
          nextBefore: create(ChatPositionSchema, { commitIndex: 1n, partIndex: 0 }),
        }),
      )
      .mockRejectedValueOnce(apiError('network', 'rpc.network', 0))
      .mockReturnValue(retryRead.promise);
    const { show } = mountReal();
    await screen.findByText('cached-reply');
    show(false);
    await flushGc();
    show(true);

    await screen.findByRole('button', { name: m.common_retry() });
    expect(screen.getByText('cached-reply')).toBeTruthy();
    expect(screen.queryByRole('button', { name: m.chat_turn_stop() })).toBeNull();
    expect(screen.getByRole('button', { name: m.chat_turn_send() }).hasAttribute('disabled')).toBe(true);
    expect(latestChats?.returnStore.read(baseSession)).not.toBeNull();
    fireEvent.click(screen.getByRole('button', { name: m.common_retry() }));
    await waitFor(() => expect(read).toHaveBeenCalledTimes(3));
    retryRead.resolve(savedPage('conv-a', 'fresh-reply'));
    await screen.findByText('fresh-reply');
  });

  it.each([
    { label: 'permission denied', error: apiError('permission_denied', 'auth.forbidden', 403) },
    { label: 'unauthenticated', error: apiError('unauthenticated', 'auth.unauthenticated', 401) },
    { label: 'listed not found', error: apiError('not_found', 'agentcore.session_not_found', 404) },
  ])('withdraws the return snapshot on $label and blocks controls', async ({ error }) => {
    vi.spyOn(chatClient, 'getConversation')
      .mockResolvedValueOnce(savedPage('conv-a', 'secret-msg'))
      .mockRejectedValueOnce(error);
    const { show } = mountReal();
    await screen.findByText('secret-msg');
    show(false);
    await flushGc();
    show(true);

    await waitFor(() => expect(screen.queryByText('secret-msg')).toBeNull());
    expect(latestChats?.returnStore.read(baseSession)).toBeNull();
    expect(screen.queryByRole('textbox', { name: m.chat_turn_message() })).toBeNull();
    expect(screen.queryByRole('button', { name: m.chat_turn_stop() })).toBeNull();
  });

  it('withdraws stale return snapshot when work expansion reports clock_conflict', async () => {
    const page = savedPage('conv-a', 'before-conflict', {
      items: [userItem(1n, 'before-conflict'), workItem(3n)],
      state: { revertClock: 2n },
    });
    const fresh = savedPage('conv-a', 'after-conflict', { state: { revertClock: 3n } });
    vi.spyOn(chatClient, 'getConversation').mockResolvedValueOnce(page).mockResolvedValueOnce(fresh);
    vi.spyOn(chatClient, 'getChatWork').mockRejectedValueOnce(apiError('conflict', 'agentcore.clock_conflict', 409));
    vi.spyOn(chatStreamClient, 'observe').mockImplementation(async function* (_, options) {
      yield create(observeOutput, { state: page.state });
      const signal = options?.signal;
      if (signal && !signal.aborted) {
        await new Promise((resolve) => signal.addEventListener('abort', resolve, { once: true }));
      }
    });

    mountReal();
    await screen.findByText('before-conflict');
    fireEvent.click(screen.getByRole('button', { name: new RegExp(m.chat_turn_work(), 'i') }));
    await screen.findByText('after-conflict');
    expect(latestChats?.returnStore.read(baseSession)).toBeNull();
  });

  it('allows early typing on a new draft during composition when providers arrive empty', async () => {
    const providersDeferred = deferred<{ items: [] }>();
    vi.mocked(providerClient.listProviders).mockReturnValueOnce(providersDeferred.promise as never);
    const draftSession: ChatSession = { ...baseSession, conversationId: 'draft-1', resume: false, listed: false };
    const client = makeClient();
    setActiveTenantId(draftSession.tenantId, { userId: draftSession.userId });
    rememberSession(draftSession, true);
    render(<Shell client={client} />);

    const textarea = await screen.findByRole('textbox', { name: m.chat_turn_message() });
    fireEvent.compositionStart(textarea);
    await act(async () => {
      providersDeferred.resolve({ items: [] });
      await providersDeferred.promise;
    });
    expect(screen.getByRole('textbox', { name: m.chat_turn_message() })).toBe(textarea);
    expect(await screen.findByRole('button', { name: m.chat_turn_manage() })).toBeTruthy();

    fireEvent.compositionEnd(textarea);
    expect(screen.queryByRole('textbox', { name: m.chat_turn_message() })).toBeNull();
    expect(screen.getByRole('button', { name: m.chat_turn_manage() })).toBeTruthy();
  });

  it('allows early typing on a listed session while blocking it on an unlisted resume', async () => {
    const read = deferred<ReturnType<typeof savedPage>>();
    vi.spyOn(chatClient, 'getConversation').mockReturnValue(read.promise);
    const listedClient = makeClient();
    setActiveTenantId(baseSession.tenantId, { userId: baseSession.userId });
    rememberSession(baseSession);
    render(<Shell client={listedClient} />);
    expect(await screen.findByRole('textbox', { name: m.chat_turn_message() })).toBeTruthy();
    cleanup();

    const unlistedSession: ChatSession = { ...baseSession, conversationId: 'unlisted-1', listed: false };
    const unlistedClient = makeClient();
    seedProviders(unlistedClient, unlistedSession);
    rememberSession(unlistedSession);
    render(<Shell client={unlistedClient} />);
    expect(screen.queryByRole('textbox', { name: m.chat_turn_message() })).toBeNull();
  });

  it('keeps unlisted missing recovery available while blocking controls on startFailed', async () => {
    const unlisted: ChatSession = { ...baseSession, conversationId: 'missing-1', listed: false };
    vi.spyOn(chatClient, 'getConversation').mockRejectedValueOnce(
      apiError('not_found', 'agentcore.session_not_found', 404),
    );
    mountReal(unlisted);
    await waitFor(() => expect(latestChats?.session.resume).toBe(true));
    expect(await screen.findByRole('textbox', { name: m.chat_turn_message() })).toBeTruthy();
    cleanup();

    vi.spyOn(chatClient, 'getConversation').mockResolvedValueOnce(
      savedPage('conv-failed', 'unused', { state: { turnClock: 0n, phase: 'failed' } }),
    );
    mountReal({ ...baseSession, conversationId: 'conv-failed', listed: false });
    await screen.findByText(m.chat_turn_startFailed());
    expect(screen.queryByRole('textbox', { name: m.chat_turn_message() })).toBeNull();
    expect(screen.queryByRole('button', { name: m.chat_turn_stop() })).toBeNull();
  });
});
