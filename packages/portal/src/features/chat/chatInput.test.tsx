import { create, type MessageInitShape } from '@bufbuild/protobuf';
import {
  AgentChatService,
  AgentStreamService,
  ChatOutcome,
  ConversationStateSchema,
  MemohApiError,
  ObservedSettingsSchema,
  QuestionAnswerSchema,
  type ApiErrorKind,
} from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, cleanup, renderHook, waitFor } from '@testing-library/react';
import { afterEach, expect, it, vi } from 'vitest';
import { setActiveTenantId } from '#shared/session/tenantStore';
import { useChatSessions } from './ChatSessions';
import { chatClient, chatStreamClient } from './chatHistory';
import { rememberSession, useChatTurn, type ChatDraft } from './chatTurn';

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

const session = { userId: 'user', tenantId: 'team', conversationId: 'saved', resume: true };
const target = { providerId: 'provider', model: 'model' };
const head = AgentChatService.method.getConversation.output;
const frame = AgentStreamService.method.watchTurn.output;
const admission = AgentChatService.method.submitControl.output;
const open = { turnClock: 5n, turnOpen: true, activeMessageId: 'owner', canAppend: true };
const config = { case: 'config', value: { model: 'other', resume: false } } as const;
const controlKey = `memoh:chat:${session.userId}:${session.tenantId}:${session.conversationId}:control`;

function page(data: MessageInitShape<typeof head> = {}) {
  const result = create(head, data);
  const state = (result.state ??= create(ConversationStateSchema));
  state.conversationId = data.state?.conversationId ?? session.conversationId;
  state.initialized = data.state?.initialized ?? true;
  state.settings ??= create(ObservedSettingsSchema, target);
  state.turnClock = data.state?.turnClock ?? 4n;
  return result;
}

function admit({ conversationId, messageId }: Parameters<typeof chatClient.submitControl>[0]) {
  return Promise.resolve(create(admission, { conversationId, messageId }));
}

function gate() {
  let release!: () => void;
  const pending = new Promise<void>((resolve) => {
    release = resolve;
  });
  return { pending, open: release };
}

async function* failedWatch(error: Error, wait?: Promise<void>) {
  if (wait) await wait;
  yield Promise.reject(error);
}

function failure(kind: ApiErrorKind, code: string, status: number, metadata: Record<string, string> = {}) {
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
    metadata,
    cause: undefined,
  });
}

const notFound = failure('not_found', 'agentcore.session_not_found', 404);
const conflict = failure('conflict', 'agentcore.clock_conflict', 409);

function settlementFor(messageId: string | undefined) {
  if (!messageId) throw new Error('Missing watch message ID');
  return { settled_message_id: messageId };
}

function composer(resume = true, userId = session.userId) {
  setActiveTenantId(session.tenantId, { userId });
  rememberSession({ ...session, userId }, !resume);
  const client = new QueryClient({
    defaultOptions: { queries: { retry: false }, mutations: { retry: 1, retryDelay: 0 } },
  });
  const { result } = renderHook(
    () => {
      const chats = useChatSessions(true, false);
      if (!chats) throw new Error('Missing session');
      const turn = useChatTurn(chats.session, chats.drafts, chats.onFirstSend);
      return { chats, turn };
    },
    { wrapper: ({ children }) => <QueryClientProvider client={client}>{children}</QueryClientProvider> },
  );
  return result;
}

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  rememberSession(session, true);
  rememberSession({ ...session, userId: 'other' }, true);
  sessionStorage.removeItem(controlKey);
  setActiveTenantId(null);
});

it('uses fresh v4 UUIDs for conversations and messages without crypto.randomUUID', async () => {
  vi.stubGlobal('crypto', { getRandomValues: crypto.getRandomValues.bind(crypto) });
  const uuid = /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;
  vi.spyOn(chatClient, 'getConversation').mockImplementation(({ conversationId }) =>
    Promise.resolve(page({ state: { conversationId, turnClock: 1n } })),
  );
  const send = vi.spyOn(chatClient, 'submitControl').mockImplementation(admit);
  const watch = vi.spyOn(chatStreamClient, 'watchTurn').mockImplementation(async function* () {
    yield create(frame, { event: { case: 'completedTurnClock', value: 1n } });
  });
  const result = composer(false);
  const { conversationId } = result.current.chats.session;
  expect(conversationId).toMatch(uuid);
  act(() => result.current.turn.setDraft('hello'));
  const first = { ...target, reasoningEffort: 'high', serviceTier: 'priority' };
  await act(() => result.current.turn.send(first));
  const request = send.mock.calls[0]?.[0];
  expect(request?.conversationId).toBe(conversationId);
  expect(request?.messageId).toMatch(uuid);
  expect(request?.messageId).not.toBe(conversationId);
  expect(request?.expectedTurnClock).toBe(0n);
  expect(request?.action).toEqual({ case: 'input', value: { ...first, text: 'hello' } });
  expect(watch.mock.calls[0]?.[0]).toEqual({ conversationId, messageId: request?.messageId, afterOffset: '' });
  await waitFor(() => expect(result.current.turn.live).toBeNull());
  expect(result.current.chats.drafts.has(conversationId)).toBe(false);
  expect(send).toHaveBeenCalledTimes(1);
  act(() => result.current.chats.select());
  expect(result.current.chats.session.conversationId).toMatch(uuid);
  expect(result.current.chats.session.conversationId).not.toBe(conversationId);
});

it('keeps a queued follow-up through rejection without overwriting newer text or replaying it', async () => {
  const read = vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page());
  const finish = gate();
  const send = vi.spyOn(chatClient, 'submitControl').mockImplementation((request) => {
    const { messageId } = request;
    read.mockResolvedValueOnce(
      page({ state: { turnOpen: true, activeMessageId: messageId, pending: [{ messageId }] } }),
    );
    return admit(request);
  });
  let rejected: MemohApiError | undefined;
  vi.spyOn(chatStreamClient, 'watchTurn').mockImplementation(({ messageId }) => {
    rejected = failure('conflict', 'agentcore.clock_conflict', 409, settlementFor(messageId));
    return failedWatch(rejected, finish.pending);
  });
  const result = composer();
  await waitFor(() => expect(result.current.turn.history.isSuccess).toBe(true));
  act(() => result.current.turn.setDraft('  question  '));
  act(() => void result.current.turn.send(target));
  await waitFor(() => expect(result.current.turn.history.data?.pending).toHaveLength(1));
  expect(send.mock.calls[0]?.[0].action).toEqual({ case: 'input', value: { text: 'question' } });
  expect(result.current.chats.drafts.get('saved')?.unconfirmed[0]).toMatchObject({ admitted: true });
  expect(result.current.turn.busy).toBe(true);
  expect(result.current.turn.recoverable).toBe('');
  act(() => result.current.turn.setDraft('next'));
  await act(() => result.current.turn.send(target));
  act(() => finish.open());
  await waitFor(() => expect(result.current.turn.recoverable).toBe('  question  '));
  expect(rejected?.metadata.settled_message_id).toBe(send.mock.calls[0][0].messageId);
  expect(result.current.turn.turnError).toBe(rejected);
  act(() => result.current.turn.restore());
  expect(result.current.turn.draft).toBe('next');
  act(() => result.current.turn.setDraft(''));
  act(() => result.current.turn.restore());
  expect(result.current.turn.draft).toBe('  question  ');
  expect(send).toHaveBeenCalledTimes(1);
});

