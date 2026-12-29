import { create, type MessageInitShape } from '@bufbuild/protobuf';
import {
  AgentChatService,
  AgentObservationService,
  AgentStreamService,
  ChatOutcome,
  ConversationStateSchema,
  ConversationSummarySchema,
  parseApiError,
  type GetConversationResponse,
} from '@memoh/api-sdk';
import { onlineManager, QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, cleanup, renderHook, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, expect, it, vi } from 'vitest';
import { observationClient } from '#shared/api/clients';
import { setActiveTenantId } from '#shared/session/tenantStore';
import {
  chatClient,
  chatConversationsKey,
  chatStreamClient,
  useChatHistory,
  type ChatSession,
  type DirectoryItem,
} from './chatHistory';

const session: ChatSession = {
  tenantId: 'tenant',
  userId: 'user',
  conversationId: 'conversation',
  resume: true,
  listed: true,
};
const schema = AgentChatService.method.getConversation.output;
type State = Omit<MessageInitShape<typeof ConversationStateSchema>, '$typeName'>;
type WindowInit = Pick<MessageInitShape<typeof schema>, 'items' | 'nextBefore' | 'recordedMessageIds' | 'unchanged'>;
let client: QueryClient;

function deferred<T>() {
  let resolve!: (value: T) => void;
  let reject!: (error: unknown) => void;
  const promise = new Promise<T>((finish, fail) => {
    resolve = finish;
    reject = fail;
  });
  return { promise, resolve, reject };
}

function rows(...ids: bigint[]) {
  return ids.map((commitIndex) => ({ pos: { commitIndex } }));
}

function snapshot(headCommitIndex: bigint, state: State = {}, data: WindowInit = {}) {
  return create(schema, {
    state: create(ConversationStateSchema, {
      conversationId: session.conversationId,
      turnClock: 1n,
      headCommitIndex,
      ...state,
    }),
    ...data,
  });
}

function confirmation(state: State) {
  return create(AgentObservationService.method.getConversationState.output, { state: snapshot(2n, state).state });
}

function confirm(state: State) {
  return vi.spyOn(observationClient, 'getConversationState').mockResolvedValue(confirmation(state));
}

function observe(...frames: (State | Promise<State>)[]) {
  return vi.spyOn(chatStreamClient, 'observe').mockImplementation(async function* ({ conversationId }, options) {
    for (const frame of frames) {
      yield Promise.resolve(frame).then((value) =>
        create(AgentStreamService.method.observe.output, { state: { conversationId, turnClock: 1n, ...value } }),
      );
    }
    const signal = options?.signal;
    if (signal && !signal.aborted) {
      await new Promise((resolve) => signal.addEventListener('abort', resolve, { once: true }));
    }
  });
}

function mount(ids?: () => string[], directoryItem?: DirectoryItem) {
  return renderHook((current) => useChatHistory(current, { current: null }, directoryItem, ids), {
    initialProps: session,
    wrapper: ({ children }) => <QueryClientProvider client={client}>{children}</QueryClientProvider>,
  });
}

beforeEach(() => {
  client = new QueryClient();
  setActiveTenantId(session.tenantId, { userId: session.userId });
});

afterEach(() => {
  cleanup();
  client.clear();
  vi.restoreAllMocks();
  vi.useRealTimers();
  setActiveTenantId(null);
});

it.each([
  { owner: 'acknowledged user message', canAppend: true },
  { owner: 'standalone control', canAppend: false },
])('replaces the entire state for a same-head $owner without fetching history', async ({ canAppend }) => {
  const active = { turnOpen: true, activeMessageId: 'owner', phase: 'running' };
  const first = snapshot(
    2n,
    { ...active, pending: [{ messageId: 'owner' }] },
    {
      items: [{ pos: { commitIndex: 2n } }],
      nextBefore: { commitIndex: 2n },
      recordedMessageIds: ['saved'],
    },
  );
  const read = vi.spyOn(chatClient, 'getConversation').mockResolvedValue(first);
  const ack = deferred<State>();
  const cancel = deferred<State>();
  const release = deferred<State>();
  observe(ack.promise, cancel.promise, release.promise);
  const { result } = mount(() => ['saved']);
  await waitFor(() => expect(result.current.history.data?.pending).toHaveLength(1));
  const settings = {
    providerId: 'provider',
    model: 'new',
    reasoningEffort: 'high',
    serviceTier: 'priority',
    thinkingBudgetTokens: 2048n,
  };
  const check = confirm({ ...active, settings, canAppend });
  await act(async () => ack.resolve({ ...active, headCommitIndex: 2n, settings, canAppend }));
  await waitFor(() => expect(result.current.history.data).toMatchObject({ ...settings, canAppend, pending: [] }));
  await act(async () => cancel.resolve({ ...active, headCommitIndex: 2n, phase: 'cancelling' }));
  await waitFor(() => expect(result.current.history.data?.phase).toBe('cancelling'));
  expect(result.current.history.data).toMatchObject({ turnOpen: true, activeMessageId: 'owner', canAppend: false });
  expect(check).toHaveBeenCalledTimes(canAppend ? 1 : 0);
  check.mockResolvedValue(confirmation({}));
  await act(async () => release.resolve({ headCommitIndex: 2n }));
  await waitFor(() => expect(result.current.history.data?.turnOpen).toBe(false));
  expect(result.current.history.data).toMatchObject({
    canAppend: false,
    turnOpen: false,
    activeMessageId: '',
    model: '',
    providerId: '',
    recordedMessageIds: ['saved'],
  });
  expect(result.current.thinkingBudgetTokens).toBeUndefined();
  expect(result.current.history.data?.items).toBe(first.items);
  expect(result.current.history.data?.nextBefore).toBe(first.nextBefore);
  expect(read).toHaveBeenCalledTimes(1);
  expect(check).toHaveBeenCalledTimes(canAppend ? 2 : 1);
});

it('keeps the history budget when observation is offline', async () => {
  const read = vi
    .spyOn(chatClient, 'getConversation')
    .mockResolvedValue(snapshot(3n, { settings: { thinkingBudgetTokens: 4096n } }));
  observe();
  const { result } = mount();
  await waitFor(() => expect(result.current.thinkingBudgetTokens).toBe(4096n));
  const online = onlineManager.isOnline();
  try {
    act(() => onlineManager.setOnline(false));
    await waitFor(() => expect(result.current.reconnecting).toBe(true));
    expect(result.current.thinkingBudgetTokens).toBe(4096n);
    expect(read).toHaveBeenCalledTimes(1);
  } finally {
    onlineManager.setOnline(online);
  }
});

it.each([
  ['disconnect', new TypeError('Network interruption')],
  ['server drain', parseApiError({ status: 499, code: 'rpc.canceled', kind: 'canceled' })],
] as const)('uses the first observation after a %s to recover the missed window', async (_, error) => {
  vi.useFakeTimers();
  const read = vi
    .spyOn(chatClient, 'getConversation')
    .mockResolvedValueOnce(snapshot(1n))
    .mockResolvedValue(snapshot(3n));
  const stream = observe({ headCommitIndex: 3n, phase: 'running' }).mockImplementationOnce(() => {
    throw error;
  });
  const { result } = mount();
  await act(() => vi.advanceTimersByTimeAsync(10));
  expect(result.current.reconnecting).toBe(true);
  expect(result.current.history.data?.headCommitIndex).toBe(1n);
  await act(() => vi.advanceTimersByTimeAsync(1100));
  expect(stream).toHaveBeenCalledTimes(2);
  expect(read).toHaveBeenCalledTimes(2);
  expect(read.mock.calls[1][0].knownHeadCommitIndex).toBe(1n);
  expect(result.current.history.data?.headCommitIndex).toBe(3n);
  expect(result.current.reconnecting).toBe(false);
});

