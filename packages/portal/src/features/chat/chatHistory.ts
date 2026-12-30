import {
  AgentChatService,
  AgentStreamService,
  ChatOutcome,
  apiRetryDelay,
  createClient,
  parseApiError,
  shouldRetryApiError,
  withPassiveSessionActivity,
  type ChatPosition,
  type ConversationState,
  type GetConversationRequest,
  type GetConversationResponse,
  type ListConversationsResponse,
  type ObservedSettings,
} from '@memoh/api-sdk';
import {
  onlineManager,
  useQuery,
  useQueryClient,
  type InfiniteData,
  type QueryClient,
  type QueryKey,
  type QueryObserverResult,
} from '@tanstack/react-query';
import { useEffect, useEffectEvent, useLayoutEffect, useMemo, useRef, useState, type RefObject } from 'react';
import { observationClient } from '#shared/api/clients';
import { isTenantAccessRevokedError, isUnauthenticatedError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { portalTransport, TENANT_ID_HEADER } from '#shared/api/transport';
import { getActiveTenantId, getActiveTenantUserId } from '#shared/session/tenantStore';

export interface ChatSession {
  tenantId: string;
  userId: string;
  conversationId: string;
  resume: boolean;
  listed?: boolean;
}

export type DirectoryItem = ListConversationsResponse['items'][number];
type Principal = Pick<ChatSession, 'tenantId' | 'userId'>;

export const chatClient = createClient(AgentChatService, portalTransport);
export const chatStreamClient = createClient(AgentStreamService, portalTransport);
export const directoryRefreshInterval = 15_000;
export const firstSendWindow = 3 * directoryRefreshInterval;

export function chatConversationsKey({ tenantId, userId }: Principal, includeArchived = false) {
  const base = [...portalQueryKeys.currentTenant(tenantId), 'chatConversations', userId] as const;
  return includeArchived ? ([...base, 'archived'] as const) : base;
}

export function chatSubagentsPrefix({ tenantId, userId }: Principal) {
  return [...portalQueryKeys.currentTenant(tenantId), 'chatSubagents', userId] as const;
}

export function chatSubagentsKey(
  { tenantId, userId }: Principal,
  parentConversationId: string,
  includeArchived = false,
) {
  const base = [...chatSubagentsPrefix({ tenantId, userId }), parentConversationId] as const;
  return includeArchived ? ([...base, 'archived'] as const) : base;
}

// Only a synchronous start identifies a background fetch. Pages and retries
// share its signal; a paused start or an unrelated fetch stays interactive.
export function useReadActivity() {
  const background = useRef<AbortSignal | 'starting' | undefined>(undefined);
  return {
    start<T>(read: () => T) {
      background.current = 'starting';
      try {
        return read();
      } finally {
        if (background.current === 'starting') background.current = undefined;
      }
    },
    passive(signal: AbortSignal) {
      if (background.current === 'starting') background.current = signal;
      return background.current === signal;
    },
    interact() {
      background.current = undefined;
    },
  };
}

// An append clears Query's invalidation bit without reading the first page.
// Count deferred refreshes on the cache entry, not on a particular chat route.
const directoryRefreshes = new WeakMap<object, number>();

export function directoryHead(client: QueryClient, queryKey: QueryKey) {
  const query = client.getQueryCache().find<InfiniteData<{ refresh: number }>>({ queryKey, exact: true });
  const refresh = query ? (directoryRefreshes.get(query) ?? 0) : 0;
  return { query, refresh, pending: refresh > (query?.state.data?.pages[0]?.refresh ?? 0) };
}

function invalidateOrDeferQuery(client: QueryClient, queryKey: QueryKey) {
  const { query, refresh, pending } = directoryHead(client, queryKey);
  if (!query) return;
  const { fetchMeta, fetchStatus, status } = query.state;
  const busy = fetchStatus !== 'idle' || status === 'error';
  if (pending || (busy && fetchMeta?.fetchMore?.direction === 'forward')) {
    directoryRefreshes.set(query, refresh + 1);
    if (busy) return;
  }
  void client.invalidateQueries({ queryKey, exact: true });
}

export function invalidateSubagentDirectory(client: QueryClient, principal: Principal, parentConversationId?: string) {
  if (parentConversationId) {
    for (const includeArchived of [false, true]) {
      invalidateOrDeferQuery(client, chatSubagentsKey(principal, parentConversationId, includeArchived));
    }
    return;
  }
  const prefix = chatSubagentsPrefix(principal);
  for (const query of client.getQueryCache().findAll({ queryKey: prefix })) {
    invalidateOrDeferQuery(client, query.queryKey);
  }
}

function refreshDirectory(client: QueryClient, principal: Principal, parentConversationId?: string) {
  for (const includeArchived of [false, true]) {
    invalidateOrDeferQuery(client, chatConversationsKey(principal, includeArchived));
  }
  invalidateSubagentDirectory(client, principal, parentConversationId);
}

export function invalidateConversationDirectory(client: QueryClient, principal: Principal) {
  refreshDirectory(client, principal);
}

export function chatOptions({ tenantId }: Principal, signal: AbortSignal) {
  return { signal, headers: { [TENANT_ID_HEADER]: tenantId } };
}

export function currentTenant({ tenantId, userId }: Principal) {
  return getActiveTenantId() === tenantId && getActiveTenantUserId() === userId;
}

export function earlier(a: ChatPosition, b: ChatPosition) {
  return a.commitIndex < b.commitIndex || (a.commitIndex === b.commitIndex && a.partIndex < b.partIndex);
}

type WindowData = Pick<GetConversationResponse, 'items' | 'nextBefore' | 'recordedMessageIds'> &
  Partial<Pick<GetConversationResponse, 'pendingAsks'>>;
type Clocks = Pick<ConversationState, 'revertClock' | 'headCommitIndex' | 'turnClock'>;
export type ConversationView = WindowData &
  Clocks &
  Pick<
    ConversationState,
    | 'turnOpen'
    | 'stage'
    | 'outcome'
    | 'activeMessageId'
    | 'pending'
    | 'phase'
    | 'canAppend'
    | 'errorCode'
    | 'latestUsage'
  > &
  Partial<Pick<ConversationState, 'sessionType' | 'parentConversationId' | 'rootConversationId' | 'title'>> &
  Pick<ObservedSettings, 'providerId' | 'model'> &
  Partial<
    Pick<
      ObservedSettings,
      | 'reasoningEffort'
      | 'serviceTier'
      | 'thinkingBudgetTokens'
      | 'workspaceId'
      | 'workingDirectory'
      | 'acpConfigOverrides'
    >
  >;
type Conversation = ConversationView | null;

function project(
  state: ConversationState,
  { items, nextBefore, recordedMessageIds, pendingAsks }: WindowData,
): ConversationView {
  const { settings, outcome, errorCode } = state;
  return {
    items,
    nextBefore,
    recordedMessageIds,
    pendingAsks: pendingAsks ?? [],
    revertClock: state.revertClock,
    headCommitIndex: state.headCommitIndex,
    turnClock: state.turnClock,
    turnOpen: state.turnOpen,
    stage: state.stage,
    outcome,
    activeMessageId: state.activeMessageId,
    pending: state.pending,
    phase: state.phase,
    canAppend: state.canAppend,
    latestUsage: state.latestUsage,
    sessionType: state.sessionType,
    parentConversationId: state.parentConversationId,
    rootConversationId: state.rootConversationId,
    title: state.title,
    providerId: settings?.providerId ?? '',
    model: settings?.model ?? '',
    reasoningEffort: settings?.reasoningEffort,
    serviceTier: settings?.serviceTier,
    thinkingBudgetTokens: settings?.thinkingBudgetTokens,
    workspaceId: settings?.workspaceId ?? '',
    workingDirectory: settings?.workingDirectory ?? '',
    acpConfigOverrides: settings?.acpConfigOverrides,
    // A terminal outcome already has its own row. Only show an independent error here.
    errorCode:
      !state.turnOpen && (outcome === ChatOutcome.UNSPECIFIED || errorCode === 'operation_failed') ? errorCode : '',
  };
}

function sameHead(a: Clocks, b: Clocks) {
  return a.revertClock === b.revertClock && a.headCommitIndex === b.headCommitIndex;
}

type Activity = Clocks &
  Pick<ConversationState, 'activeMessageId' | 'turnOpen' | 'stage' | 'phase' | 'canAppend' | 'pending'>;

// A stop belongs to the owner (or target turn when no customer owner is active),
// not the history position at which it was seen.
function keepStop<T extends Activity>(next: T, ...others: (Activity | null | undefined)[]): T {
  if (next.phase === 'cancelling' || next.phase === 'failed') return next;
  const stopped = next.activeMessageId
    ? others.find(
        (other) =>
          other?.phase === 'cancelling' &&
          other.revertClock === next.revertClock &&
          other.activeMessageId === next.activeMessageId,
      )
    : next.turnOpen || next.stage === 'await_pending'
      ? others.find(
          (other) =>
            other?.phase === 'cancelling' &&
            !other.activeMessageId &&
            other.revertClock === next.revertClock &&
            other.turnClock === next.turnClock,
        )
      : undefined;
  if (!stopped) return next;
  // At the same head and turn, the stop supersedes the pre-stop queue.
  // Across heads, queued inputs may already have entered history.
  const pending = sameHead(next, stopped) && next.turnClock === stopped.turnClock ? stopped.pending : next.pending;
  return { ...next, phase: 'cancelling', canAppend: false, pending };
}

// Ack and close can both change eligibility without moving the head. An idle
// snapshot can likewise precede admission or follow the owner's release.
function needsStateCheck(a: Activity, b: Activity, source: 'update' | 'check' = 'update') {
  if (!sameHead(a, b) || a.turnClock !== b.turnClock) return false;
  if (a.activeMessageId !== b.activeMessageId || a.turnOpen !== b.turnOpen) return true;
  // A delayed check must not erase an append observed since it started.
  if (source === 'check') {
    if (a.pending.length !== b.pending.length || a.pending.some((item, i) => item.messageId !== b.pending[i].messageId))
      return true;
  }
  // System turns have no stream ID, but Ack and queue changes still race the page read.
  if (!a.activeMessageId && (a.phase === 'failed') !== (b.phase === 'failed')) return true;
  const stopping = a.phase === 'cancelling';
  if (stopping !== (b.phase === 'cancelling')) return false;
  if (!stopping && a.canAppend !== b.canAppend) return true;
  if (source === 'check') return false;
  // The owner can be acknowledged without moving the head. Follow-ups can
  // only grow at the tail; while stopping, even growth can be a stale queue.
  const next = a.pending.filter((item) => item.messageId !== a.activeMessageId);
  const saved = b.pending.filter((item) => item.messageId !== b.activeMessageId);
  return (stopping && next.length !== saved.length) || saved.some((item, i) => item.messageId !== next[i]?.messageId);
}

function behind(a: Clocks, b: Clocks) {
  return (
    a.revertClock < b.revertClock ||
    a.turnClock < b.turnClock ||
    (a.revertClock === b.revertClock && a.headCommitIndex < b.headCommitIndex)
  );
}

export function initializationFailed(head: Conversation | undefined) {
  return head?.phase === 'failed' && head.turnClock === 0n;
}

export function isWaitingTurn(head: Conversation | undefined) {
  return (
    !!head &&
    !head.turnOpen &&
    head.stage === 'await_pending' &&
    head.outcome === ChatOutcome.UNSPECIFIED &&
    head.turnClock > 0n &&
    !initializationFailed(head)
  );
}

export function activeMessage(head: Conversation | undefined) {
  if (!head || initializationFailed(head)) return '';
  // A queued follow-up to a system turn has no stream of its own.
  return head.activeMessageId;
}

// Check both ends of the request: a late 401 must not log out a new principal.
export async function readForTenant<T>(
  session: Principal,
  signal: AbortSignal,
  read: (options: ReturnType<typeof chatOptions>) => Promise<T>,
) {
  function checkSession() {
    signal.throwIfAborted();
    if (!currentTenant(session)) throw new DOMException('Chat session changed', 'AbortError');
  }
  checkSession();
  try {
    return await read(chatOptions(session, signal));
  } finally {
    checkSession();
  }
}

type Page = GetConversationResponse & { state: ConversationState };
type WindowRead = {
  session: ChatSession;
  signal: AbortSignal;
  passive?: boolean;
  onClockConflict?: (revertClock: bigint) => void;
};

async function page(
  read: WindowRead,
  selection: Partial<
    Pick<
      GetConversationRequest,
      'before' | 'expectedRevertClock' | 'knownHeadCommitIndex' | 'checkMessageIds' | 'includeOpenWork'
    >
  >,
): Promise<Page> {
  const { session, signal, passive } = read;
  const { before } = selection;
  const result = await readForTenant(session, signal, (options) =>
    chatClient.getConversation(
      { ...selection, conversationId: session.conversationId },
      passive ? withPassiveSessionActivity(options) : options,
    ),
  ).catch((error: unknown) => {
    if (
      !signal.aborted &&
      selection.expectedRevertClock !== undefined &&
      parseApiError(error).code === 'agentcore.clock_conflict'
    ) {
      read.onClockConflict?.(selection.expectedRevertClock);
    }
    throw error;
  });
  const { state } = result;
  if (state?.conversationId !== session.conversationId) throw new Error('Invalid conversation state');
  if (before && (result.unchanged || (result.nextBefore && !earlier(result.nextBefore, before)))) {
    throw new Error('Invalid conversation cursor');
  }
  if (result.unchanged || result.items.length || !result.nextBefore) return { ...result, state };
  // An empty visible page can still have an earlier raw anchor.
  const previous = await page(read, { expectedRevertClock: state.revertClock, before: result.nextBefore });
  if (previous.state.revertClock !== state.revertClock) throw new Error('Conversation changed during paging');
  return { ...result, state, items: previous.items, nextBefore: previous.nextBefore };
}

// A page owns the work preceding its first raw anchor. Keep the raw cursor for
// paging, but replace the entire covered interval when joining visible rows.
function prepend(base: Pick<ConversationView, 'items' | 'nextBefore' | 'headCommitIndex'>, head: ConversationView) {
  const before = head.nextBefore;
  if (!before || (base.nextBefore && !earlier(base.nextBefore, before))) return head;
  const first = head.items[0]?.pos;
  const start = first && earlier(first, before) ? first : before;
  // Never bridge an unread gap. A disjoint new window can be paged back on demand.
  if (start.commitIndex > base.headCommitIndex) return head;
  const prefix = base.items.filter(({ pos, content }) => {
    // Pending calls have no position and belong only to the latest head.
    const end = content.case === 'work' ? content.value.last : pos;
    return end && earlier(end, start);
  });
  return { ...head, items: prefix.concat(head.items), nextBefore: base.nextBefore };
}

async function latest(
  read: WindowRead,
  saved: Conversation | undefined,
  completedClock?: bigint,
  checkMessageIds?: string[],
  minRevision?: () => bigint | undefined,
): Promise<Conversation> {
  let head: Page;
  const initialFloor = minRevision?.() ?? 0n;
  try {
    head = await page(read, {
      expectedRevertClock: saved?.revertClock,
      knownHeadCommitIndex: saved?.headCommitIndex,
      checkMessageIds,
      includeOpenWork: true,
    });
  } catch (error) {
    const code = parseApiError(error).code;
    // Only a read started before directory publication can miss admission.
    if (code === 'agentcore.session_not_found' && !read.session.listed && !saved?.turnClock && !completedClock)
      return null;
    if (!saved || code !== 'agentcore.clock_conflict') throw error;
    // A revert invalidates both the cursor and the conditional head.
    head = await page(read, { checkMessageIds, includeOpenWork: true });
  }

  // A subscription can establish a newer revision while Open is in flight.
  // Share one replacement with the waiting observer, not an unbounded retry.
  const afterRead = minRevision?.() ?? 0n;
  if (afterRead > initialFloor && head.state.revertClock < afterRead) {
    head = await page({ ...read, passive: true }, { checkMessageIds, includeOpenWork: true });
  }
  const { state, recordedMessageIds, pendingAsks } = head;
  const floor = minRevision?.();
  if (
    (saved && behind(state, saved)) ||
    (floor !== undefined && state.revertClock < floor) ||
    state.turnClock < (completedClock ?? 0n)
  ) {
    throw new Error('Conversation not yet available');
  }
  if (!head.unchanged) return project(state, head);
  if (!saved || !sameHead(saved, state)) throw new Error('Invalid chat head');
  return project(state, { items: saved.items, nextBefore: saved.nextBefore, recordedMessageIds, pendingAsks });
}

function isView(value: unknown): value is ConversationView {
  return typeof value === 'object' && value !== null && 'headCommitIndex' in value && 'items' in value;
}

// The stream owns any replacement received while a page was in flight. Merge
// at cache publication, not when the request resolves: an older page or an
// observation can still arrive between those two events.
function publish(base: unknown, incoming: unknown, observed?: ConversationState, revisionFloor?: bigint) {
  if (!isView(incoming)) return incoming;
  if (
    (observed && observed.revertClock > incoming.revertClock) ||
    (revisionFloor !== undefined && incoming.revertClock < revisionFloor)
  ) {
    return base ?? null;
  }
  const current =
    observed && sameHead(observed, incoming) && observed.turnClock >= incoming.turnClock
      ? project(observed, incoming)
      : incoming;
  const head = keepStop(current, incoming, observed, isView(base) ? base : undefined);
  if (!isView(base)) return head;
  if (head.revertClock !== base.revertClock) return behind(head, base) ? base : head;
  let recordedMessageIds = head.recordedMessageIds.length ? head.recordedMessageIds : base.recordedMessageIds;
  if (!sameHead(base, head)) {
    return behind(head, base) ? keepStop(base, head) : prepend(base, { ...head, recordedMessageIds });
  }
  // Conditional reads can check different IDs against the same snapshot.
  if (base.recordedMessageIds.length && recordedMessageIds !== base.recordedMessageIds) {
    recordedMessageIds = [...new Set([...base.recordedMessageIds, ...recordedMessageIds])];
  }
  // The observation may already have moved past this page. Its last matching
  // state is in the cache, but receipts and a longer prefix are still useful.
  const keepState =
    head.turnClock < base.turnClock || (observed && !sameHead(observed, head) && head.turnClock === base.turnClock);
  const { items, nextBefore } =
    head.nextBefore && (!base.nextBefore || earlier(base.nextBefore, head.nextBefore)) ? base : head;
  return {
    ...(keepState ? keepStop(base, head) : head),
    items,
    nextBefore,
    recordedMessageIds,
    pendingAsks: head.pendingAsks,
  };
}

type StateCheck = {
  windowSignal?: AbortSignal;
  request: Promise<ConversationState | undefined>;
  observed?: ConversationState;
  window?: ConversationView;
  repeat?: boolean;
};

type Refresh = 'manual' | 'background' | 'observe';

type RefreshSlot = {
  queryKey: QueryKey;
  revisionFloor?: bigint;
  observed?: ConversationState;
  window?: ConversationView;
  checking?: StateCheck;
  reading?: {
    signal: AbortSignal;
    publishing: boolean;
    atStart?: ConversationState;
    trailing?: Promise<QueryObserverResult<Conversation>>;
    demand?: Exclude<Refresh, 'observe'>;
  };
  lastHead?: ConversationView;
};

class ObservationEnded extends Error {}

export function isAccessLostError(error: unknown) {
  const { status, kind } = parseApiError(error);
  return (
    isUnauthenticatedError(error) || isTenantAccessRevokedError(error) || status === 403 || kind === 'permission_denied'
  );
}

export function isReturnWithdrawalError(error: unknown) {
  const { status, kind, code } = parseApiError(error);
  if (status === 401 || isAccessLostError(error)) return true;
  return (status === 404 || kind === 'not_found') && status !== 501 && code !== 'rpc.unimplemented';
}

function terminalRead({ kind, status }: ReturnType<typeof parseApiError>) {
  return kind !== 'rate_limited' && status >= 400 && status < 500 && status !== 408;
}

function retryHistory(attempt: number, error: unknown) {
  const parsed = parseApiError(error);
  return !terminalRead(parsed) && shouldRetryApiError(attempt, parsed);
}

export function retryStream(attempt: number, error: unknown) {
  if (error instanceof ObservationEnded) return true;
  const parsed = parseApiError(error);
  if (parsed.code === 'rpc.canceled') return true;
  if (terminalRead(parsed)) return false;
  const { kind } = parsed;
  return kind === 'network' || kind === 'timeout' || kind === 'dependency' || shouldRetryApiError(attempt, parsed);
}

export function useChatHistory(
  session: ChatSession,
  pending: RefObject<{ completedClock?: bigint } | null>,
  directoryItem?: DirectoryItem,
  unconfirmedIds?: () => string[] | undefined,
) {
  const { tenantId, userId, conversationId, resume } = session;
  const client = useQueryClient();
  const activity = useReadActivity();
  const queryKey = useMemo(
    () => [...portalQueryKeys.currentTenant(tenantId), 'chat', userId, conversationId],
    [tenantId, userId, conversationId],
  );
  const active = useRef<RefreshSlot | null>(null);
  useLayoutEffect(() => {
    active.current = { queryKey };
    return () => {
      active.current = null;
    };
  }, [queryKey]);
  function binding() {
    const slot = active.current;
    return slot?.queryKey === queryKey ? slot : undefined;
  }
  // First send promotes a draft to resume before admission. Only the receipt
  // or directory publication should start the first read for that binding.
  const [draft, setDraft] = useState(resume ? undefined : queryKey);
  if (!resume && draft !== queryKey) setDraft(queryKey);
  const cached = () => client.getQueryData<Conversation>(queryKey);
  const listed = !!session.listed;
  const [reconnecting, setReconnecting] = useState<QueryKey>();
  const [floor, setFloor] = useState<{ queryKey: QueryKey; value: bigint }>();
  const revisionFloor = floor?.queryKey === queryKey ? floor.value : undefined;
  const [denied, setDenied] = useState<QueryKey>();
  function onAccessLost() {
    if (binding() && currentTenant(session)) setDenied(queryKey);
  }

  function staleRevision(slot: RefreshSlot, revertClock: bigint) {
    return (
      (slot.observed !== undefined && slot.observed.revertClock > revertClock) ||
      (slot.revisionFloor !== undefined && revertClock < slot.revisionFloor)
    );
  }

  function raiseFloor(slot: RefreshSlot, next: bigint) {
    if (slot !== binding() || !currentTenant(session)) return false;
    if (slot.revisionFloor !== undefined && next <= slot.revisionFloor) return false;
    slot.revisionFloor = next;
    setFloor((current) =>
      current?.queryKey === slot.queryKey && current.value >= next ? current : { queryKey: slot.queryKey, value: next },
    );
    return true;
  }

  function raiseIfHigher(
    slot: RefreshSlot,
    revertClock: bigint,
    ...known: (Pick<Clocks, 'revertClock'> | undefined)[]
  ) {
    const max = known.reduce<bigint | undefined>(
      (current, entry) =>
        entry && (current === undefined || entry.revertClock > current) ? entry.revertClock : current,
      slot.revisionFloor,
    );
    if (max !== undefined ? revertClock > max : revertClock > 0n) raiseFloor(slot, revertClock);
  }

  function hasLostAccess() {
    const historyState = client.getQueryState(queryKey);
    const observeState = client.getQueryState([...queryKey, 'observe']);
    return (
      denied === queryKey ||
      (historyState?.status === 'error' && isReturnWithdrawalError(historyState.error)) ||
      (observeState?.status === 'error' && isReturnWithdrawalError(observeState.error))
    );
  }

  // A check covers only conflicts known at its start. The other reader can
  // publish meanwhile, or require one fresh sample behind the active request.
  function startCheck(slot: RefreshSlot, signal: AbortSignal, windowSignal?: AbortSignal): StateCheck {
    // Observation is passive. Recheck the participating window at dispatch:
    // a manual refresh can join a background read before the trailing check.
    const passive = !windowSignal || windowSignal.aborted || activity.passive(windowSignal);
    const check: StateCheck = {
      windowSignal,
      observed: slot.observed,
      window: slot.window,
      request: readForTenant(session, signal, async (options) => {
        const { state } = await observationClient.getConversationState(
          { conversationId },
          passive ? withPassiveSessionActivity(options) : options,
        );
        if (state?.conversationId !== conversationId) throw new Error('Invalid conversation state');
        return state;
      }).catch((error: unknown) => {
        // Only cancellation belongs to one reader. Both must see a failed check.
        if (!signal.aborted) throw error;
        return undefined;
      }),
    };
    slot.checking = check;
    return check;
  }

  async function checkState(
    slot: RefreshSlot,
    signal: AbortSignal,
    source: 'window' | 'observed',
    accept: (state: ConversationState) => void,
  ) {
    const windowSignal = source === 'window' ? signal : undefined;
    let check = slot.checking;
    if (check) {
      check.repeat = true;
      if (windowSignal) check.windowSignal = windowSignal;
    } else check = startCheck(slot, signal, windowSignal);
    const other = source === 'window' ? 'observed' : 'window';
    for (;;) {
      let state: ConversationState | undefined;
      try {
        state = await check.request;
      } finally {
        if (slot.checking === check) slot.checking = undefined;
      }
      signal.throwIfAborted();
      if (slot !== binding() || !currentTenant(session)) throw new DOMException('Chat session changed', 'AbortError');
      const evidence = slot[other];
      // The first surviving waiter starts the next sample, the other joins it.
      if (state && !check.repeat && !slot.checking) {
        if (!evidence || evidence === check[other] || !needsStateCheck(state, evidence, 'check')) return accept(state);
      }
      check = slot.checking ?? startCheck(slot, signal, check.windowSignal);
    }
  }

  const history = useQuery<Conversation>({
    queryKey,
    queryFn: async ({ signal }) => {
      const slot = binding();
      if (!slot) throw new DOMException('Chat session changed', 'AbortError');
      const atStart = slot.observed;
      const reading = { atStart, signal, publishing: false };
      slot.reading = reading;
      const base = cached();
      const changed =
        base &&
        ((atStart && atStart.revertClock > base.revertClock) ||
          (slot.revisionFloor !== undefined && base.revertClock < slot.revisionFloor));
      const view = await latest(
        {
          session,
          signal,
          passive: activity.passive(signal),
          onClockConflict: (rev) => raiseFloor(slot, rev + 1n),
        },
        changed ? undefined : base,
        pending.current?.completedClock,
        unconfirmedIds?.(),
        () => slot.revisionFloor,
      );
      signal.throwIfAborted();
      if (!view || slot !== binding() || !currentTenant(session)) return view;
      slot.window = view;
      const during = slot.observed;
      if (during && during !== atStart && needsStateCheck(during, view)) {
        await checkState(slot, signal, 'window', (state) => {
          if (
            !staleRevision(slot, state.revertClock) &&
            !behind(state, view) &&
            (!slot.observed || !behind(state, slot.observed))
          ) {
            raiseIfHigher(slot, state.revertClock, slot.observed, view);
            slot.observed = keepStop(state, slot.observed);
            if (!sameHead(state, view)) void reload('observe');
          }
          reading.publishing = true;
        });
      } else reading.publishing = true;
      return view;
    },
    structuralSharing: (previous, incoming) => {
      const slot = binding();
      return publish(
        previous,
        incoming,
        slot?.observed !== slot?.reading?.atStart ? slot?.observed : undefined,
        slot?.revisionFloor,
      );
    },
    enabled: (query) => (resume && draft !== queryKey) || listed || !!query.state.data,
    retry: retryHistory,
    retryDelay: apiRetryDelay,
    refetchOnReconnect: (query) => query.state.status !== 'error',
    refetchOnWindowFocus: false,
    refetchOnMount: 'always',
    staleTime: Infinity,
    gcTime: 0,
  });

  // A read started before directory publication can still return null. Let it finish
  // and retry only the missing head, once per handoff, without replaying the send.
  const absent = history.isSuccess && history.data === null && history.fetchStatus === 'idle';
  const refreshMissingHead = useEffectEvent(() => {
    if (currentTenant(session) && cached() === null) void history.refetch({ cancelRefetch: false });
  });
  useEffect(() => {
    if (listed && absent) refreshMissingHead();
  }, [listed, absent]);

  useEffect(() => {
    const head = history.data;
    const slot = active.current;
    if (slot?.queryKey !== queryKey || !head?.turnClock || !currentTenant({ tenantId, userId })) return;
    const previous = slot.lastHead;
    slot.lastHead = head;
    const headWaiting = isWaitingTurn(head);
    const previousWaiting = isWaitingTurn(previous);
    if (
      previous?.turnClock === head.turnClock &&
      previous.turnOpen === head.turnOpen &&
      previous.revertClock === head.revertClock &&
      previousWaiting === headWaiting
    ) {
      return;
    }
    // Switching away can miss admission, parking, or completion. Skip only an up-to-date first read.
    if (
      !previous &&
      directoryItem?.turnClock === head.turnClock &&
      directoryItem.turnOpen === head.turnOpen &&
      !!directoryItem.waiting === headWaiting
    ) {
      return;
    }
    refreshDirectory(client, { tenantId, userId }, head.parentConversationId?.trim() || undefined);
  }, [client, directoryItem, history.data, tenantId, userId, queryKey]);

  // TanStack serializes reads. Share one trailing request among notifications
  // that the active read cannot cover. A receipt always needs a read begun
  // after it arrived, even if the history position did not move.
  const read = () => history.refetch({ cancelRefetch: false });
  const start = (source: Refresh) => (source === 'manual' ? read() : activity.start(read));
  function reload(source: Refresh = 'manual') {
    const slot = binding();
    if (!slot || !currentTenant(session)) return Promise.resolve(history);
    if (source === 'manual') activity.interact();
    const reading = slot.reading;
    if (!reading || client.getQueryState(queryKey)?.fetchStatus === 'idle') return start(source);
    // A forced read subsumes a hint, and user activity takes precedence.
    if (source !== 'observe' && reading.demand !== 'manual') reading.demand = source;
    reading.trailing ??= read().then((result) => {
      reading.trailing = undefined;
      if (slot !== active.current || !currentTenant(session)) return result;
      // A retry or revision change may have already started a covering read.
      if (reading !== slot.reading) return result.fetchStatus === 'idle' ? result : read();
      if (result.isError) return result;
      if (reading.demand) return start(reading.demand);
      return !result.data ||
        staleRevision(slot, result.data.revertClock) ||
        (slot.observed && behind(result.data, slot.observed))
        ? start('observe')
        : result;
    });
    return reading.trailing;
  }

  function onWorkConflict(rev: bigint) {
    const slot = binding();
    if (!slot || !currentTenant(session)) return;
    if (!raiseFloor(slot, rev + 1n) || hasLostAccess()) return;
    if (!cached() && !slot.observed && !listed && (!resume || draft === queryKey)) return;
    void client.cancelQueries({ queryKey: [...queryKey, 'older'] });
    void history.refetch({ cancelRefetch: true });
  }

  const observation = useQuery({
    queryKey: [...queryKey, 'observe'],
    enabled: listed || !!history.data,
    gcTime: 0,
    retryDelay: apiRetryDelay,
    retry: retryStream,
    refetchOnReconnect: (query) => query.state.status !== 'error',
    refetchOnWindowFocus: false,
    queryFn: async ({ signal }) => {
      const slot = binding();
      if (!slot) throw new DOMException('Chat session changed', 'AbortError');
      const connection = new AbortController();
      const unsubscribe = onlineManager.subscribe((online) => {
        if (!online) connection.abort();
      });
      try {
        return await readForTenant(session, signal, async (options) => {
          const streamSignal = AbortSignal.any([signal, connection.signal]);
          const current = () => !streamSignal.aborted && slot === binding() && currentTenant(session);
          const stream = chatStreamClient.observe({ conversationId }, { ...options, signal: streamSignal });
          const accept = (state: ConversationState) => {
            const query = client.getQueryState<Conversation>(queryKey);
            const base = query?.data;
            const previous = slot.observed;
            if (
              staleRevision(slot, state.revertClock) ||
              (base && behind(state, base)) ||
              (previous && behind(state, previous))
            ) {
              if (previous && state.revertClock === previous.revertClock) slot.observed = keepStop(previous, state);
              if (base && query?.status === 'success' && state.revertClock === base.revertClock) {
                const stopped = keepStop(base, state);
                if (stopped !== base) client.setQueryData(queryKey, stopped);
              }
              return;
            }
            state = keepStop(state, base, previous);
            raiseIfHigher(slot, state.revertClock, base ?? undefined, previous, slot.window);
            slot.observed = state;
            // A manual retry keeps the prior error until its data arrives.
            if (!query || (query.status === 'error' && query.fetchStatus === 'idle')) return;
            if (base && sameHead(base, state)) {
              client.setQueryData<Conversation>(queryKey, project(state, base));
            } else if (
              (base || previous) &&
              state.revertClock !== previous?.revertClock &&
              state.revertClock !== base?.revertClock
            ) {
              // A different revision revokes the old window's publication rights.
              void client.cancelQueries({ queryKey: [...queryKey, 'older'] });
              if (!base) void client.cancelQueries({ queryKey, exact: true });
              void history.refetch({ cancelRefetch: true });
            } else {
              void reload('observe');
            }
          };
          for await (const { state } of stream) {
            if (!current()) break;
            // A resolved query function can still be waiting for cache publication.
            // Join only that final handoff, never a page still awaiting a check.
            const reading = slot.reading;
            if (
              reading?.publishing &&
              !reading.signal.aborted &&
              client.getQueryState(queryKey)?.fetchStatus === 'fetching'
            ) {
              await read();
              if (!current()) break;
            }
            if (state?.conversationId !== conversationId) throw new Error('Invalid conversation state');
            setReconnecting(undefined);
            const saved = cached();
            if (saved && needsStateCheck(state, saved)) {
              await checkState(slot, streamSignal, 'observed', accept);
            } else accept(state);
          }
          throw new ObservationEnded('Chat observation ended');
        });
      } catch (error) {
        if (!signal.aborted && slot === active.current && currentTenant(session)) {
          setReconnecting(queryKey);
          if (connection.signal.aborted) throw new ObservationEnded('Chat observation offline');
        }
        throw error;
      } finally {
        unsubscribe();
        connection.abort();
      }
    },
  });

  const revision = history.data?.revertClock;
  const before = history.data?.nextBefore;
  const older = useQuery({
    queryKey: [...queryKey, 'older', revision?.toString(), before?.commitIndex.toString(), before?.partIndex],
    enabled: false,
    gcTime: 0,
    retry: retryHistory,
    retryDelay: apiRetryDelay,
    queryFn: async ({ signal }) => {
      const slot = binding();
      if (!slot || !before || revision === undefined) return null;
      try {
        const { state, items, nextBefore } = await page(
          { session, signal, onClockConflict: (rev) => raiseFloor(slot, rev + 1n) },
          { expectedRevertClock: revision, before },
        );
        if (state.revertClock > revision) raiseFloor(slot, state.revertClock);
        return state.revertClock === revision ? { items, nextBefore, headCommitIndex: state.headCommitIndex } : null;
      } catch (error) {
        if (parseApiError(error).code === 'agentcore.clock_conflict') return null;
        throw error;
      }
    },
  });

  async function loadOlder() {
    const slot = binding();
    if (!before || !slot || revision === undefined || older.fetchStatus !== 'idle' || !currentTenant(session)) return;
    if (staleRevision(slot, revision)) return;
    const reading = slot.reading;
    const result = await older.refetch({ cancelRefetch: false });
    if (slot !== active.current || !result.isSuccess || !currentTenant(session) || hasLostAccess()) return;
    const previous = result.data;
    if (!previous) {
      if (slot.observed && slot.observed.revertClock > revision) return;
      if (
        cached()?.revertClock === revision &&
        (slot.reading === reading || client.getQueryState(queryKey)?.fetchStatus === 'idle')
      ) {
        await history.refetch({ cancelRefetch: true });
      }
      return;
    }
    if (staleRevision(slot, revision) || client.getQueryState(queryKey)?.status !== 'success') return;
    client.setQueryData<Conversation>(queryKey, (current) => {
      if (!current || current.revertClock !== revision) return undefined;
      if (slot.revisionFloor !== undefined && current.revertClock < slot.revisionFloor) return undefined;
      // A poll can replace the protobuf object without moving the page boundary.
      const boundary = current.nextBefore;
      if (boundary?.commitIndex !== before.commitIndex || boundary.partIndex !== before.partIndex) return undefined;
      return prepend(previous, current);
    });
  }

  const accessLost =
    denied === queryKey ||
    (older.isError && isReturnWithdrawalError(older.error)) ||
    (history.isError && isReturnWithdrawalError(history.error)) ||
    (observation.isError && isReturnWithdrawalError(observation.error));

  return {
    history,
    missing: resume && !listed && absent && history.isFetchedAfterMount,
    accessLost,
    onAccessLost,
    revisionFloor,
    older,
    onOlder: before && !history.isError ? loadOlder : undefined,
    onWorkConflict,
    queryKey,
    observation,
    reconnecting:
      (reconnecting === queryKey && !observation.isError) || (history.isFetching && history.failureCount > 0),
    errorCode: history.data?.errorCode ?? '',
    thinkingBudgetTokens: history.data?.thinkingBudgetTokens,
    reload,
  };
}