it('reports a rejected submission without watching it or changing the draft entered while waiting', async () => {
  vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page());
  const finish = gate();
  const send = vi.spyOn(chatClient, 'submitControl').mockImplementation(async () => {
    await finish.pending;
    throw conflict;
  });
  const watch = vi.spyOn(chatStreamClient, 'watchTurn');
  const result = composer();
  await waitFor(() => expect(result.current.turn.history.isSuccess).toBe(true));
  act(() => result.current.turn.setDraft('first'));
  act(() => {
    void result.current.turn.send(target);
    void result.current.turn.send(target);
  });
  await waitFor(() => expect(send).toHaveBeenCalledTimes(1));
  expect(result.current.turn.stop).toBeUndefined();
  act(() => result.current.turn.setDraft('second'));
  act(() => finish.open());
  await waitFor(() => expect(result.current.turn.turnError).toBe(conflict));
  expect(result.current.turn.recoverable).toBe('first');
  expect(result.current.turn.draft).toBe('second');
  expect(watch).not.toHaveBeenCalled();
  expect(send).toHaveBeenCalledTimes(1);
});

it.each(['lost', 'other conversation', 'other message'])(
  'checks the original input without treating a missing stream as rejection (admission: %s)',
  async (receipt) => {
    const read = vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page());
    const send = vi.spyOn(chatClient, 'submitControl').mockImplementation(async ({ conversationId, messageId }) => {
      if (receipt === 'lost') throw new TypeError('Connection lost');
      return create(admission, {
        conversationId: receipt === 'other conversation' ? 'other' : conversationId,
        messageId: receipt === 'other message' ? 'other' : messageId,
      });
    });
    const watch = vi.spyOn(chatStreamClient, 'watchTurn').mockImplementation(() => failedWatch(notFound));
    const result = composer();
    await waitFor(() => expect(result.current.turn.history.isSuccess).toBe(true));
    act(() => result.current.turn.setDraft('  question  '));
    await act(() => result.current.turn.send(target));
    await waitFor(() => expect(result.current.turn.recoverable).toBe('  question  '));
    const { conversationId, messageId } = send.mock.calls[0][0];
    expect(watch.mock.calls.map(([request]) => request)).toEqual([{ conversationId, messageId, afterOffset: '' }]);
    expect(result.current.turn.turnError).toBeUndefined();
    expect(result.current.turn.stop).toBeUndefined();
    expect(result.current.chats.drafts.get('saved')?.unconfirmed).toEqual([
      { messageId, draft: '  question  ', admitted: false },
    ]);
    act(() => result.current.turn.setDraft('new'));
    read.mockImplementation(({ checkMessageIds }) =>
      Promise.resolve(page({ unchanged: true, recordedMessageIds: checkMessageIds })),
    );
    await act(() => result.current.turn.refresh());
    await waitFor(() => expect(result.current.turn.recoverable).toBe(''));
    expect(read.mock.calls.at(-1)?.[0].checkMessageIds).toEqual([messageId]);
    expect(result.current.chats.drafts.get('saved')).toEqual({ draft: 'new', unconfirmed: [] });
    expect(send).toHaveBeenCalledTimes(1);
  },
);

it.each(['both', 'other conversation', 'other message'])(
  'checks admission IDs after failed dispatch without repeating the command (%s)',
  async (match) => {
    vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page());
    const send = vi.spyOn(chatClient, 'submitControl').mockImplementation(async ({ conversationId, messageId }) => {
      if (!conversationId || !messageId) throw new Error('Missing submission identity');
      throw failure('timeout', 'agentcore.wakeup_enqueue_failed', 504, {
        admitted_conversation_id: match === 'other conversation' ? 'other' : conversationId,
        admitted_message_id: match === 'other message' ? 'other' : messageId,
      });
    });
    const finish = gate();
    const watch = vi.spyOn(chatStreamClient, 'watchTurn').mockImplementation(async function* () {
      await finish.pending;
      yield create(frame, { event: { case: 'controlApplied', value: {} } });
    });
    const result = composer();
    await waitFor(() => expect(result.current.turn.history.isSuccess).toBe(true));
    await act(() => result.current.turn.submitControl(config));
    const { messageId } = send.mock.calls[0][0];
    await waitFor(() => expect(result.current.turn.receipts).toEqual([{ messageId, admitted: match === 'both' }]));
    expect(result.current.turn.controlError).toBe(match === 'both' ? 'dispatch' : null);
    expect(sessionStorage.getItem(controlKey)).toBe(messageId);
    expect(watch.mock.calls.map(([request]) => request.messageId)).toEqual([messageId]);
    act(() => finish.open());
    await waitFor(() => expect(result.current.turn.receipts[0]?.result?.status).toBe('completed'));
    expect(result.current.turn.controlError).toBeNull();
    expect(send).toHaveBeenCalledTimes(1);
  },
);