it('lets a retried read cover receipts requested during backoff without another round trip', async () => {
  vi.useFakeTimers();
  const read = vi
    .spyOn(chatClient, 'getConversation')
    .mockRejectedValueOnce(new TypeError('Disconnected'))
    .mockResolvedValue(snapshot(1n, {}, { recordedMessageIds: ['sent'] }));
  observe();
  const ids: string[] = [];
  const { result } = mount(() => [...ids]);
  await act(() => vi.advanceTimersByTimeAsync(10));
  expect(result.current.reconnecting).toBe(true);
  ids.push('sent');
  const settled = result.current.reload();
  await act(() => vi.advanceTimersByTimeAsync(1100));
  expect((await settled).data?.recordedMessageIds).toEqual(['sent']);
  expect(read.mock.calls.map(([request]) => request.checkMessageIds)).toEqual([[], ['sent']]);
  expect(result.current.reconnecting).toBe(false);
});

it.each([400, 401, 426])('stops observation on terminal status %i even with a retry hint', async (status) => {
  const read = vi.spyOn(chatClient, 'getConversation').mockResolvedValue(snapshot(2n));
  const error = parseApiError({ status, retryable: true });
  const stream = observe().mockImplementation(() => {
    throw error;
  });
  const { result } = mount();
  await waitFor(() => expect(result.current.observation.error).toBe(error));
  expect(result.current.reconnecting).toBe(false);
  expect(result.current.history.data?.headCommitIndex).toBe(2n);
  expect(stream).toHaveBeenCalledTimes(1);
  expect(read).toHaveBeenCalledTimes(1);
});

it('publishes each usable window while newer heads coalesce behind one read', async () => {
  const first = deferred<GetConversationResponse>();
  const second = deferred<GetConversationResponse>();
  const last = deferred<GetConversationResponse>();
  const read = vi
    .spyOn(chatClient, 'getConversation')
    .mockReturnValueOnce(first.promise)
    .mockReturnValueOnce(second.promise)
    .mockReturnValue(last.promise);
  const next = deferred<State>();
  const stream = observe({ headCommitIndex: 2n }, { headCommitIndex: 3n }, next.promise, { headCommitIndex: 5n });
  const { result } = mount();
  await waitFor(() => expect(stream).toHaveBeenCalledTimes(1));
  expect(read).toHaveBeenCalledTimes(1);
  await act(async () => first.resolve(snapshot(1n)));
  await waitFor(() => expect(result.current.history.data?.headCommitIndex).toBe(1n));
  expect(read).toHaveBeenCalledTimes(2);
  expect(read.mock.calls[1][0]).toMatchObject({ knownHeadCommitIndex: 1n, expectedRevertClock: 0n });
  await act(async () => next.resolve({ headCommitIndex: 4n }));
  expect(read).toHaveBeenCalledTimes(2);
  await act(async () => second.resolve(snapshot(3n)));
  await waitFor(() => expect(result.current.history.data?.headCommitIndex).toBe(3n));
  expect(read.mock.calls[2][0].knownHeadCommitIndex).toBe(3n);
  await act(async () => last.resolve(snapshot(5n)));
  await waitFor(() => expect(result.current.history.data?.headCommitIndex).toBe(5n));
  expect(read).toHaveBeenCalledTimes(3);
});

it('does not retry a terminal error until requested and covers hints during that retry', async () => {
  const retry = deferred<GetConversationResponse>();
  const read = vi
    .spyOn(chatClient, 'getConversation')
    .mockResolvedValueOnce(snapshot(1n))
    .mockRejectedValueOnce(parseApiError({ status: 400 }))
    .mockReturnValueOnce(retry.promise)
    .mockResolvedValue(snapshot(3n));
  const before = deferred<State>();
  const during = deferred<State>();
  observe(before.promise, during.promise);
  const { result } = mount();
  await waitFor(() => expect(result.current.history.data?.headCommitIndex).toBe(1n));
  await act(async () => {
    await result.current.reload();
  });
  await waitFor(() => expect(result.current.history.isError).toBe(true));
  await act(async () => before.resolve({ headCommitIndex: 2n }));
  expect(read).toHaveBeenCalledTimes(2);
  const manual = result.current.reload();
  await act(async () => during.resolve({ headCommitIndex: 3n }));
  retry.resolve(snapshot(2n));
  expect((await manual).data?.headCommitIndex).toBe(2n);
  await waitFor(() => expect(result.current.history.data?.headCommitIndex).toBe(3n));
  expect(read).toHaveBeenCalledTimes(4);
});

it('preempts a stale initial read on a revision change without waiting for its transport', async () => {
  const old = deferred<GetConversationResponse>();
  const read = vi
    .spyOn(chatClient, 'getConversation')
    .mockReturnValueOnce(old.promise)
    .mockResolvedValue(snapshot(2n, { revertClock: 1n }));
  observe({ headCommitIndex: 8n }, { headCommitIndex: 2n, revertClock: 1n });
  const { result } = mount();
  await waitFor(() => expect(result.current.history.data?.revertClock).toBe(1n));
  expect(read.mock.calls[0][1]?.signal?.aborted).toBe(true);
  await act(async () => old.resolve(snapshot(8n, {}, { recordedMessageIds: ['late'] })));
  expect(result.current.history.data).toMatchObject({ headCommitIndex: 2n, recordedMessageIds: [] });
  expect(read).toHaveBeenCalledTimes(2);
});

it.each(['during', 'after'])(
  'does not reopen a cancelled owner when an old frame arrives %s readback',
  async (when) => {
    const running = { turnOpen: true, activeMessageId: 'owner', phase: 'running', canAppend: true };
    const stopping = { ...running, phase: 'cancelling', canAppend: false };
    const pending = deferred<GetConversationResponse>();
    const read = vi
      .spyOn(chatClient, 'getConversation')
      .mockResolvedValueOnce(snapshot(2n, running))
      .mockReturnValue(pending.promise);
    const late = deferred<State>();
    const close = deferred<State>();
    const check = confirm({});
    observe(late.promise, close.promise);
    const { result } = mount(() => ['written']);
    await waitFor(() => expect(result.current.history.data?.canAppend).toBe(true));
    const refresh = result.current.reload();
    const deliver = () => act(async () => late.resolve({ ...running, headCommitIndex: 2n }));
    if (when === 'during') await deliver();
    pending.resolve(snapshot(2n, stopping, { unchanged: true, recordedMessageIds: ['written'] }));
    await refresh;
    if (when === 'after') await deliver();
    expect(client.getQueryData(result.current.queryKey)).toMatchObject({
      ...stopping,
      recordedMessageIds: ['written'],
    });
    expect(check).not.toHaveBeenCalled();
    await act(async () => close.resolve({ headCommitIndex: 2n }));
    await waitFor(() => expect(result.current.history.data?.turnOpen).toBe(false));
    expect(check).toHaveBeenCalledTimes(1);
    expect(read).toHaveBeenCalledTimes(2);
  },
);

it.each(['page', 'observation'])(
  'keeps a confirmed stop across a later history head in a delayed %s',
  async (delayed) => {
    const running = { turnOpen: true, activeMessageId: 'owner', phase: 'running', canAppend: true };
    const stopping = { ...running, phase: 'cancelling', canAppend: false };
    const page = deferred<GetConversationResponse>();
    const read = vi
      .spyOn(chatClient, 'getConversation')
      .mockResolvedValueOnce(snapshot(2n, running))
      .mockReturnValue(page.promise);
    const update = deferred<State>();
    const next = deferred<State>();
    observe(update.promise, next.promise);
    const { result } = mount(() => ['written']);
    await waitFor(() => expect(result.current.history.data?.canAppend).toBe(true));
    const loading = result.current.reload();
    const stopped = { ...stopping, headCommitIndex: 2n };
    const newer = snapshot(3n, running, {
      items: rows(3n),
      nextBefore: { commitIndex: 3n },
      recordedMessageIds: ['written'],
    });
    if (delayed === 'page') await act(async () => update.resolve(stopped));
    const beforePage = delayed === 'page' ? stopping : running;
    await waitFor(() => expect(result.current.history.data).toMatchObject(beforePage));
    page.resolve(newer);
    await loading;
    if (delayed === 'observation') await act(async () => update.resolve(stopped));
    expect(client.getQueryData(result.current.queryKey)).toMatchObject({
      ...stopping,
      headCommitIndex: 3n,
      items: rows(3n),
      nextBefore: { commitIndex: 3n },
      recordedMessageIds: ['written'],
    });
    await act(async () => next.resolve({ ...running, activeMessageId: 'next', headCommitIndex: 3n, turnClock: 2n }));
    await waitFor(() =>
      expect(result.current.history.data).toMatchObject({ activeMessageId: 'next', canAppend: true }),
    );
    expect(read).toHaveBeenCalledTimes(2);
  },
);