it('waits for the configuration receipt even when the requested settings are already visible', async () => {
  const read = vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page());
  const send = vi.spyOn(chatClient, 'submitControl').mockImplementation(admit);
  const finish = gate();
  const watch = vi.spyOn(chatStreamClient, 'watchTurn').mockImplementation(async function* () {
    await finish.pending;
    yield create(frame, { event: { case: 'controlApplied', value: {} } });
  });
  const result = composer();
  await waitFor(() => expect(result.current.turn.history.isSuccess).toBe(true));
  act(() => result.current.turn.setDraft('next'));
  read.mockResolvedValue(page({ state: { settings: { ...target, model: config.value.model } } }));
  await act(() => result.current.turn.submitControl(config));
  await waitFor(() => expect(result.current.turn.history.data?.model).toBe(config.value.model));
  const { messageId } = send.mock.calls[0][0];
  expect(send.mock.calls[0][0]).toEqual({ conversationId: 'saved', messageId, expectedTurnClock: 4n, action: config });
  expect(watch.mock.calls[0][0]).toEqual({ conversationId: 'saved', messageId, afterOffset: '' });
  expect(sessionStorage.getItem(controlKey)).toBe(messageId);
  expect(result.current.turn.receipts).toEqual([{ messageId, admitted: true }]);
  expect(result.current.turn.busy).toBe(true);
  await act(() => result.current.turn.send(target));
  act(() => finish.open());
  await waitFor(() =>
    expect(result.current.turn.receipts).toEqual([{ messageId, admitted: true, result: { status: 'completed' } }]),
  );
  expect(result.current.turn.history.data?.turnClock).toBe(4n);
  expect(result.current.turn.draft).toBe('next');
  expect(result.current.turn.items).toEqual([]);
  expect(result.current.turn.busy).toBe(false);
  expect(sessionStorage.getItem(controlKey)).toBeNull();
  expect(send).toHaveBeenCalledTimes(1);
  expect(watch).toHaveBeenCalledTimes(1);
});

it('resumes a drained configuration watch until the original command settles', async () => {
  vi.useFakeTimers();
  vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page());
  const send = vi.spyOn(chatClient, 'submitControl').mockImplementation(admit);
  const watch = vi
    .spyOn(chatStreamClient, 'watchTurn')
    .mockImplementationOnce(() => failedWatch(failure('canceled', 'rpc.canceled', 499)))
    .mockImplementationOnce(() =>
      failedWatch(failure('timeout', 'rpc.deadline_exceeded', 504, { settled_message_id: 'other' })),
    )
    .mockImplementation(async function* () {
      yield create(frame, { event: { case: 'controlApplied', value: {} } });
    });
  const result = composer();
  await act(() => vi.advanceTimersByTimeAsync(10));
  await act(() => result.current.turn.submitControl(config));
  const { messageId } = send.mock.calls[0][0];
  await act(() => vi.advanceTimersByTimeAsync(1100));
  expect(sessionStorage.getItem(controlKey)).toBe(messageId);
  expect(result.current.turn.receipts[0]?.result).toBeUndefined();
  await act(() => vi.advanceTimersByTimeAsync(2100));
  expect(watch.mock.calls.map(([request]) => request.messageId)).toEqual([messageId, messageId, messageId]);
  expect(result.current.turn.receipts[0]?.result).toEqual({ status: 'completed' });
  expect(sessionStorage.getItem(controlKey)).toBeNull();
  expect(send).toHaveBeenCalledTimes(1);
});

it('retains a configuration ID when the failure notice arrives without its terminal receipt', async () => {
  vi.useFakeTimers();
  vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page());
  const send = vi.spyOn(chatClient, 'submitControl').mockImplementation(admit);
  let attempts = 0;
  const watch = vi.spyOn(chatStreamClient, 'watchTurn').mockImplementation(async function* ({ messageId }) {
    yield create(frame, { event: { case: 'failureNotice', value: 'Stopped' } });
    if (++attempts < 3) throw new TypeError('Connection lost before the trailer');
    throw failure('failed_precondition', 'agentcore.turn_failed', 409, settlementFor(messageId));
  });
  const result = composer();
  await act(() => vi.advanceTimersByTimeAsync(10));
  act(() => result.current.turn.setDraft('keep this draft'));
  await act(() => result.current.turn.submitControl(config));
  const { messageId } = send.mock.calls[0][0];
  await act(() => vi.advanceTimersByTimeAsync(10));
  expect(sessionStorage.getItem(controlKey)).toBe(messageId);
  expect(result.current.turn.receipts[0]?.result).toBeUndefined();
  expect(result.current.turn.items.at(-1)?.content).toMatchObject({ case: 'failureNotice', value: 'Stopped' });
  await act(() => vi.advanceTimersByTimeAsync(2100));
  expect(watch).toHaveBeenCalledTimes(2);
  expect(sessionStorage.getItem(controlKey)).toBe(messageId);
  await act(() => vi.advanceTimersByTimeAsync(1000));
  expect(watch.mock.calls.map(([request]) => request)).toEqual(
    Array.from({ length: 3 }, () => ({ conversationId: session.conversationId, messageId, afterOffset: '' })),
  );
  expect(result.current.turn.receipts[0]?.result).toEqual({
    status: 'failed',
    code: 'agentcore.turn_failed',
    notice: 'Stopped',
  });
  expect(result.current.turn.draft).toBe('keep this draft');
  expect(result.current.turn.items.filter(({ content }) => content.case !== 'failureNotice')).toEqual([]);
  expect(sessionStorage.getItem(controlKey)).toBeNull();
  expect(send).toHaveBeenCalledTimes(1);
});

it('settles cancellation only when the failed watch identifies this command', async () => {
  vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page());
  vi.spyOn(chatClient, 'submitControl').mockImplementation(admit);
  const watch = vi
    .spyOn(chatStreamClient, 'watchTurn')
    .mockImplementation(({ messageId }) =>
      failedWatch(failure('canceled', 'rpc.canceled', 499, settlementFor(messageId))),
    );
  const result = composer();
  await waitFor(() => expect(result.current.turn.history.isSuccess).toBe(true));
  await act(() => result.current.turn.submitControl(config));
  await waitFor(() => expect(result.current.turn.receipts[0]?.result).toEqual({ status: 'cancelled' }));
  expect(sessionStorage.getItem(controlKey)).toBeNull();
  expect(watch).toHaveBeenCalledTimes(1);
});

it('rechecks a lost configuration receipt on remount by its original ID, not by settings or the latest clock', async () => {
  const read = vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page());
  const send = vi.spyOn(chatClient, 'submitControl').mockRejectedValue(new TypeError('Connection lost'));
  const watch = vi
    .spyOn(chatStreamClient, 'watchTurn')
    .mockImplementationOnce(() => failedWatch(notFound))
    .mockImplementation(async function* () {
      yield create(frame, { event: { case: 'controlApplied', value: {} } });
    });
  const result = composer();
  await waitFor(() => expect(result.current.turn.history.isSuccess).toBe(true));
  read.mockResolvedValue(page({ state: { turnClock: 9n, settings: { ...target, model: config.value.model } } }));
  await act(() => result.current.turn.submitControl(config));
  await waitFor(() => expect(result.current.turn.unconfirmed).toBe(true));
  const { messageId } = send.mock.calls[0][0];
  expect(result.current.turn.receipts).toEqual([]);
  expect(result.current.turn.controlError).toBeNull();
  expect(result.current.turn.busy).toBe(true);
  expect(sessionStorage.getItem(controlKey)).toBe(messageId);
  cleanup();
  const restored = composer();
  await waitFor(() => expect(restored.current.turn.receipts[0]?.result).toEqual({ status: 'completed' }));
  expect(watch.mock.calls.map(([request]) => request.messageId)).toEqual([messageId, messageId]);
  expect(sessionStorage.getItem(controlKey)).toBeNull();
  expect(send).toHaveBeenCalledTimes(1);
});

it('refreshes an unconfirmed control by ID even if it is still at the head of the queue', async () => {
  const read = vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page());
  const send = vi.spyOn(chatClient, 'submitControl').mockImplementation((request) => {
    read.mockResolvedValue(page({ unchanged: true, state: { turnOpen: true, activeMessageId: request.messageId } }));
    return admit(request);
  });
  const watch = vi
    .spyOn(chatStreamClient, 'watchTurn')
    .mockImplementationOnce(() => failedWatch(failure('invalid_input', 'agentcore.invalid_input', 400)))
    .mockImplementation(async function* () {
      yield create(frame, { event: { case: 'controlApplied', value: {} } });
    });
  const result = composer();
  await waitFor(() => expect(result.current.turn.history.isSuccess).toBe(true));
  await act(() => result.current.turn.submitControl(config));
  await waitFor(() => expect(result.current.turn.unconfirmed).toBe(true));
  const { messageId } = send.mock.calls[0][0];
  expect(watch).toHaveBeenCalledTimes(1);
  expect(result.current.turn.history.data?.activeMessageId).toBe(messageId);
  act(() => result.current.turn.confirmSettings());
  expect(result.current.turn.unconfirmed).toBe(true);
  read.mockResolvedValue(page());
  await act(() => result.current.turn.refresh());
  await waitFor(() => expect(result.current.turn.receipts[0]?.result).toEqual({ status: 'completed' }));
  expect(watch.mock.calls.map(([request]) => request.messageId)).toEqual([messageId, messageId]);
  expect(send).toHaveBeenCalledTimes(1);
});

it.each(['admission', 'watch'])(
  'detaches a late %s on a user switch without stopping or losing the old draft',
  async (stage) => {
    vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page());
    const finish = gate();
    const send = vi.spyOn(chatClient, 'submitControl').mockImplementation(async (request) => {
      if (stage === 'admission') await finish.pending;
      return admit(request);
    });
    const watch = vi.spyOn(chatStreamClient, 'watchTurn').mockImplementation(async function* () {
      await finish.pending;
      yield create(frame, { event: { case: 'completedTurnClock', value: 6n } });
    });
    const stop = vi.spyOn(chatClient, 'stopTurn');
    const original = composer();
    await waitFor(() => expect(original.current.turn.history.isSuccess).toBe(true));
    const { drafts } = original.current.chats;
    act(() => original.current.turn.setDraft('original'));
    act(() => void original.current.turn.send(target));
    const request = stage === 'admission' ? send : watch;
    await waitFor(() => expect(request).toHaveBeenCalledTimes(1));
    const options = request.mock.calls[0][1];
    expect(options?.headers).toEqual({ 'X-Tenant-Id': session.tenantId });
    act(() => original.current.turn.setDraft('next'));
    cleanup();
    expect(options?.signal?.aborted).toBe(true);
    const other = composer(true, 'other');
    await waitFor(() => expect(other.current.turn.history.isSuccess).toBe(true));
    await act(async () => finish.open());
    expect(other.current.turn.draft).toBe('');
    expect(other.current.turn.items).toEqual([]);
    expect(other.current.turn.recoverable).toBe('');
    expect(drafts.get('saved')).toMatchObject({
      draft: 'next',
      unconfirmed: [{ messageId: send.mock.calls[0][0].messageId, draft: 'original' }],
    });
    expect(send).toHaveBeenCalledTimes(1);
    expect(watch).toHaveBeenCalledTimes(stage === 'admission' ? 0 : 1);
    expect(stop).not.toHaveBeenCalled();
  },
);

it('allows an acknowledged owner outside the page and retains a queued append until it is recorded', async () => {
  const read = vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page({ state: open }));
  const watch = vi.spyOn(chatStreamClient, 'watchTurn');
  const send = vi.spyOn(chatClient, 'submitControl').mockImplementation((request) => {
    const { messageId } = request;
    read.mockResolvedValue(page({ state: { ...open, pending: [{ messageId, text: 'append' }] } }));
    return admit(request);
  });
  const result = composer();
  await waitFor(() => expect(result.current.turn.live?.messageId).toBe('owner'));
  act(() => result.current.turn.setDraft('append'));
  await act(() => result.current.turn.send(target));
  await waitFor(() => expect(result.current.turn.history.data?.pending).toHaveLength(1));
  expect(send.mock.calls[0]?.[0]).toMatchObject({
    expectedTurnClock: 5n,
    action: { case: 'input', value: { text: 'append' } },
  });
  expect(read.mock.calls.at(-1)?.[0].checkMessageIds).toEqual([send.mock.calls[0]?.[0].messageId]);
  expect(result.current.chats.drafts.get('saved')?.unconfirmed).toHaveLength(1);
  expect(result.current.turn.recoverable).toBe('');
  const user = result.current.turn.history.data?.pending[0];
  if (!user) throw new Error('Missing pending append');
  read.mockResolvedValue(
    page({
      state: { ...open, headCommitIndex: 6n },
      items: [{ pos: { commitIndex: 6n }, content: { case: 'user', value: user } }],
    }),
  );
  await act(() => result.current.turn.refresh());
  await waitFor(() => expect(result.current.chats.drafts.has('saved')).toBe(false));
  expect(send).toHaveBeenCalledTimes(1);
  expect(watch).toHaveBeenCalledTimes(1);
  expect(watch.mock.calls[0]?.[0].messageId).toBe('owner');
});