const owner = { turnOpen: true, activeMessageId: 'owner', phase: 'running', canAppend: false };
const acknowledged = { ...owner, canAppend: true };
const cancelling = { ...owner, phase: 'cancelling' };
const idle = { turnOpen: false, activeMessageId: '', phase: '', canAppend: false };
const queued = { ...owner, phase: 'queued', pending: [{ messageId: 'owner', text: 'queued input' }] };
const nextOwner = { ...owner, activeMessageId: 'next', phase: 'queued' };
const failed = { ...idle, phase: 'failed', errorCode: 'operation_failed' };

it('rechecks late pre-Ack and pre-append frames without a customer stream ID', async () => {
  const system = { ...acknowledged, activeMessageId: '' };
  const current = { ...system, pending: [{ messageId: 'follow-up', text: 'more' }] };
  const beforeAck = deferred<State>();
  const beforeAppend = deferred<State>();
  observe(beforeAck.promise, beforeAppend.promise);
  const check = confirm(current);
  const read = vi.spyOn(chatClient, 'getConversation').mockResolvedValue(snapshot(2n, current));
  const { result } = mount();
  await waitFor(() => expect(result.current.history.data).toMatchObject(current));
  await act(async () => beforeAck.resolve({ ...system, headCommitIndex: 2n, canAppend: false }));
  await waitFor(() => expect(check).toHaveBeenCalledTimes(1));
  await act(async () => beforeAppend.resolve({ ...system, headCommitIndex: 2n }));
  await waitFor(() => expect(check).toHaveBeenCalledTimes(2));
  expect(client.getQueryData(result.current.queryKey)).toMatchObject(current);
  expect(read).toHaveBeenCalledTimes(1);
});

it.each(['before', 'after'])('keeps the stop queue when an old frame arrives %s the page', async (when) => {
  const page = deferred<GetConversationResponse>();
  const read = vi.spyOn(chatClient, 'getConversation').mockReturnValue(page.promise);
  const first = deferred<State>();
  const stream = observe(first.promise);
  const stopped = { ...cancelling, pending: [{ messageId: 'follow-up', text: 'additional input' }] };
  const check = confirm(stopped);
  const { result } = mount(() => ['written']);
  await waitFor(() => expect(stream).toHaveBeenCalledTimes(1));
  const deliver = () => act(async () => first.resolve({ ...acknowledged, headCommitIndex: 2n }));
  if (when === 'before') await deliver();
  page.resolve(snapshot(2n, stopped, { items: rows(2n), recordedMessageIds: ['written'] }));
  await waitFor(() => expect(result.current.history.isSuccess).toBe(true));
  if (when === 'after') await deliver();
  expect(client.getQueryData(result.current.queryKey)).toMatchObject({
    ...stopped,
    items: rows(2n),
    recordedMessageIds: ['written'],
  });
  expect(check).not.toHaveBeenCalled();
  expect(read).toHaveBeenCalledTimes(1);
});

it.each([
  { when: 'before Ack', page: acknowledged, frame: owner, current: acknowledged },
  { when: 'before admission', page: cancelling, frame: idle, current: cancelling },
  { when: 'after close but before release', page: acknowledged, frame: owner, current: owner },
  { when: 'before close', page: owner, frame: acknowledged, current: owner },
  { when: 'after release', page: cancelling, frame: idle, current: idle },
  { when: 'before release', page: idle, frame: cancelling, current: idle },
  { when: 'after a handoff', page: cancelling, frame: idle, current: { ...owner, activeMessageId: 'next' } },
  { when: 'before queueing', page: queued, frame: idle, current: queued },
  { when: 'a released queue', page: idle, frame: queued, current: idle },
  { when: 'an already completed turn', page: idle, frame: acknowledged, current: idle },
  { when: 'a previous owner', page: nextOwner, frame: queued, current: nextOwner },
  { when: 'a failed operation', page: queued, frame: failed, current: queued },
  { when: 'before failure', page: failed, frame: idle, current: failed },
  { when: 'an expired failure', page: idle, frame: failed, current: idle },
  { when: 'before failed release', page: failed, frame: cancelling, current: failed },
])('reconciles an observation from $when without reloading the same history', async ({ page, frame, current }) => {
  const first = deferred<State>();
  observe(first.promise);
  const check = confirm(current);
  const read = vi.spyOn(chatClient, 'getConversation').mockResolvedValue(snapshot(2n, page, { items: rows(2n) }));
  const { result } = mount();
  await waitFor(() => expect(result.current.history.data).toMatchObject(page));
  await act(async () => first.resolve({ headCommitIndex: 2n, ...frame }));
  expect(check.mock.calls.map(([request]) => request)).toEqual([{ conversationId: session.conversationId }]);
  expect(client.getQueryData(result.current.queryKey)).toMatchObject({
    pending: [],
    errorCode: '',
    ...current,
    items: rows(2n),
  });
  expect(read).toHaveBeenCalledTimes(1);
});

it.each([
  { page: acknowledged, frame: owner, current: acknowledged },
  { page: idle, frame: cancelling, current: cancelling },
  { page: cancelling, frame: idle, current: idle },
  { page: queued, frame: idle, current: queued },
  { page: idle, frame: acknowledged, current: idle },
])('keeps receipts when a delayed $page.phase page conflicts with the stream', async ({ page, frame, current }) => {
  const delayed = deferred<GetConversationResponse>();
  const read = vi.spyOn(chatClient, 'getConversation').mockReturnValue(delayed.promise);
  const check = confirm(current);
  const stream = observe({ ...frame, headCommitIndex: 2n });
  const { result } = mount(() => ['written']);
  await waitFor(() => expect(stream).toHaveBeenCalledTimes(1));
  await act(async () => delayed.resolve(snapshot(2n, page, { recordedMessageIds: ['written'] })));
  await waitFor(() =>
    expect(result.current.history.data).toMatchObject({ ...current, recordedMessageIds: ['written'] }),
  );
  expect(check).toHaveBeenCalledTimes(1);
  expect(read).toHaveBeenCalledTimes(1);
});

it.each([
  { when: 'release', start: acknowledged, frame: owner, sample: owner, page: idle },
  { when: 'failure', start: cancelling, frame: idle, sample: cancelling, page: failed },
  { when: 'handoff', start: idle, frame: queued, sample: queued, page: nextOwner },
  { when: 'a return to idle', start: idle, frame: queued, sample: queued, page: idle },
])('does not let a slow state check undo a receipt read after $when', async ({ start, frame, sample, page }) => {
  const update = deferred<State>();
  observe(update.promise);
  const slow = deferred<ReturnType<typeof confirmation>>();
  const fresh = deferred<ReturnType<typeof confirmation>>();
  const check = confirm(page).mockReturnValueOnce(slow.promise).mockReturnValueOnce(fresh.promise);
  const read = vi
    .spyOn(chatClient, 'getConversation')
    .mockResolvedValueOnce(snapshot(2n, start, { items: rows(2n) }))
    .mockResolvedValue(snapshot(2n, page, { unchanged: true, recordedMessageIds: ['written'] }));
  const { result } = mount(() => ['written']);
  await waitFor(() => expect(result.current.history.data).toMatchObject(start));
  await act(async () => update.resolve({ headCommitIndex: 2n, ...frame }));
  expect(check).toHaveBeenCalledTimes(1);
  const expected = { ...page, items: rows(2n), recordedMessageIds: ['written'] };
  expect((await result.current.reload()).data).toMatchObject(expected);
  await act(async () => slow.resolve(confirmation(sample)));
  expect(client.getQueryData(result.current.queryKey)).toMatchObject(expected);
  expect(check).toHaveBeenCalledTimes(2);
  await act(async () => fresh.resolve(confirmation(page)));
  expect(client.getQueryData(result.current.queryKey)).toMatchObject(expected);
  expect(check).toHaveBeenCalledTimes(2);
  expect(read).toHaveBeenCalledTimes(2);
});