it('checks appends together and never uses a shared failure notice as either input receipt', async () => {
  const read = vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page({ state: open }));
  const finish = gate();
  const watch = vi.spyOn(chatStreamClient, 'watchTurn').mockImplementation(async function* () {
    await finish.pending;
    yield create(frame, { event: { case: 'failureNotice', value: 'Generation failed' } });
    throw conflict;
  });
  const pending: string[] = [];
  const send = vi.spyOn(chatClient, 'submitControl').mockImplementation((request) => {
    if (!request.messageId) throw new Error('Missing input ID');
    pending.push(request.messageId);
    read.mockResolvedValue(
      page({ unchanged: true, state: { ...open, pending: pending.map((messageId) => ({ messageId })) } }),
    );
    return admit(request);
  });
  const result = composer();
  await waitFor(() => expect(result.current.turn.live?.messageId).toBe('owner'));
  async function append(text: string, count: number) {
    act(() => result.current.turn.setDraft(text));
    await act(() => result.current.turn.send(target));
    await waitFor(() => expect(result.current.turn.history.data?.pending).toHaveLength(count));
  }
  await append('first', 1);
  await append('second', 2);
  expect(read.mock.calls.at(-1)?.[0].checkMessageIds).toEqual(pending);
  expect(result.current.turn.recoverable).toBe('');
  expect(pending[0]).not.toBe(pending[1]);
  act(() => result.current.turn.setDraft('third'));
  read.mockResolvedValue(page({ state: { turnClock: 6n }, recordedMessageIds: [pending[0]] }));
  act(() => finish.open());
  await waitFor(() => expect(result.current.turn.recoverable).toBe('second'));
  expect(result.current.turn.turnError).toBeUndefined();
  expect(result.current.chats.drafts.get('saved')).toEqual({
    draft: 'third',
    unconfirmed: [{ messageId: pending[1], draft: 'second', admitted: true }],
  });
  expect(watch.mock.calls.map(([request]) => request.messageId)).toEqual(['owner']);
  expect(send).toHaveBeenCalledTimes(2);
});

it('keeps a live owner and cursor through repeated connection failures', async () => {
  vi.useFakeTimers();
  vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page({ state: open }));
  const send = vi.spyOn(chatClient, 'submitControl');
  const finish = gate();
  const watch = vi
    .spyOn(chatStreamClient, 'watchTurn')
    .mockImplementationOnce(async function* () {
      yield create(frame, { requestIndex: 1, offset: '3-0', event: { case: 'textDelta', value: 'one' } });
      throw new TypeError('Network interruption');
    })
    .mockImplementationOnce(() => failedWatch(new TypeError('Network interruption')))
    .mockImplementationOnce(() => failedWatch(new TypeError('Network interruption')))
    .mockImplementation(async function* () {
      yield create(frame, { requestIndex: 1, offset: '3-1', event: { case: 'textDelta', value: ' two' } });
      await finish.pending;
    });
  const result = composer();
  await act(() => vi.advanceTimersByTimeAsync(10));
  await act(() => vi.advanceTimersByTimeAsync(7100));
  expect(watch.mock.calls.map(([req]) => [req.messageId, req.afterOffset])).toEqual([
    ['owner', ''],
    ['owner', '3-0'],
    ['owner', '3-0'],
    ['owner', '3-0'],
  ]);
  expect(result.current.turn.items.at(-1)?.content.value).toBe('one two');
  expect(send).not.toHaveBeenCalled();
  cleanup();
  finish.open();
});

const owner = { conversationId: session.conversationId, messageId: 'owner' };

async function failedStop(error = new Error('timeout'), request?: Promise<void>) {
  const cancelling = page({ state: { ...open, canAppend: false, phase: 'cancelling' } });
  const read = vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page({ state: open }));
  const stop = vi
    .spyOn(chatClient, 'stopTurn')
    .mockImplementationOnce(async () => {
      await request;
      throw error;
    })
    .mockResolvedValue(create(AgentChatService.method.stopTurn.output));
  const result = composer();
  await waitFor(() => expect(result.current.turn.stopId).toBe('owner'));
  read.mockResolvedValue(cancelling);
  return { result, stop, read, cancelling };
}

it('locks the confirmed owner after a successful stop retry', async () => {
  const request = gate();
  const refresh = gate();
  const timeout = failure('timeout', 'rpc.deadline_exceeded', 504);
  const { result, stop, read, cancelling } = await failedStop(timeout, request.pending);
  const original = result.current.turn.stop!;
  act(() => {
    original();
    original();
  });
  await waitFor(() => expect(result.current.turn.stopDisabled).toBe(true));
  expect(stop).toHaveBeenCalledTimes(1);
  read.mockImplementation(() => refresh.pending.then(() => cancelling));
  request.open();
  await waitFor(() => expect(result.current.turn.stopError).toBe(timeout));
  expect(result.current.turn.stopDisabled).toBe(true);
  refresh.open();
  await waitFor(() => expect(result.current.turn.stopDisabled).toBe(false));
  expect(result.current.turn).toMatchObject({ stopping: true, stopError: timeout });
  const success = gate();
  read.mockImplementation(() => success.pending.then(() => cancelling));
  act(result.current.turn.stop!);
  await waitFor(() => expect(result.current.turn.history.fetchStatus).toBe('fetching'));
  success.open();
  await waitFor(() => expect(result.current.turn.history.fetchStatus).toBe('idle'));
  expect(result.current.turn.history.data?.phase).toBe('cancelling');
  expect(result.current.turn).toMatchObject({ stopDisabled: true, stopError: null });
  expect(stop.mock.calls.map(([req]) => req)).toEqual([owner, owner]);
});

it('drops the old stop and ignores its callback after a handoff', async () => {
  const { read, result, stop } = await failedStop();
  act(result.current.turn.stop!);
  await waitFor(() => expect(result.current.turn).toMatchObject({ stopDisabled: false, stopping: true }));
  const retry = result.current.turn.stop!;
  read.mockResolvedValue(page({ state: { ...open, turnClock: 6n, activeMessageId: 'next' } }));
  await act(async () => {
    await result.current.turn.reload();
  });
  await waitFor(() => expect(result.current.turn.stopId).toBe('next'));
  expect(result.current.turn).toMatchObject({ stopping: false, stopDisabled: false, stopError: null });
  await act(async () => retry());
  expect(stop).toHaveBeenCalledTimes(1);
});

it('waits for the owner before retrying a cancellation on a cold mount', async () => {
  const error = failure('internal', 'agentcore.wakeup_enqueue_failed', 500);
  const { result: first, read, cancelling, stop } = await failedStop(error);
  act(first.current.turn.stop!);
  await waitFor(() => expect(first.current.turn.stopError).toBe(error));
  cleanup();
  const mount = gate();
  read.mockImplementation(() => mount.pending.then(() => cancelling));
  const result = composer();
  expect(result.current.turn.history.fetchStatus).toBe('fetching');
  expect(result.current.turn.stop).toBeUndefined();
  mount.open();
  await waitFor(() =>
    expect(result.current.turn).toMatchObject({ stopping: true, stopDisabled: false, stopError: null }),
  );
  act(result.current.turn.stop!);
  await waitFor(() => expect(stop.mock.calls.map(([req]) => req)).toEqual([owner, owner]));
});

it('allows retrying an accepted first message before history exists', async () => {
  vi.spyOn(chatClient, 'getConversation').mockRejectedValue(notFound);
  vi.spyOn(chatClient, 'submitControl').mockImplementation(admit);
  const stop = vi
    .spyOn(chatClient, 'stopTurn')
    .mockRejectedValueOnce(new Error('timeout'))
    .mockResolvedValue(create(AgentChatService.method.stopTurn.output));
  const result = composer(false);
  act(() => result.current.turn.setDraft('hello'));
  await act(() => result.current.turn.send(target));
  await waitFor(() => expect(result.current.turn.live?.accepted).toBe(true));
  act(result.current.turn.stop!);
  await waitFor(() => expect(result.current.turn.stopError).toBeTruthy());
  await waitFor(() => expect(result.current.turn.history).toMatchObject({ data: null, fetchStatus: 'idle' }));
  expect(result.current.turn.stopDisabled).toBe(false);
  act(result.current.turn.stop!);
  await waitFor(() => expect(stop).toHaveBeenCalledTimes(2));
});

it('resumes only the interrupted watch at its last offset and stops the same owner without resubmitting', async () => {
  const read = vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page());
  const send = vi.spyOn(chatClient, 'submitControl').mockImplementation((request) => {
    const { messageId } = request;
    read.mockResolvedValue(
      page({
        state: { ...open, activeMessageId: messageId, headCommitIndex: 1n },
        items: [{ pos: { commitIndex: 1n }, content: { case: 'user', value: { messageId, text: 'question' } } }],
      }),
    );
    return admit(request);
  });
  const first = create(frame, { requestIndex: 1, offset: '3-0', event: { case: 'textDelta', value: 'one' } });
  const finish = gate();
  const watch = vi
    .spyOn(chatStreamClient, 'watchTurn')
    .mockImplementationOnce(async function* () {
      yield first;
      throw new TypeError('Connection lost');
    })
    .mockImplementation(async function* ({ messageId }) {
      yield first;
      yield create(frame, { requestIndex: 1, offset: '3-1', event: { case: 'textDelta', value: ' two' } });
      await finish.pending;
      throw failure('canceled', 'rpc.canceled', 499, settlementFor(messageId));
    });
  const stop = vi.spyOn(chatClient, 'stopTurn').mockResolvedValue(create(AgentChatService.method.stopTurn.output));
  const result = composer();
  await waitFor(() => expect(result.current.turn.history.isSuccess).toBe(true));
  act(() => result.current.turn.setDraft('question'));
  await act(() => result.current.turn.send(target));
  const { conversationId, messageId } = send.mock.calls[0][0];
  await waitFor(() => expect(result.current.turn.items.at(-1)?.content.value).toBe('one two'), { timeout: 3000 });
  expect(watch.mock.calls.map(([request]) => request)).toEqual([
    { conversationId, messageId, afterOffset: '' },
    { conversationId, messageId, afterOffset: '3-0' },
  ]);
  act(() => {
    result.current.turn.stop?.();
  });
  await waitFor(() => expect(result.current.turn.stopping).toBe(true));
  expect(stop.mock.calls.map(([request]) => request)).toEqual([{ conversationId, messageId }]);
  read.mockResolvedValue(page({ state: { turnClock: 6n, headCommitIndex: 3n } }));
  act(() => finish.open());
  await waitFor(() => expect(result.current.turn.live).toBeNull());
  expect(result.current.turn.stop).toBeUndefined();
  expect(result.current.turn.recoverable).toBe('');
  expect(send).toHaveBeenCalledTimes(1);
});

it('checks lost receipts by ID on remount even after the input has left the latest page', async () => {
  setActiveTenantId(session.tenantId, { userId: session.userId });
  const written = crypto.randomUUID();
  const rejected = crypto.randomUUID();
  const drafts = new Map<string, ChatDraft>([
    [
      session.conversationId,
      {
        draft: 'new draft',
        unconfirmed: [
          { messageId: rejected, draft: 'rejected' },
          { messageId: written, draft: 'sent' },
        ],
      },
    ],
  ]);
  const send = vi.spyOn(chatClient, 'submitControl');
  const read = vi.spyOn(chatClient, 'getConversation').mockImplementation(({ checkMessageIds }) =>
    Promise.resolve(
      page({
        state: { turnClock: 40n, headCommitIndex: 90n },
        nextBefore: { commitIndex: 59n },
        items: [
          { pos: { commitIndex: 90n }, content: { case: 'user', value: { messageId: 'other', text: 'rejected' } } },
        ],
        recordedMessageIds: checkMessageIds?.filter((id) => id === written),
      }),
    ),
  );
  const client = new QueryClient();
  const { result } = renderHook(() => useChatTurn(session, drafts, vi.fn<(text: string) => () => boolean>()), {
    wrapper: ({ children }) => <QueryClientProvider client={client}>{children}</QueryClientProvider>,
  });
  await waitFor(() => expect(result.current.history.isSuccess).toBe(true));
  expect(read).toHaveBeenCalledTimes(1);
  expect(read.mock.calls[0]?.[0].checkMessageIds).toEqual([rejected, written]);
  expect(drafts.get(session.conversationId)?.unconfirmed).toEqual([{ messageId: rejected, draft: 'rejected' }]);
  expect(result.current.recoverable).toBe('rejected');
  act(() => result.current.restore());
  expect(result.current.draft).toBe('new draft');
  act(() => result.current.setDraft(''));
  act(() => result.current.restore());
  expect(result.current.draft).toBe('rejected');
  expect(result.current.recoverable).toBe('');
  expect(send).not.toHaveBeenCalled();
});