async function overlappingChecks(frame: State) {
  const page = deferred<GetConversationResponse>();
  const read = vi
    .spyOn(chatClient, 'getConversation')
    .mockResolvedValueOnce(snapshot(2n, idle))
    .mockReturnValue(page.promise);
  const first = deferred<State>();
  const next = deferred<State>();
  observe(first.promise, next.promise);
  const slow = deferred<ReturnType<typeof confirmation>>();
  const fresh = deferred<ReturnType<typeof confirmation>>();
  const check = confirm(frame).mockReturnValueOnce(slow.promise).mockReturnValueOnce(fresh.promise);
  const { result } = mount(() => ['written']);
  await waitFor(() => expect(result.current.history.data).toMatchObject(idle));
  const refresh = result.current.reload();
  await act(async () => first.resolve({ headCommitIndex: 2n, ...idle }));
  await act(async () => page.resolve(snapshot(2n, queued, { unchanged: true, recordedMessageIds: ['written'] })));
  expect(check).toHaveBeenCalledTimes(1);
  await act(async () => next.resolve({ headCommitIndex: 2n, ...frame }));
  expect(check).toHaveBeenCalledTimes(1);
  return { slow, fresh, check, refresh, result, read };
}

it.each([
  { when: 'the owner changes', current: nextOwner },
  { when: 'the stream returns to idle', current: idle },
])('serializes page and stream checks when $when without losing the receipt', async ({ current }) => {
  const { slow, fresh, check, refresh, result, read } = await overlappingChecks(current);
  await act(async () => slow.resolve(confirmation(queued)));
  expect(check).toHaveBeenCalledTimes(2);
  await act(async () => fresh.resolve(confirmation(current)));
  await refresh;
  expect(client.getQueryData(result.current.queryKey)).toMatchObject({ ...current, recordedMessageIds: ['written'] });
  expect(check).toHaveBeenCalledTimes(2);
  expect(read).toHaveBeenCalledTimes(2);
});

it.each([400, 401, 426])('does not issue a trailing state check after a terminal %i', async (status) => {
  const { slow, check, refresh, result, read } = await overlappingChecks(nextOwner);
  const error = parseApiError({ status, retryable: true });
  await act(async () => slow.reject(error));
  expect((await refresh).error).toBe(error);
  expect(check).toHaveBeenCalledTimes(1);
  await waitFor(() => expect(result.current.observation.error).toBe(error));
  expect(read).toHaveBeenCalledTimes(2);
});

it('keeps an append observed while checking the initial page against Ack', async () => {
  const page = deferred<GetConversationResponse>();
  const read = vi.spyOn(chatClient, 'getConversation').mockReturnValue(page.promise);
  const append = deferred<State>();
  const current = { ...acknowledged, pending: [{ messageId: 'follow-up', text: 'additional input' }] };
  const stream = observe({ ...acknowledged, headCommitIndex: 2n }, append.promise);
  const slow = deferred<ReturnType<typeof confirmation>>();
  const check = confirm(current).mockReturnValueOnce(slow.promise);
  const { result } = mount(() => ['written']);
  await waitFor(() => expect(stream).toHaveBeenCalledTimes(1));
  await act(async () => page.resolve(snapshot(2n, owner, { items: rows(2n), recordedMessageIds: ['written'] })));
  expect(check).toHaveBeenCalledTimes(1);
  await act(async () => append.resolve({ ...current, headCommitIndex: 2n }));
  expect(check).toHaveBeenCalledTimes(1);
  await act(async () => slow.resolve(confirmation(acknowledged)));
  await waitFor(() => expect(result.current.history.isSuccess).toBe(true));
  expect(result.current.history.data).toMatchObject({ ...current, items: rows(2n), recordedMessageIds: ['written'] });
  expect(check).toHaveBeenCalledTimes(2);
  expect(read).toHaveBeenCalledTimes(1);
});

it('keeps an older prefix without invalidating a pending state check', async () => {
  const read = vi
    .spyOn(chatClient, 'getConversation')
    .mockResolvedValueOnce(snapshot(2n, idle, { items: rows(2n), nextBefore: { commitIndex: 2n } }))
    .mockResolvedValue(snapshot(2n, idle, { items: rows(1n) }));
  const update = deferred<State>();
  observe(update.promise);
  const slow = deferred<ReturnType<typeof confirmation>>();
  const check = confirm(queued).mockReturnValueOnce(slow.promise);
  const { result } = mount();
  await waitFor(() => expect(result.current.onOlder).toBeDefined());
  await act(async () => update.resolve({ headCommitIndex: 2n, ...queued }));
  expect(check).toHaveBeenCalledTimes(1);
  await act(async () => result.current.onOlder?.());
  expect(read.mock.calls[1][0].before).toMatchObject({ commitIndex: 2n });
  await act(async () => slow.resolve(confirmation(queued)));
  expect(client.getQueryData(result.current.queryKey)).toMatchObject({ ...queued, items: rows(1n, 2n) });
  expect(check).toHaveBeenCalledTimes(1);
  expect(read).toHaveBeenCalledTimes(2);
});

it('retires an in-flight state check with its conversation', async () => {
  const read = vi
    .spyOn(chatClient, 'getConversation')
    .mockResolvedValueOnce(snapshot(2n, idle))
    .mockResolvedValue(snapshot(2n, { ...nextOwner, conversationId: 'selected' }));
  const update = deferred<State>();
  observe(update.promise);
  const slow = deferred<ReturnType<typeof confirmation>>();
  const check = confirm(queued).mockReturnValueOnce(slow.promise);
  const { result, rerender } = mount();
  await waitFor(() => expect(result.current.history.data).toMatchObject(idle));
  await act(async () => update.resolve({ headCommitIndex: 2n, ...queued }));
  expect(check).toHaveBeenCalledTimes(1);
  observe();
  rerender({ ...session, conversationId: 'selected' });
  await waitFor(() => expect(result.current.history.data).toMatchObject(nextOwner));
  expect(check.mock.calls[0][1]?.signal?.aborted).toBe(true);
  await act(async () => slow.resolve(confirmation(queued)));
  expect(client.getQueryData(result.current.queryKey)).toMatchObject(nextOwner);
  expect(check).toHaveBeenCalledTimes(1);
  expect(read).toHaveBeenCalledTimes(2);
});

it('preserves a same-head cancellation during readback and waits for a trailing receipt check', async () => {
  const pending = deferred<GetConversationResponse>();
  const confirmed = deferred<GetConversationResponse>();
  const running = { turnOpen: true, activeMessageId: 'owner', canAppend: true };
  const read = vi
    .spyOn(chatClient, 'getConversation')
    .mockResolvedValueOnce(snapshot(2n, running))
    .mockReturnValueOnce(pending.promise)
    .mockReturnValue(confirmed.promise);
  const cancel = deferred<State>();
  observe(cancel.promise);
  const ids = ['first'];
  const { result } = mount(() => [...ids]);
  await waitFor(() => expect(result.current.history.data?.canAppend).toBe(true));
  const initial = result.current.reload();
  ids[0] = 'sent';
  const settled = result.current.reload();
  void result.current.reload();
  await act(async () => cancel.resolve({ ...running, headCommitIndex: 2n, phase: 'cancelling', canAppend: false }));
  await waitFor(() => expect(result.current.history.data?.canAppend).toBe(false));
  expect(read.mock.calls[1][0].checkMessageIds).toEqual(['first']);
  pending.resolve(snapshot(2n, running, { unchanged: true, recordedMessageIds: ['first'] }));
  expect((await initial).data).toMatchObject({ phase: 'cancelling', recordedMessageIds: ['first'] });
  await waitFor(() => expect(read).toHaveBeenCalledTimes(3));
  expect(read.mock.calls[2][0].checkMessageIds).toEqual(['sent']);
  confirmed.resolve(
    snapshot(2n, { turnClock: 2n, errorCode: 'operation_failed' }, { unchanged: true, recordedMessageIds: ['sent'] }),
  );
  expect((await settled).data).toMatchObject({ turnClock: 2n, recordedMessageIds: ['first', 'sent'] });
  await waitFor(() => expect(result.current.errorCode).toBe('operation_failed'));
  expect(read).toHaveBeenCalledTimes(3);
});