it('does not offer a committed failure for resend when the question is outside the page', async () => {
  const read = vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page({ state: { turnClock: 6n } }));
  const send = vi.spyOn(chatClient, 'submitControl').mockImplementation(async ({ conversationId, messageId }) => {
    if (!conversationId || !messageId) throw new Error('Missing submission identity');
    throw failure('internal', 'agentcore.wakeup_enqueue_failed', 500, {
      admitted_conversation_id: conversationId,
      admitted_message_id: messageId,
    });
  });
  const finish = gate();
  vi.spyOn(chatStreamClient, 'watchTurn').mockImplementation(async function* () {
    yield create(frame, { event: { case: 'failureNotice', value: 'Generation failed' } });
    await finish.pending;
    throw new TypeError('Connection lost before the trailer');
  });
  const result = composer();
  await waitFor(() => expect(result.current.turn.history.isSuccess).toBe(true));
  act(() => result.current.turn.setDraft('question'));
  await act(() => result.current.turn.send(target));
  const { messageId } = send.mock.calls[0][0];
  await waitFor(() => expect(result.current.turn.live?.failureNotice).toBe('Generation failed'));
  expect(result.current.turn.controlError).toBe('dispatch');
  expect(result.current.chats.drafts.get('saved')?.unconfirmed).toEqual([
    { messageId, draft: 'question', admitted: true },
  ]);
  read.mockImplementation(({ checkMessageIds }) =>
    Promise.resolve(
      page({
        state: { turnClock: 7n, headCommitIndex: 10n },
        nextBefore: { commitIndex: 10n },
        items: [{ pos: { commitIndex: 10n }, content: { case: 'failureNotice', value: 'Generation failed' } }],
        recordedMessageIds: checkMessageIds?.filter((id) => id === messageId),
      }),
    ),
  );
  act(() => finish.open());
  await waitFor(() => expect(result.current.turn.live).toBeNull());
  expect(read.mock.calls.at(-1)?.[0].checkMessageIds).toEqual([messageId]);
  expect(result.current.turn.controlError).toBeNull();
  expect(send).toHaveBeenCalledTimes(1);
  expect(result.current.chats.drafts.has('saved')).toBe(false);
  expect(result.current.turn.recoverable).toBe('');
});

it.each(['missing', 'failed'])('keeps manual recovery across a model choice after a %s first read', async (state) => {
  const read = vi.spyOn(chatClient, 'getConversation');
  const send = vi.spyOn(chatClient, 'submitControl');
  if (state === 'failed') {
    read.mockImplementation(({ conversationId }) =>
      Promise.resolve(page({ state: { conversationId, turnClock: 0n, initialized: false, phase: 'failed' } })),
    );
    send.mockImplementation(admit);
  } else {
    read.mockRejectedValue(notFound);
    send.mockRejectedValue(new TypeError('Lost receipt'));
  }
  vi.spyOn(chatStreamClient, 'watchTurn').mockImplementation(() =>
    failedWatch(state === 'failed' ? conflict : notFound),
  );
  const result = composer(false);
  const original = result.current.chats.session.conversationId;
  act(() => result.current.turn.setDraft('original'));
  await act(() => result.current.turn.send(target));
  await waitFor(() => expect(result.current.turn.missing).toBe(true));
  const selection = { ...target, model: 'other' };
  act(() => result.current.chats.editDraft(selection));
  expect(result.current.turn.draft).toBe('');
  expect(result.current.turn.recoverable).toBe('original');
  act(() => result.current.turn.restore());
  act(() => result.current.chats.editDraft());
  const { chats, turn } = result.current;
  expect(chats.session.conversationId).not.toBe(original);
  expect(chats.session.resume).toBe(false);
  expect(chats.selection).toEqual(selection);
  expect(chats.drafts.get(chats.session.conversationId)).toEqual({ draft: 'original', unconfirmed: [] });
  expect(turn.draft).toBe('original');
  expect(send).toHaveBeenCalledTimes(1);
});

const parked = { revertClock: 1n, turnClock: 5n, turnOpen: false, stage: 'await_pending' };
const continuing = { revertClock: 2n, turnClock: 7n, turnOpen: true, stage: 'tool_completed', phase: 'running' };

it('allows input and answers after the local resume becomes the acknowledged owner', async () => {
  const idle = page({ state: { stage: 'completed_success' } });
  const read = vi.spyOn(chatClient, 'getConversation').mockResolvedValue(idle);
  const send = vi.spyOn(chatClient, 'submitControl').mockImplementation(admit);
  const stream = gate();
  const watch = vi.spyOn(chatStreamClient, 'watchTurn').mockImplementation(async function* () {
    await stream.pending;
    yield create(frame, { event: { case: 'completedTurnClock', value: open.turnClock } });
  });
  const result = composer();
  await waitFor(() => expect(result.current.turn.canResume).toBe(true));
  await act(() => result.current.turn.submitControl({ case: 'resume', value: {} }));
  const owner = send.mock.calls[0][0].messageId;
  expect(result.current.turn.busy).toBe(true);
  read.mockResolvedValue(page({ state: { ...open, activeMessageId: owner } }));
  await act(async () => {
    await result.current.turn.reload();
  });
  await waitFor(() => expect(result.current.turn.canAnswerAsk).toBe(true));
  act(() => result.current.turn.setDraft('follow up'));
  await act(() => result.current.turn.send(target));
  await waitFor(() => expect(result.current.turn.busy).toBe(false));
  await act(() =>
    result.current.turn.submitAskResponse({
      askId: 1n,
      expectedRevertClock: 0n,
      answers: { mode: create(QuestionAnswerSchema, { skipped: true }) },
    }),
  );
  expect(send.mock.calls.map(([req]) => [req.action?.case, req.expectedTurnClock])).toEqual([
    ['resume', 4n],
    ['input', 5n],
    ['submitAskResponse', 5n],
  ]);
  expect(watch).toHaveBeenCalledTimes(1);
  expect(watch.mock.calls[0][0].messageId).toBe(owner);
  await act(async () => stream.open());
});

it.each([{ sessionType: 'subagent' }, { parentConversationId: 'parent' }])(
  'rejects a direct ask reply for a child identified by %o',
  async (state) => {
    vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page({ state, pendingAsks: [{ askId: 1n }] }));
    const send = vi.spyOn(chatClient, 'submitControl').mockImplementation(admit);
    const result = composer();
    await waitFor(() => expect(result.current.turn.pendingAsks).toHaveLength(1));
    expect(result.current.turn.canAnswerAsk).toBe(false);
    await expect(
      result.current.turn.submitAskResponse({ askId: 1n, expectedRevertClock: 0n, answers: {} }),
    ).rejects.toThrow('Cannot submit form in the current session state');
    expect(send).not.toHaveBeenCalled();
  },
);