it.each([1n, 2n])('retains the observed turn %s and a late receipt while the next window loads', async (turnClock) => {
  const late = deferred<GetConversationResponse>();
  const next = deferred<GetConversationResponse>();
  const open = { turnOpen: true, canAppend: true, activeMessageId: 'owner' };
  const read = vi
    .spyOn(chatClient, 'getConversation')
    .mockResolvedValueOnce(snapshot(4n, open))
    .mockReturnValueOnce(late.promise)
    .mockReturnValue(next.promise);
  const cancel = deferred<State>();
  const advance = deferred<State>();
  observe(cancel.promise, advance.promise);
  const { result } = mount(() => ['recorded']);
  await waitFor(() => expect(result.current.history.data?.canAppend).toBe(true));
  const reading = result.current.reload();
  await act(async () =>
    cancel.resolve({ ...open, headCommitIndex: 4n, turnClock, phase: 'cancelling', canAppend: false }),
  );
  await waitFor(() => expect(result.current.history.data?.phase).toBe('cancelling'));
  await act(async () => advance.resolve({ headCommitIndex: 5n, turnClock }));
  late.resolve(snapshot(4n, open, { unchanged: true, recordedMessageIds: ['recorded'] }));
  expect((await reading).data).toMatchObject({
    turnClock,
    phase: 'cancelling',
    canAppend: false,
    recordedMessageIds: ['recorded'],
  });
  await waitFor(() => expect(read).toHaveBeenCalledTimes(3));
  await act(async () => next.resolve(snapshot(5n, { turnClock }, { recordedMessageIds: ['recorded'] })));
  await waitFor(() => expect(result.current.history.data?.headCommitIndex).toBe(5n));
});

it.each([
  { unchanged: true, first: 'older' },
  { unchanged: false, first: 'older' },
  { unchanged: true, first: 'refresh' },
  { unchanged: false, first: 'refresh' },
])(
  'keeps the prefix and latest state when $first finishes first and unchanged is $unchanged',
  async ({ unchanged, first }) => {
    const refresh = deferred<GetConversationResponse>();
    const older = deferred<GetConversationResponse>();
    const read = vi
      .spyOn(chatClient, 'getConversation')
      .mockResolvedValueOnce(snapshot(5n, {}, { items: rows(4n, 5n), nextBefore: { commitIndex: 4n } }))
      .mockReturnValueOnce(refresh.promise)
      .mockReturnValueOnce(older.promise);
    observe();
    const { result } = mount(() => ['saved']);
    await waitFor(() => expect(result.current.onOlder).toBeDefined());
    const current = result.current.reload();
    const loading = result.current.onOlder?.();
    const finishOlder = async () => {
      older.resolve(snapshot(5n, {}, { items: rows(2n, 3n), nextBefore: { commitIndex: 2n } }));
      await loading;
    };
    if (first === 'older') await act(finishOlder);
    expect(read.mock.calls[2][0]).toMatchObject({ before: { commitIndex: 4n }, expectedRevertClock: 0n });
    refresh.resolve(
      snapshot(
        unchanged ? 5n : 6n,
        { turnClock: 2n },
        {
          ...(unchanged ? { unchanged } : { items: rows(5n, 6n), nextBefore: { commitIndex: 5n } }),
          recordedMessageIds: ['saved'],
        },
      ),
    );
    const { data } = await current;
    expect(data).toMatchObject({
      nextBefore: { commitIndex: first === 'older' ? 2n : 4n },
      turnClock: 2n,
      recordedMessageIds: ['saved'],
    });
    if (first === 'refresh') await act(finishOlder);
    await waitFor(() =>
      expect(result.current.history.data).toMatchObject({
        items: unchanged ? rows(2n, 3n, 4n, 5n) : rows(2n, 3n, 4n, 5n, 6n),
        nextBefore: { commitIndex: 2n },
        turnClock: 2n,
        recordedMessageIds: ['saved'],
      }),
    );
    expect(read).toHaveBeenCalledTimes(3);
  },
);

it('retires a pending page, observation and trailing read when switching conversations', async () => {
  const late = deferred<GetConversationResponse>();
  const window = { items: rows(4n, 5n), nextBefore: { commitIndex: 4n } };
  const read = vi
    .spyOn(chatClient, 'getConversation')
    .mockResolvedValueOnce(snapshot(5n, {}, window))
    .mockReturnValueOnce(late.promise)
    .mockReturnValueOnce(late.promise)
    .mockResolvedValue(snapshot(5n, { conversationId: 'selected', phase: 'selected' }, window));
  const stream = observe();
  const { result, rerender } = mount();
  await waitFor(() => expect(result.current.onOlder).toBeDefined());
  const older = result.current.onOlder?.();
  const reload = result.current.reload;
  const active = reload();
  const pending = reload();
  expect(read).toHaveBeenCalledTimes(3);
  rerender({ ...session, conversationId: 'selected' });
  await waitFor(() => expect(result.current.history.data?.phase).toBe('selected'));
  expect(stream.mock.calls[0][1]?.signal?.aborted).toBe(true);
  expect(read.mock.calls[1][1]?.signal?.aborted).toBe(true);
  expect(read.mock.calls[2][1]?.signal?.aborted).toBe(true);
  await act(async () => {
    late.resolve(snapshot(5n, { turnClock: 3n }, { items: rows(2n, 3n), recordedMessageIds: ['late'] }));
    await Promise.all([older, active, pending, reload()]);
  });
  expect(read).toHaveBeenCalledTimes(4);
  expect(result.current.history.data).toMatchObject({
    ...window,
    turnClock: 1n,
    phase: 'selected',
    recordedMessageIds: [],
  });
});

it('revokes the old page as soon as a new revision is observed', async () => {
  const older = deferred<GetConversationResponse>();
  const oldHead = deferred<GetConversationResponse>();
  const replacement = deferred<GetConversationResponse>();
  const read = vi
    .spyOn(chatClient, 'getConversation')
    .mockResolvedValueOnce(
      snapshot(5n, {}, { items: rows(4n, 5n), nextBefore: { commitIndex: 4n }, recordedMessageIds: ['old'] }),
    )
    .mockReturnValueOnce(older.promise)
    .mockReturnValueOnce(oldHead.promise)
    .mockReturnValue(replacement.promise);
  const revised = deferred<State>();
  observe(revised.promise);
  const { result } = mount(() => ['old']);
  await waitFor(() => expect(result.current.onOlder).toBeDefined());
  const loading = result.current.onOlder?.();
  const active = result.current.reload();
  await act(async () => revised.resolve({ revertClock: 1n, headCommitIndex: 2n }));
  await waitFor(() => expect(read).toHaveBeenCalledTimes(4));
  expect(read.mock.calls[1][1]?.signal?.aborted).toBe(true);
  expect(read.mock.calls[2][1]?.signal?.aborted).toBe(true);
  expect(read.mock.calls[3][0].expectedRevertClock).toBeUndefined();
  expect(read.mock.calls[3][0].knownHeadCommitIndex).toBeUndefined();
  await act(async () => {
    older.resolve(snapshot(5n, {}, { items: rows(2n, 3n) }));
    oldHead.resolve(snapshot(6n, {}, { items: rows(6n) }));
    await loading;
  });
  expect(result.current.history.data?.items.map((item) => item.pos?.commitIndex)).toEqual([4n, 5n]);
  await act(async () => {
    replacement.resolve(snapshot(2n, { revertClock: 1n }, { items: rows(2n) }));
    await active;
  });
  await waitFor(() => expect(result.current.history.data?.revertClock).toBe(1n));
  expect(result.current.history.data).toMatchObject({ items: rows(2n), recordedMessageIds: [] });
  expect(result.current.onOlder).toBeUndefined();
});

const parked = { turnClock: 1n, turnOpen: false, stage: 'await_pending', outcome: ChatOutcome.UNSPECIFIED };
const continuation = { turnClock: 2n, turnOpen: true, stage: 'tool_completed', phase: 'running' };
const cancellingTurn = { ...continuation, phase: 'cancelling' };
const completed = { turnClock: 2n, turnOpen: false, stage: 'completed_success', outcome: ChatOutcome.SUCCESS };

it.each([
  { from: parked, observed: continuation, head: 4n, phase: 'running' },
  { from: continuation, observed: cancellingTurn, head: 3n, phase: 'cancelling' },
  { from: cancellingTurn, observed: continuation, head: 4n, phase: 'cancelling' },
  { from: cancellingTurn, observed: { ...continuation, turnClock: 3n }, head: 4n, phase: 'running' },
  { from: cancellingTurn, observed: completed, head: 4n, phase: '' },
])('wait projection: head $head, turn $observed.turnClock, phase "$phase"', async ({ from, observed, head, phase }) => {
  const read = vi.spyOn(chatClient, 'getConversation').mockResolvedValue(snapshot(3n, from, { items: rows(1n, 3n) }));
  const update = deferred<State>();
  observe(update.promise);
  const { result } = mount();
  await waitFor(() => expect(result.current.history.data).toMatchObject(from));

  const items = head === 3n ? rows(1n, 3n) : rows(1n, 3n, head);
  read.mockResolvedValue(snapshot(head, observed, { items }));
  await act(async () => update.resolve({ ...observed, headCommitIndex: head }));
  await waitFor(() =>
    expect(result.current.history.data).toMatchObject({
      ...observed,
      headCommitIndex: head,
      phase,
      activeMessageId: '',
      items,
    }),
  );
});

it.each([true, false])('wait projection: same-clock directory freshness (waiting=%s)', async (waiting) => {
  const key = chatConversationsKey(session);
  const other = chatConversationsKey({ ...session, userId: 'other' });
  const item = create(ConversationSummarySchema, { conversationId: session.conversationId, turnClock: 1n, waiting });
  client.setQueryData(other, { pages: [], pageParams: [] });
  client.setQueryData(key, { pages: [{ items: [item] }], pageParams: [''] });
  vi.spyOn(chatClient, 'getConversation').mockResolvedValue(snapshot(3n, parked));
  const finish = deferred<State>();
  observe(finish.promise);
  const { result } = mount(undefined, item);
  await waitFor(() => expect(result.current.history.data).toMatchObject(parked));
  expect(client.getQueryState(key)?.isInvalidated).toBe(!waiting);

  client.setQueryData(key, { pages: [{ items: [{ ...item, waiting: true }] }], pageParams: [''] });
  await act(async () => finish.resolve({ ...completed, turnClock: 1n, headCommitIndex: 3n }));
  await waitFor(() => expect(client.getQueryState(key)?.isInvalidated).toBe(true));
  expect(client.getQueryState(other)?.isInvalidated).toBe(false);
});

function clockConflict() {
  return parseApiError({ status: 409, code: 'agentcore.clock_conflict', kind: 'conflict' });
}

it('requests open work only on latest window reads and excludes older and recursive pages', async () => {
  const read = vi
    .spyOn(chatClient, 'getConversation')
    .mockResolvedValueOnce(snapshot(5n, {}, { items: [], nextBefore: { commitIndex: 5n } }))
    .mockResolvedValueOnce(snapshot(5n, {}, { items: rows(4n), nextBefore: { commitIndex: 4n } }))
    .mockRejectedValueOnce(clockConflict())
    .mockResolvedValueOnce(snapshot(5n, { revertClock: 1n }, { items: rows(5n), nextBefore: { commitIndex: 4n } }))
    .mockResolvedValueOnce(snapshot(5n, { revertClock: 1n }, { items: [], nextBefore: { commitIndex: 3n } }))
    .mockResolvedValueOnce(snapshot(5n, { revertClock: 1n }, { items: rows(2n) }));
  observe();
  const { result } = mount();
  await waitFor(() => expect(result.current.onOlder).toBeDefined());
  expect(read.mock.calls[0][0].includeOpenWork).toBe(true);
  expect(read.mock.calls[1][0]).toMatchObject({ before: { commitIndex: 5n }, expectedRevertClock: 0n });
  expect(read.mock.calls[1][0].includeOpenWork).toBeUndefined();
  await act(async () => {
    await result.current.reload();
  });
  expect(read.mock.calls[2][0]).toMatchObject({ expectedRevertClock: 0n, includeOpenWork: true });
  expect(read.mock.calls[3][0].expectedRevertClock).toBeUndefined();
  expect(read.mock.calls[3][0].includeOpenWork).toBe(true);
  expect(result.current.revisionFloor).toBe(1n);
  await act(async () => {
    await result.current.onOlder?.();
  });
  expect(read.mock.calls[4][0]).toMatchObject({ before: { commitIndex: 4n }, expectedRevertClock: 1n });
  expect(read.mock.calls[4][0].includeOpenWork).toBeUndefined();
  expect(read.mock.calls[5][0]).toMatchObject({ before: { commitIndex: 3n }, expectedRevertClock: 1n });
  expect(read.mock.calls[5][0].includeOpenWork).toBeUndefined();
});

it('replaces an invalidated window even if a newer refresh completed before the old page failed', async () => {
  const older = deferred<GetConversationResponse>();
  const initial = snapshot(5n, { revertClock: 0n }, { items: rows(5n), nextBefore: { commitIndex: 4n } });
  const read = vi
    .spyOn(chatClient, 'getConversation')
    .mockResolvedValueOnce(initial)
    .mockReturnValueOnce(older.promise)
    .mockResolvedValueOnce(initial)
    .mockResolvedValueOnce(snapshot(3n, { revertClock: 1n }, { items: rows(3n) }));
  observe();
  const { result } = mount();
  await waitFor(() => expect(result.current.onOlder).toBeDefined());
  const paging = result.current.onOlder?.();
  await waitFor(() => expect(read).toHaveBeenCalledTimes(2));
  await act(async () => {
    await result.current.reload();
  });
  await act(async () => {
    older.reject(clockConflict());
    await paging;
  });
  await waitFor(() => expect(result.current.history.data?.revertClock).toBe(1n));
  expect(read).toHaveBeenCalledTimes(4);
  expect(read.mock.calls[3][0].expectedRevertClock).toBeUndefined();
});

it('publishes a higher revision floor immediately when observation arrives before initial history', async () => {
  const initial = deferred<GetConversationResponse>();
  const replacement = deferred<GetConversationResponse>();
  const read = vi
    .spyOn(chatClient, 'getConversation')
    .mockReturnValueOnce(initial.promise)
    .mockReturnValue(replacement.promise);
  const first = deferred<State>();
  observe(first.promise);
  const { result } = mount();
  await act(async () => first.resolve({ revertClock: 2n, headCommitIndex: 1n }));
  await waitFor(() => expect(result.current.revisionFloor).toBe(2n));
  await act(async () => initial.resolve(snapshot(1n, { revertClock: 0n })));
  await waitFor(() => expect(read).toHaveBeenCalledTimes(2));
  expect(result.current.history.isError).toBe(false);
  expect(result.current.revisionFloor).toBe(2n);
  expect(result.current.history.data).toBeUndefined();
  expect(result.current.accessLost).toBe(false);
  expect(read.mock.calls[1][0].expectedRevertClock).toBeUndefined();
  expect(read.mock.calls[1][0].includeOpenWork).toBe(true);
  await act(async () => {
    replacement.resolve(snapshot(1n, { revertClock: 2n }));
  });
  await waitFor(() => expect(result.current.history.data?.revertClock).toBe(2n));
});