it('submits a follow-up to a system turn at its clock without opening a watch', async () => {
  const system = { ...continuing, canAppend: true };
  const read = vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page({ state: system }));
  const send = vi.spyOn(chatClient, 'submitControl').mockImplementation((request) => {
    const { messageId } = request;
    read.mockResolvedValue(page({ state: { ...system, pending: [{ messageId, text: 'append' }] } }));
    return admit(request);
  });
  const watch = vi.spyOn(chatStreamClient, 'watchTurn');
  const stop = vi.spyOn(chatClient, 'stopTurn').mockResolvedValue(create(AgentChatService.method.stopTurn.output));
  const result = composer();
  await waitFor(() => expect(result.current.turn.history.isSuccess).toBe(true));
  expect(result.current.turn).toMatchObject({ systemTurn: true, busy: false, canAnswerAsk: true });
  act(() => result.current.turn.setDraft('append'));
  await act(() => result.current.turn.send(target));
  await waitFor(() => expect(result.current.turn.history.data?.pending).toHaveLength(1));
  expect(send.mock.calls[0]?.[0]).toMatchObject({
    expectedTurnClock: 7n,
    action: { case: 'input', value: { text: 'append' } },
  });
  expect(result.current.turn.history.data).toMatchObject({ activeMessageId: '', pending: [{ text: 'append' }] });
  act(() => result.current.turn.stop?.());
  await waitFor(() =>
    expect(stop).toHaveBeenCalledWith(
      { conversationId: session.conversationId, targetTurn: { revertClock: 2n, turnClock: 7n } },
      expect.anything(),
    ),
  );
  expect(watch).not.toHaveBeenCalled();
});

it('answers a form during a system turn without starting a message stream', async () => {
  vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page({ state: { ...continuing, canAppend: true } }));
  const send = vi.spyOn(chatClient, 'submitControl').mockImplementation(admit);
  const watch = vi.spyOn(chatStreamClient, 'watchTurn');
  const result = composer();
  await waitFor(() => expect(result.current.turn.canAnswerAsk).toBe(true));
  const answer = {
    askId: 3n,
    expectedRevertClock: 2n,
    answers: { mode: create(QuestionAnswerSchema, { answers: ['Fast'] }) },
  };
  await act(() => result.current.turn.submitAskResponse(answer));
  expect(send.mock.calls[0]?.[0]).toMatchObject({
    expectedTurnClock: 7n,
    action: { case: 'submitAskResponse', value: answer },
  });
  expect(watch).not.toHaveBeenCalled();
});

it('keeps the composer busy when an open system turn cannot append', async () => {
  vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page({ state: continuing }));
  const send = vi.spyOn(chatClient, 'submitControl');
  const watch = vi.spyOn(chatStreamClient, 'watchTurn');
  const result = composer();
  await waitFor(() => expect(result.current.turn.history.isSuccess).toBe(true));
  expect(result.current.turn).toMatchObject({ systemTurn: true, busy: true, canAnswerAsk: false });
  act(() => result.current.turn.setDraft('blocked'));
  await act(() => result.current.turn.send(target));
  expect(send).not.toHaveBeenCalled();
  expect(watch).not.toHaveBeenCalled();
});

it('wait projection: a completed watch releases the message but retains the parked tool', async () => {
  const tool = { instanceId: 'wait-1', name: 'await_event', argumentsJson: '{"timeout":60}' };
  const submit = vi.spyOn(chatClient, 'submitControl');
  const read = vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page({ state: { ...open, revertClock: 1n } }));
  vi.spyOn(chatStreamClient, 'watchTurn').mockImplementation(async function* () {
    read.mockResolvedValue(page({ state: parked, items: [{ content: { case: 'tool', value: tool } }] }));
    yield create(frame, { event: { case: 'completedTurnClock', value: parked.turnClock } });
  });
  const result = composer();
  await waitFor(() => expect(result.current.turn).toMatchObject({ waitingTurn: true, live: null, busy: false }));
  expect(result.current.turn.items).toMatchObject([{ content: { case: 'tool', value: tool } }]);
  expect(submit).not.toHaveBeenCalled();
});

const waitProjections = [
  { state: parked, kind: 'waiting', busy: false, stoppable: true },
  { state: { ...continuing, stage: 'await_pending' }, kind: 'system', busy: true, stoppable: true },
  { state: { ...continuing, phase: '' }, kind: 'unknown', busy: true, stoppable: false },
  { state: { ...parked, stage: 'tool_completed' }, kind: 'idle', busy: false, stoppable: false },
  { state: { ...parked, outcome: ChatOutcome.SUCCESS }, kind: 'settled', busy: false, stoppable: false },
  { state: { ...parked, turnClock: 0n }, kind: 'uninitialized', busy: true, stoppable: false },
] as const;

it.each(waitProjections)(
  'wait projection: $kind has one classification and no message owner',
  async ({ state, kind, busy, stoppable }) => {
    vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page({ state }));
    const watch = vi.spyOn(chatStreamClient, 'watchTurn');
    const result = composer();
    await waitFor(() => expect(result.current.turn.history.isSuccess).toBe(true));
    expect(result.current.turn).toMatchObject({
      waitingTurn: kind === 'waiting',
      systemTurn: kind === 'system',
      unknownTurn: kind === 'unknown',
      live: null,
      busy,
    });
    expect(!!result.current.turn.stop).toBe(stoppable);
    expect(watch).not.toHaveBeenCalled();
  },
);

it.each([
  { state: parked, phase: 'cancelling', stopping: true },
  { state: parked, phase: '', stopping: false },
  { state: continuing, phase: 'cancelling', stopping: true },
])(
  'wait projection: stop targets $state.stage and follows refreshed phase $phase',
  async ({ state, phase, stopping }) => {
    const read = vi.spyOn(chatClient, 'getConversation').mockResolvedValue(page({ state }));
    const stop = vi.spyOn(chatClient, 'stopTurn').mockResolvedValue(create(AgentChatService.method.stopTurn.output));
    const result = composer();
    await waitFor(() => expect(result.current.turn.stop).toBeDefined());
    read.mockResolvedValue(page({ state: { ...state, phase, headCommitIndex: 3n } }));
    act(() => {
      result.current.turn.stop?.();
    });
    await waitFor(() => {
      expect(result.current.turn.history.data).toMatchObject({ headCommitIndex: 3n, phase });
      expect(result.current.turn.stopping).toBe(stopping);
    });
    const { revertClock, turnClock } = state;
    expect(stop).toHaveBeenCalledWith(
      { conversationId: session.conversationId, targetTurn: { revertClock, turnClock } },
      expect.anything(),
    );
    expect(result.current.turn.busy).toBe(stopping || state.turnOpen);
    expect(result.current.turn.stop).toBeDefined();
  },
);