it('publishes a higher revision floor immediately on an observed state check before reload completes', async () => {
  const nextPage = deferred<GetConversationResponse>();
  const read = vi
    .spyOn(chatClient, 'getConversation')
    .mockResolvedValueOnce(snapshot(2n, { revertClock: 2n }, { items: rows(2n) }))
    .mockReturnValue(nextPage.promise);
  const frame = deferred<State>();
  observe(frame.promise);
  const check = confirm({ revertClock: 4n, headCommitIndex: 2n });
  const { result } = mount();
  await waitFor(() => expect(result.current.history.data?.revertClock).toBe(2n));
  expect(result.current.revisionFloor).toBeUndefined();
  await act(async () => frame.resolve({ revertClock: 2n, headCommitIndex: 2n, ...acknowledged }));
  await waitFor(() => expect(result.current.revisionFloor).toBe(4n));
  expect(check).toHaveBeenCalledTimes(1);
  expect(read.mock.calls[1][0].expectedRevertClock).toBeUndefined();
  expect(read.mock.calls[1][0].includeOpenWork).toBe(true);
  await act(async () => nextPage.resolve(snapshot(2n, { revertClock: 4n })));
  await waitFor(() => expect(result.current.history.data?.revertClock).toBe(4n));
  expect(result.current.revisionFloor).toBe(4n);
});

it('raises the revision floor immediately on a window check returning a higher revertClock', async () => {
  const page = deferred<GetConversationResponse>();
  const next = deferred<GetConversationResponse>();
  const read = vi.spyOn(chatClient, 'getConversation').mockReturnValueOnce(page.promise).mockReturnValue(next.promise);
  const frame = deferred<State>();
  const stream = observe(frame.promise);
  const check = confirm({ revertClock: 3n, headCommitIndex: 2n });
  const { result } = mount();
  await waitFor(() => expect(stream).toHaveBeenCalledTimes(1));
  await act(async () => frame.resolve({ revertClock: 1n, headCommitIndex: 2n, ...acknowledged }));
  await act(async () => page.resolve(snapshot(2n, { revertClock: 1n, ...owner })));
  await waitFor(() => expect(result.current.revisionFloor).toBe(3n));
  expect(check).toHaveBeenCalledTimes(1);
  expect(read).toHaveBeenCalledTimes(2);
  expect(read.mock.calls[1][0].expectedRevertClock).toBeUndefined();
  expect(read.mock.calls[1][0].includeOpenWork).toBe(true);
  await act(async () => next.resolve(snapshot(2n, { revertClock: 3n })));
  await waitFor(() => expect(result.current.history.data?.revertClock).toBe(3n));
  expect(result.current.revisionFloor).toBe(3n);
});

it('raises revision floor on history, older, and recursive clock conflicts without downgrading from a newer revision', async () => {
  const older = deferred<GetConversationResponse>();
  const emptyPage = deferred<GetConversationResponse>();
  const fallback = deferred<GetConversationResponse>();
  const read = vi
    .spyOn(chatClient, 'getConversation')
    .mockResolvedValueOnce(snapshot(5n, { revertClock: 1n }, { items: rows(5n), nextBefore: { commitIndex: 4n } }))
    .mockReturnValueOnce(older.promise)
    .mockReturnValueOnce(emptyPage.promise)
    .mockRejectedValueOnce(clockConflict())
    .mockReturnValueOnce(fallback.promise);
  const revised = deferred<State>();
  observe(revised.promise);
  const { result } = mount();
  await waitFor(() => expect(result.current.onOlder).toBeDefined());

  // Newer revision arrives first; a late conflict from rev 1 must not lower floor 4 or trigger another read.
  const loadingOlder = result.current.onOlder?.();
  await act(async () => revised.resolve({ revertClock: 4n, headCommitIndex: 2n }));
  await waitFor(() => expect(result.current.revisionFloor).toBe(4n));
  await waitFor(() => expect(read).toHaveBeenCalledTimes(3));
  expect(read.mock.calls[1][1]?.signal?.aborted).toBe(true);
  await act(async () => {
    older.reject(clockConflict());
    await loadingOlder;
  });
  expect(result.current.revisionFloor).toBe(4n);
  act(() => result.current.onWorkConflict(1n));
  expect(result.current.revisionFloor).toBe(4n);
  expect(read).toHaveBeenCalledTimes(3);

  // Recursive empty-page conflict at rev 1 on the changed-revision read keeps floor at 4 and fails cleanly.
  await act(async () =>
    emptyPage.resolve(snapshot(5n, { revertClock: 1n }, { items: [], nextBefore: { commitIndex: 3n } })),
  );
  await waitFor(() => expect(read).toHaveBeenCalledTimes(4));
  expect(read.mock.calls[3][0]).toMatchObject({ expectedRevertClock: 1n, before: { commitIndex: 3n } });
  await waitFor(() => expect(result.current.history.isError).toBe(true));
  expect(result.current.revisionFloor).toBe(4n);

  // Manual retry omits expectedRevertClock and recovers cleanly at rev 4.
  await act(async () => {
    const retrying = result.current.reload();
    fallback.resolve(snapshot(2n, { revertClock: 4n }, { items: rows(2n) }));
    await retrying;
  });
  await waitFor(() => expect(result.current.history.data?.revertClock).toBe(4n));
  expect(read.mock.calls[4][0].expectedRevertClock).toBeUndefined();
  expect(read.mock.calls[4][0].includeOpenWork).toBe(true);
  expect(result.current.revisionFloor).toBe(4n);
});

it('raises floor to conflict revision plus one when a conditional history recursive page hits clock_conflict', async () => {
  const fallback = deferred<GetConversationResponse>();
  const read = vi
    .spyOn(chatClient, 'getConversation')
    .mockResolvedValueOnce(snapshot(5n, { revertClock: 1n }, { items: rows(5n) }))
    .mockResolvedValueOnce(snapshot(5n, { revertClock: 1n }, { items: [], nextBefore: { commitIndex: 3n } }))
    .mockRejectedValueOnce(clockConflict())
    .mockReturnValueOnce(fallback.promise);
  observe();
  const { result } = mount();
  await waitFor(() => expect(result.current.history.data?.revertClock).toBe(1n));

  const refreshing = result.current.reload();
  await waitFor(() => expect(result.current.revisionFloor).toBe(2n));
  expect(read.mock.calls[2][0]).toMatchObject({ expectedRevertClock: 1n, before: { commitIndex: 3n } });
  expect(read.mock.calls[2][0].includeOpenWork).toBeUndefined();
  expect(read.mock.calls[3][0].expectedRevertClock).toBeUndefined();
  expect(read.mock.calls[3][0].includeOpenWork).toBe(true);

  await act(async () => {
    fallback.resolve(snapshot(2n, { revertClock: 2n }, { items: rows(2n) }));
    await refreshing;
  });
  await waitFor(() => expect(result.current.history.data?.revertClock).toBe(2n));
  expect(result.current.revisionFloor).toBe(2n);
});

it('raises floor on recursive older clock conflict, rejects lagging history responses, and keeps floor on fallback failure', async () => {
  const read = vi
    .spyOn(chatClient, 'getConversation')
    .mockResolvedValueOnce(snapshot(5n, { revertClock: 1n }, { items: rows(5n), nextBefore: { commitIndex: 4n } }))
    .mockResolvedValueOnce(snapshot(5n, { revertClock: 1n }, { items: [], nextBefore: { commitIndex: 3n } }))
    .mockRejectedValueOnce(clockConflict())
    .mockResolvedValueOnce(snapshot(5n, { revertClock: 1n }, { items: rows(5n) }))
    .mockResolvedValueOnce(snapshot(2n, { revertClock: 2n }, { items: rows(2n) }));
  observe();
  const { result } = mount();
  await waitFor(() => expect(result.current.onOlder).toBeDefined());

  await act(async () => {
    await result.current.onOlder?.();
  });
  await waitFor(() => expect(result.current.history.isError).toBe(true));
  expect(result.current.revisionFloor).toBe(2n);
  expect(result.current.history.data?.revertClock).toBe(1n);
  expect(read.mock.calls[3][0].expectedRevertClock).toBeUndefined();
  expect(read.mock.calls[3][0].includeOpenWork).toBe(true);

  await act(async () => {
    await result.current.reload();
  });
  await waitFor(() => expect(result.current.history.data?.revertClock).toBe(2n));
  expect(result.current.revisionFloor).toBe(2n);
  expect(read).toHaveBeenCalledTimes(5);
});

it('coalesces onWorkConflict with reload, ignores stale observations, and keeps floor without looping on failure', async () => {
  const older = deferred<GetConversationResponse>();
  const staleHead = deferred<GetConversationResponse>();
  const reread = deferred<GetConversationResponse>();
  const read = vi
    .spyOn(chatClient, 'getConversation')
    .mockResolvedValueOnce(snapshot(5n, { revertClock: 0n }, { items: rows(5n), nextBefore: { commitIndex: 4n } }))
    .mockReturnValueOnce(older.promise)
    .mockReturnValueOnce(staleHead.promise)
    .mockReturnValueOnce(reread.promise)
    .mockRejectedValueOnce(parseApiError({ status: 400 }));
  const staleFrame = deferred<State>();
  observe(staleFrame.promise);
  const { result } = mount();
  await waitFor(() => expect(result.current.onOlder).toBeDefined());

  const loadingOlder = result.current.onOlder?.();
  const activeReload = result.current.reload();
  act(() => result.current.onWorkConflict(0n));
  expect(result.current.revisionFloor).toBe(1n);
  await waitFor(() => expect(read).toHaveBeenCalledTimes(4));
  expect(read.mock.calls[1][1]?.signal?.aborted).toBe(true);
  expect(read.mock.calls[2][1]?.signal?.aborted).toBe(true);
  expect(read.mock.calls[3][0].expectedRevertClock).toBeUndefined();
  expect(read.mock.calls[3][0].knownHeadCommitIndex).toBeUndefined();
  expect(read.mock.calls[3][0].includeOpenWork).toBe(true);

  // Overlapping reload and duplicate conflict coalesce into the active full-window read.
  const joinedReload = result.current.reload();
  act(() => result.current.onWorkConflict(0n));
  expect(read).toHaveBeenCalledTimes(4);

  // A stale observation from revision 0 (even at a higher head) is ignored.
  await act(async () => staleFrame.resolve({ revertClock: 0n, headCommitIndex: 99n }));
  expect(result.current.history.data?.headCommitIndex).toBe(5n);
  expect(read).toHaveBeenCalledTimes(4);

  // Reread failure keeps revisionFloor at 1n and repeated conflicts do not loop.
  await act(async () => {
    older.resolve(snapshot(5n, { revertClock: 0n }, { items: rows(3n) }));
    staleHead.resolve(snapshot(6n, { revertClock: 0n }, { items: rows(6n) }));
    reread.reject(parseApiError({ status: 400 }));
    await Promise.all([loadingOlder, activeReload, joinedReload]);
  });
  await waitFor(() => expect(result.current.history.isError).toBe(true));
  expect(result.current.revisionFloor).toBe(1n);
  act(() => result.current.onWorkConflict(0n));
  expect(read).toHaveBeenCalledTimes(4);

  // Manual retry after failure still omits expectedRevertClock and keeps floor 1n.
  await act(async () => {
    await result.current.reload();
  });
  expect(read).toHaveBeenCalledTimes(5);
  expect(read.mock.calls[4][0].expectedRevertClock).toBeUndefined();
  expect(read.mock.calls[4][0].includeOpenWork).toBe(true);
  expect(result.current.revisionFloor).toBe(1n);
});

it.each([
  { status: 401, expected: true },
  { status: 403, expected: true },
  { status: 404, expected: true },
  { status: 400, expected: false },
  { status: 426, expected: false },
  { status: 501, expected: false },
])('maps history status $status to accessLost=$expected', async ({ status, expected }) => {
  vi.spyOn(chatClient, 'getConversation').mockRejectedValue(parseApiError({ status }));
  observe();
  const { result } = mount();
  await waitFor(() => expect(result.current.history.isError).toBe(true));
  expect(result.current.accessLost).toBe(expected);
});

it('keeps accessLost false for a provisional missing head and flips true once listed confirms 404', async () => {
  const notFound = parseApiError({ status: 404, code: 'agentcore.session_not_found', kind: 'not_found' });
  vi.spyOn(chatClient, 'getConversation').mockRejectedValue(notFound);
  observe();
  const { result, rerender } = renderHook((current: ChatSession) => useChatHistory(current, { current: null }), {
    initialProps: { ...session, listed: false },
    wrapper: ({ children }) => <QueryClientProvider client={client}>{children}</QueryClientProvider>,
  });
  await waitFor(() => expect(result.current.missing).toBe(true));
  expect(result.current.history.data).toBeNull();
  expect(result.current.accessLost).toBe(false);

  rerender({ ...session, listed: true });
  await waitFor(() => expect(result.current.history.isError).toBe(true));
  expect(result.current.accessLost).toBe(true);
});

it.each([401, 403, 404])(
  'reports accessLost when observation fails with %i and blocks conflict refetch',
  async (status) => {
    const read = vi.spyOn(chatClient, 'getConversation').mockResolvedValue(snapshot(2n, { revertClock: 0n }));
    observe().mockImplementation(() => {
      throw parseApiError({ status });
    });
    const { result } = mount();
    await waitFor(() => expect(result.current.accessLost).toBe(true));
    act(() => result.current.onWorkConflict(0n));
    expect(result.current.revisionFloor).toBe(1n);
    expect(read).toHaveBeenCalledTimes(1);
  },
);

it('isolates revisionFloor, accessLost, and late conflict callbacks across conversation switches', async () => {
  const lateA = deferred<GetConversationResponse>();
  const read = vi
    .spyOn(chatClient, 'getConversation')
    .mockResolvedValueOnce(snapshot(3n, { revertClock: 0n }, { items: rows(3n) }))
    .mockReturnValueOnce(lateA.promise)
    .mockResolvedValue(snapshot(1n, { conversationId: 'selected', revertClock: 0n }, { items: rows(1n) }));
  const frameA = deferred<State>();
  observe(frameA.promise);
  const { result, rerender } = mount();
  await waitFor(() => expect(result.current.history.data?.headCommitIndex).toBe(3n));
  const staleWorkConflict = result.current.onWorkConflict;

  // Raise floor on A and enter a 403 state while keeping A's old callback reference.
  await act(async () => frameA.resolve({ revertClock: 2n, headCommitIndex: 1n }));
  await waitFor(() => expect(result.current.revisionFloor).toBe(2n));
  await act(async () => {
    lateA.reject(parseApiError({ status: 403 }));
  });
  await waitFor(() => expect(result.current.accessLost).toBe(true));

  observe();
  rerender({ ...session, conversationId: 'selected' });
  expect(result.current.revisionFloor).toBeUndefined();
  expect(result.current.accessLost).toBe(false);
  await waitFor(() => expect(result.current.history.data?.headCommitIndex).toBe(1n));

  act(() => staleWorkConflict(5n));
  expect(result.current.revisionFloor).toBeUndefined();
  expect(result.current.accessLost).toBe(false);
  expect(read).toHaveBeenCalledTimes(3);
});
