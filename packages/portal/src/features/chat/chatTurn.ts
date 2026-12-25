import {
  apiRetryDelay,
  parseApiError,
  type ChatInput,
  type ChatItem,
  type ChatUserMessage,
  type WatchTurnResponse,
} from '@memoh/api-sdk';
import { onlineManager, useMutation, useQueryClient } from '@tanstack/react-query';
import { useCallback, useEffect, useEffectEvent, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { isUnauthenticatedError } from '#shared/api/errors';
import {
  activeMessage,
  chatClient,
  chatConversationsKey,
  chatOptions,
  currentTenant,
  firstSendWindow,
  initializationFailed,
  readForTenant,
  retryRead,
  useChatHistory,
  type ChatSession,
  type ConversationView,
  type DirectoryItem,
} from './chatHistory';

export type ChatRow = {
  key: string;
  previewKey?: string;
  hasNotice?: boolean;
  content: ChatItem['content'] | { case: 'preview'; value: string };
};
export type ChatTarget = Pick<ChatInput, 'providerId' | 'model' | 'reasoningEffort' | 'serviceTier'>;
type ChatAction = Extract<
  NonNullable<Parameters<typeof chatClient.submitControl>[0]['action']>,
  { case: 'input' | 'config' }
>;

export interface ChatDraft {
  draft: string;
  unconfirmed: { messageId: string; draft: string; admitted?: boolean; error?: unknown }[];
}

const emptyDraft: ChatDraft = { draft: '', unconfirmed: [] };

export function newChatId(): string {
  if (typeof crypto.randomUUID === 'function') return crypto.randomUUID();
  // Unlike randomUUID, getRandomValues is available over plain HTTP on a LAN.
  const bytes = crypto.getRandomValues(new Uint8Array(16));
  bytes[6] = (bytes[6] & 0x0f) | 0x40;
  bytes[8] = (bytes[8] & 0x3f) | 0x80;
  const hex = Array.from(bytes, (byte) => byte.toString(16).padStart(2, '0')).join('');
  return `${hex.slice(0, 8)}-${hex.slice(8, 12)}-${hex.slice(12, 16)}-${hex.slice(16, 20)}-${hex.slice(20)}`;
}

function storageKey(userId: string, tenantId: string) {
  return `memoh:chat:${userId}:${tenantId}`;
}

export function currentSession(userId: string, tenantId: string): ChatSession & { sentAt?: number } {
  try {
    const saved = sessionStorage.getItem(storageKey(userId, tenantId));
    // Settled sessions store just the ID. A pending first send also carries its original start.
    if (saved) {
      const { conversationId, sentAt } = saved.startsWith('{') ? JSON.parse(saved) : { conversationId: saved };
      if (typeof conversationId === 'string' && conversationId) {
        const age = Date.now() - sentAt;
        return {
          tenantId,
          userId,
          conversationId,
          resume: true,
          sentAt: Number.isSafeInteger(sentAt) && age >= 0 && age < firstSendWindow ? sentAt : undefined,
        };
      }
    }
  } catch {
    // Storage can be unavailable in private browsing.
  }
  return { tenantId, userId, conversationId: newChatId(), resume: false };
}

export function rememberSession({ userId, tenantId, conversationId }: ChatSession, clear = false, sentAt?: number) {
  const key = storageKey(userId, tenantId);
  try {
    if (clear) sessionStorage.removeItem(key);
    else {
      const saved = sentAt === undefined ? conversationId : JSON.stringify({ conversationId, sentAt });
      sessionStorage.setItem(key, saved);
    }
  } catch {
    // The current conversation remains usable in memory.
  }
}

export function savedRows(items: ChatItem[] = []): ChatRow[] {
  const notices = new Set<bigint>();
  for (const { pos, content } of items) {
    if (pos && content.case === 'failureNotice' && content.value.trim()) notices.add(pos.commitIndex);
  }
  return items.map(({ pos, content }) => {
    // Only inputs and tools have an exact identity shared with the stream.
    let previewKey: string | undefined;
    if (content.case === 'user' && content.value.messageId) {
      previewKey = `user:${content.value.messageId}`;
    } else if (content.case === 'tool') {
      previewKey = `tool:${content.value.instanceId}`;
      if (!pos) return { key: previewKey, content };
    }
    if (!pos) throw new Error('Missing conversation position');
    const hasNotice = content.case === 'outcome' && notices.has(pos.commitIndex);
    return { key: `${pos.commitIndex}:${pos.partIndex}`, previewKey, content, hasNotice };
  });
}

type PreviewRow = ChatRow & { commitIndex?: bigint };

interface RequestOutput {
  commitIndex?: bigint;
  text: Map<bigint, string>;
  tools: Map<string, PreviewRow>;
}

interface Subscription {
  messageId: string;
  target: ChatTarget;
  configuring?: boolean;
  draft?: string;
  accepted: boolean;
  completedClock?: bigint;
  controlApplied?: boolean;
  failureNotice?: string;
  afterOffset: string;
  committedThrough: bigint;
  outputs: Map<number, RequestOutput>;
  controller: AbortController;
  retryTimer?: number;
  retries: number;
  error?: unknown;
}

export function subscription(messageId: string, target: ChatTarget, draft?: string): Subscription {
  return {
    messageId,
    target,
    draft,
    accepted: draft === undefined,
    afterOffset: '',
    committedThrough: 0n,
    outputs: new Map(),
    controller: new AbortController(),
    retries: 0,
  };
}

interface LiveTurn extends Pick<Subscription, 'messageId' | 'target' | 'accepted' | 'failureNotice' | 'configuring'> {
  user?: ChatUserMessage;
  committedThrough: bigint;
  items: PreviewRow[];
  phase: string;
}

export function preview(turn: Subscription, phase: string): LiveTurn {
  const { messageId, target, draft, accepted, outputs } = turn;
  const items: PreviewRow[] = [];
  // Requests run sequentially. Only text within one request shares native
  // indices; tools follow the response in settlement order.
  for (const [request, { text, tools, commitIndex }] of outputs) {
    for (const [index, value] of [...text].toSorted(([a], [b]) => (a < b ? -1 : a > b ? 1 : 0))) {
      if (value.trim()) {
        items.push({ key: `reply:${messageId}:${request}:${index}`, commitIndex, content: { case: 'preview', value } });
      }
    }
    items.push(...tools.values());
  }
  return {
    messageId,
    target,
    accepted,
    configuring: turn.configuring,
    failureNotice: turn.failureNotice,
    committedThrough: turn.committedThrough,
    phase,
    user: draft ? { $typeName: 'memoh.agentsession.v1.ChatUserMessage', messageId, text: draft.trim() } : undefined,
    items,
  };
}

export function applyUpdate(turn: Subscription, update: WatchTurnResponse) {
  const { event, requestIndex, outputIndex, offset } = update;
  if (offset && offset === turn.afterOffset) return undefined;
  let phase: string | undefined;
  switch (event.case) {
    case 'controlApplied':
      turn.controlApplied = true;
      break;
    case 'completedTurnClock':
      if (event.value <= 0n) throw new Error('Invalid completed turn clock');
      turn.completedClock = event.value;
      break;
    case 'failureNotice':
      turn.failureNotice = event.value;
      phase = 'syncing';
      break;
    case 'requestCommitIndex':
    case 'tool':
    case 'textDelta': {
      let output = turn.outputs.get(requestIndex);
      if (!output) {
        output = { text: new Map(), tools: new Map() };
        turn.outputs.set(requestIndex, output);
      }
      if (event.case === 'requestCommitIndex') {
        output.commitIndex = event.value;
        turn.committedThrough = event.value;
        phase = 'streaming';
      } else if (event.case === 'tool') {
        const key = `tool:${event.value.instanceId}`;
        const commitIndex = update.toolCommitIndex || output.commitIndex;
        if (update.toolCommitIndex) turn.committedThrough = update.toolCommitIndex;
        output.tools.set(key, { key, content: event, commitIndex });
        phase = 'executing';
      } else if (event.value) {
        // Resume, progress, compaction and retries may advance history without
        // a preview marker. The dispatch head already includes those commits.
        if (update.requestBaseCommitIndex > turn.committedThrough) {
          turn.committedThrough = update.requestBaseCommitIndex;
        }
        output.text.set(outputIndex, (output.text.get(outputIndex) ?? '') + event.value);
        phase = 'streaming';
      }
      break;
    }
  }
  // A replayed failure notice has no cursor and is not forward progress.
  if (offset) {
    turn.afterOffset = offset;
    turn.retries = 0;
  }
  return phase;
}

function inFlight(head: ConversationView | null | undefined, messageId: string) {
  return (
    head &&
    !initializationFailed(head) &&
    (head.activeMessageId === messageId || head.pending.some((user) => user.messageId === messageId))
  );
}

function hasMessage(head: ConversationView | null | undefined, messageId: string) {
  return inFlight(head, messageId) || recordedInput(head, messageId);
}

// A delta precedes its commit marker. Until the stream catches up, even the
// first fragment can belong to an earlier page. Trailing inputs have no
// marker of their own; only skip contiguous groups, never a gap in history.
function replaying(head: ConversationView, live: LiveTurn) {
  let through = head.headCommitIndex;
  for (let i = head.items.length - 1; i >= 0 && through > live.committedThrough; i--) {
    const { pos, content } = head.items[i];
    if (!pos) continue;
    if (pos.commitIndex !== through || content.case !== 'user') break;
    if (content.value.messageId === live.messageId) return false;
    through--;
  }
  return through > live.committedThrough;
}

export function transcript(rows: ChatRow[], head: ConversationView | null | undefined, live: LiveTurn | null) {
  if (!live && !head?.pending.length) return rows;
  const pending = new Map(head?.pending.map((user) => [user.messageId, user]));
  // A paged head can omit the original user row while the subscription is
  // still running. A receipt also retires an echo before the queue catches up.
  if (live?.user && !pending.has(live.messageId) && !(head?.nextBefore && head.activeMessageId === live.messageId)) {
    pending.set(live.messageId, live.user);
  }
  for (const id of head?.recordedMessageIds ?? []) pending.delete(id);
  const tools = new Map<string, number>();
  let anchor = -1;
  rows.forEach(({ content }, index) => {
    if (content.case === 'tool') tools.set(content.value.instanceId, index);
    if (content.case !== 'user') return;
    pending.delete(content.value.messageId);
    if (content.value.messageId === live?.messageId) anchor = index;
  });
  const items = [...rows];
  // The fixed head covers entire commit groups, including invisible items,
  // folded work and earlier pages. An outcome does not close the subscription.
  function appendPreview(turn: LiveTurn) {
    const through = head?.headCommitIndex ?? 0n;
    const hold = turn.failureNotice !== undefined || (head && !pending.has(turn.messageId) && replaying(head, turn));
    for (const row of turn.items) {
      if (row.commitIndex !== undefined ? row.commitIndex <= through : hold) continue;
      if (row.content.case === 'tool') {
        const index = tools.get(row.content.value.instanceId);
        if (index !== undefined) {
          if (row.content.value.resultJson && items[index].key === row.key) items[index] = row;
          continue;
        }
        tools.set(row.content.value.instanceId, items.length);
      }
      items.push(row);
    }
  }
  if (live && !pending.has(live.messageId) && activeMessage(head) === live.messageId) appendPreview(live);
  for (const [messageId, user] of pending) {
    items.push({ key: `user:${messageId}`, content: { case: 'user', value: user } });
    if (live?.messageId === messageId) appendPreview(live);
  }
  if (
    live?.failureNotice &&
    !rows.some(
      ({ content }, index) =>
        index > anchor && content.case === 'failureNotice' && content.value === live.failureNotice,
    )
  ) {
    items.push({ key: `notice:${live.messageId}`, content: { case: 'failureNotice', value: live.failureNotice } });
  }
  return items;
}

type ControlSubmission = {
  action: ChatAction;
  messageId: string;
  expectedTurnClock: bigint;
  signal: AbortSignal;
};

type ControlResult =
  | { status: 'completed'; completedClock?: bigint }
  | { status: 'cancelled' | 'interrupted' | 'unconfirmed' }
  | { status: 'failed'; notice?: string; code?: string };

type ControlReceipt = {
  messageId: string;
  admitted: boolean;
  result?: ControlResult;
};

// Queue state describes what can run next. Only a matching durable row or
// receipt confirms an input, including one that has already left the page.
function recordedInput(head: ConversationView | null | undefined, messageId: string) {
  return (
    head?.recordedMessageIds.includes(messageId) ||
    head?.items.some(({ content }) => content.case === 'user' && content.value.messageId === messageId)
  );
}

// Only the stream for this submission can confirm it. A different action can
// advance the conversation clock or change the model.
function settlement(turn: Subscription): ControlResult {
  if (turn.controlApplied) return { status: 'completed' };
  if (turn.completedClock !== undefined) return { status: 'completed', completedClock: turn.completedClock };
  if (!turn.error) return { status: 'unconfirmed' };
  const { code, metadata } = parseApiError(turn.error);
  if (metadata.settled_message_id !== turn.messageId) return { status: 'unconfirmed' };
  if (code === 'rpc.canceled') return { status: 'cancelled' };
  if (code === 'agentcore.interrupted') return { status: 'interrupted' };
  return { status: 'failed', code, notice: turn.failureNotice };
}

export function useChatTurn(
  session: ChatSession,
  drafts: Map<string, ChatDraft>,
  onFirstSend: (text: string) => void,
  directoryItem?: DirectoryItem,
) {
  const client = useQueryClient();
  const active = useRef<Subscription | null>(null);
  const submitting = useRef<AbortController | null>(null);
  const { conversationId } = session;
  // Reload can precede admission. Only retain the ID needed to watch, never the command.
  const controlKey = `${storageKey(session.userId, session.tenantId)}:${conversationId}:control`;
  const [receipts, setReceipts] = useState<ControlReceipt[]>(() => {
    try {
      const messageId = sessionStorage.getItem(controlKey);
      return messageId ? [{ messageId, admitted: false }] : [];
    } catch {
      return [];
    }
  });
  const lifetime = useRef<{ key: string; signal: AbortSignal } | null>(null);
  const historyOnly = useRef('');
  const [live, setLive] = useState<LiveTurn | null>(null);
  const [draft, setText] = useState(() => drafts.get(conversationId)?.draft ?? '');
  const { queryKey, reload, missing, ...chatHistory } = useChatHistory(session, active, directoryItem, () =>
    drafts.get(conversationId)?.unconfirmed.map(({ messageId }) => messageId),
  );
  const { history } = chatHistory;
  const saved = history.data;
  const watchId = activeMessage(saved);
  const pendingControl = receipts.find((entry) => !entry.result || entry.result.status === 'unconfirmed');
  const unconfirmed = pendingControl?.result?.status === 'unconfirmed';
  const controlId = unconfirmed ? undefined : pendingControl?.messageId;
  const readBack = history.isSuccess && history.fetchStatus === 'idle' && history.isFetchedAfterMount;
  const appendId = saved?.turnOpen && saved.canAppend ? saved.activeMessageId : '';
  const failedStart = !session.listed && initializationFailed(saved) && !live && readBack && drafts.has(conversationId);
  const unknownTurn = !!saved?.turnOpen && !appendId && !pendingControl && !live?.configuring;
  const rows = useMemo(() => savedRows(saved?.items), [saved?.items]);
  const items = useMemo(() => transcript(rows, saved, live), [live, rows, saved]);
  // Write through before starting either request. Switching can unmount the composer
  // before React renders the cleared input or the transport returns a receipt.
  const storeInput = useCallback(
    (next: ChatDraft) => {
      if (next.draft || next.unconfirmed.length) drafts.set(conversationId, next);
      else drafts.delete(conversationId);
    },
    [conversationId, drafts],
  );

  function saveInput(next: ChatDraft) {
    storeInput(next);
    setText(next.draft);
  }

  function setDraft(value: string) {
    saveInput({ ...(drafts.get(conversationId) ?? emptyDraft), draft: value });
  }

  function submitDraft(messageId: string) {
    const pending = drafts.get(conversationId)?.unconfirmed ?? [];
    saveInput({ draft: '', unconfirmed: [...pending, { messageId, draft }] });
  }

  function resolveDraft(messageId: string, receipt?: { admitted: boolean } | { error: unknown }) {
    const input = drafts.get(conversationId);
    if (!input?.unconfirmed.some((entry) => entry.messageId === messageId)) return;
    const remaining = receipt
      ? input.unconfirmed.map((entry) => (entry.messageId === messageId ? { ...entry, ...receipt } : entry))
      : input.unconfirmed.filter((entry) => entry.messageId !== messageId);
    storeInput({ ...input, unconfirmed: remaining });
  }

  // A later read can prove a write even after a lost receipt. Pending is not a write.
  useLayoutEffect(() => {
    const input = drafts.get(conversationId);
    if (!saved || !input?.unconfirmed.length || !currentTenant(session)) return;
    const remaining = input.unconfirmed.filter(({ messageId }) => !recordedInput(saved, messageId));
    if (remaining.length === input.unconfirmed.length) return;
    storeInput({ ...input, unconfirmed: remaining });
  }, [conversationId, drafts, saved, session, storeInput]);

  const resumeReadback = useEffectEvent(() => {
    if (live?.phase === 'retained' && history.fetchStatus === 'idle') void refresh();
  });
  useLayoutEffect(() => {
    const controller = new AbortController();
    lifetime.current = { key: controlKey, signal: controller.signal };
    const unsubscribe = onlineManager.subscribe((online) => {
      if (online) return resumeReadback();
      active.current?.controller.abort();
      submitting.current?.abort();
    });
    return () => {
      unsubscribe();
      controller.abort();
      lifetime.current = null;
      submitting.current = null;
      historyOnly.current = '';
      window.clearTimeout(active.current?.retryTimer);
      active.current?.controller.abort();
      active.current = null;
    };
  }, [controlKey]);

  function boundSignal() {
    const binding = lifetime.current;
    return binding?.key === controlKey && currentTenant(session) ? binding.signal : undefined;
  }

  function current(turn: Subscription) {
    return active.current === turn && !!boundSignal();
  }

  function forgetControl(messageId: string) {
    try {
      if (sessionStorage.getItem(controlKey) === messageId) sessionStorage.removeItem(controlKey);
    } catch {
      // The in-memory receipt still works when tab storage is unavailable.
    }
  }

  function release(turn: Subscription, receipt?: ControlResult) {
    if (active.current !== turn) return;
    window.clearTimeout(turn.retryTimer);
    if (turn.configuring) {
      if (receipt?.status !== 'unconfirmed') forgetControl(turn.messageId);
      setReceipts((list) =>
        receipt
          ? list.map((entry) => (entry.messageId === turn.messageId ? { ...entry, result: receipt } : entry))
          : list.filter((entry) => entry.messageId !== turn.messageId),
      );
    }
    active.current = null;
    setLive(null);
  }

  const connection = useMutation({
    gcTime: 0,
    retry: false,
    networkMode: 'always',
    mutationFn: async (turn: Subscription) => {
      const { signal } = turn.controller;
      if (!current(turn) || signal.aborted) return;
      try {
        const stream = chatClient.watchTurn(
          { conversationId, messageId: turn.messageId, afterOffset: turn.afterOffset },
          chatOptions(session, signal),
        );
        for await (const update of stream) {
          if (!current(turn) || signal.aborted) break;
          const phase = applyUpdate(turn, update);
          // Only the opening input owns this stream. A joined input must be
          // matched by ID in history, never by the owner's outcome.
          if (turn.draft && turn.completedClock !== undefined) resolveDraft(turn.messageId);
          if (phase) setLive(preview(turn, phase));
        }
      } catch (error) {
        // A late 401 must not end the next principal's session.
        if (current(turn) && !signal.aborted) throw error;
      }
    },
  });

  function reconnect(turn: Subscription, phase: string) {
    setLive(preview(turn, 'reconnecting'));
    window.clearTimeout(turn.retryTimer);
    turn.retryTimer = window.setTimeout(
      () => {
        if (!current(turn)) return;
        if (!onlineManager.isOnline()) return reconnect(turn, phase);
        turn.controller = new AbortController();
        setLive(preview(turn, phase));
        void listen(turn);
      },
      apiRetryDelay(turn.retries++, turn.error),
    );
  }

  async function listen(turn: Subscription) {
    if (!current(turn)) return;
    turn.error = undefined;
    try {
      await connection.mutateAsync(turn);
    } catch (error) {
      if (!current(turn)) return;
      if (isUnauthenticatedError(error)) {
        historyOnly.current = turn.messageId;
        release(turn, settlement(turn));
        return;
      }
      turn.error = error;
      if (parseApiError(error).kind === 'not_found') {
        turn.outputs.clear();
        setLive(preview(turn, 'syncing'));
      }
    }
    if (!current(turn)) return;
    await settle(turn);
  }

  // Re-entering the route has no preview buffer. Replay from the start using
  // only the ID in the tenant-scoped snapshot, never the original request.
  const attach = useEffectEvent(() => {
    if (!saved || active.current || !boundSignal()) return;
    if (!controlId && historyOnly.current === watchId) return;
    const messageId = controlId || watchId;
    const turn = subscription(messageId, { providerId: saved.providerId, model: saved.model });
    if (messageId === pendingControl?.messageId) {
      turn.configuring = true;
      turn.accepted = pendingControl.admitted || messageId === watchId;
    }
    active.current = turn;
    setLive(preview(turn, saved.phase || 'running'));
    void listen(turn);
  });
  const phase = live?.phase;
  useEffect(() => {
    if (!history.isSuccess || history.fetchStatus !== 'idle') return;
    if (phase === 'retained') resumeReadback();
    else if ((controlId || watchId) && !phase) attach();
  }, [history.isSuccess, history.fetchStatus, watchId, controlId, phase]);

  function confirmSettings() {
    if (!unconfirmed || !pendingControl || active.current || !boundSignal()) return;
    const state = client.getQueryState(queryKey);
    if (!saved || saved.turnOpen || state?.status !== 'success' || state.fetchStatus !== 'idle' || state.data !== saved)
      return;
    // Acknowledge the displayed settings, not success of the missing command.
    forgetControl(pendingControl.messageId);
    setReceipts((list) => list.filter((entry) => entry !== pendingControl));
  }

  // Automatic and manual readback settle the same submission. A failed read is
  // not a rejection: keep the preview and never offer an unverified resend.
  async function refresh() {
    const turn = active.current;
    if (!boundSignal()) return;
    if (submission.isError) submission.reset();
    if (!turn && unconfirmed && pendingControl && saved && history.isSuccess) {
      // Reattach to the original ID. Settlement reads the current settings again.
      setReceipts((list) => list.map((entry) => (entry === pendingControl ? { ...entry, result: undefined } : entry)));
      return;
    }
    if (turn && live?.phase === 'retained') await settle(turn);
    else await reload();
  }

  async function settle(turn: Subscription) {
    setLive((value) => value && { ...value, phase: 'syncing' });
    const result = await reload();
    if (!current(turn)) return;
    if (result.isError && isUnauthenticatedError(result.error)) {
      historyOnly.current = turn.messageId;
      release(turn, settlement(turn));
      return;
    }
    if (!result.isSuccess) {
      setLive((value) => value && { ...value, phase: 'retained' });
      return;
    }
    const head = result.data;
    const { messageId } = turn;
    const receipt = settlement(turn);
    const queued = !!inFlight(head, messageId);
    const recorded = !turn.configuring && recordedInput(head, messageId);
    if (recorded) resolveDraft(messageId);
    // An interrupted watch can resume from its cursor. A completed or expired
    // stream must not be reopened just because the queue still names its owner.
    if (receipt.status === 'unconfirmed' && (queued || turn.configuring || (turn.draft && !recorded))) {
      // A lost admission is not evidence of ongoing work. Limit speculative
      // reads to the SDK budget; only a live target warrants continued recovery.
      const retry = turn.error
        ? (queued || turn.retries < 2) && retryRead(turn.retries, turn.error)
        : queued || turn.controller.signal.aborted;
      if (retry) {
        turn.accepted ||= queued;
        return reconnect(turn, head?.phase || 'running');
      }
    }
    if (queued || receipt.status !== 'unconfirmed') historyOnly.current = messageId;
    if (turn.configuring) return release(turn, receipt);
    if (!recorded && turn.error && receipt.status !== 'unconfirmed') resolveDraft(messageId, { error: turn.error });
    release(turn);
  }

  const submission = useMutation({
    retry: false,
    gcTime: 0,
    networkMode: 'always',
    mutationFn: async ({ action, messageId, expectedTurnClock, signal }: ControlSubmission) => {
      try {
        const admission = await readForTenant(session, signal, (options) =>
          chatClient.submitControl({ conversationId, messageId, expectedTurnClock, action }, options),
        );
        return { admitted: admission.conversationId === conversationId && admission.messageId === messageId };
      } catch (error) {
        // Lost, cancelled and mismatched responses leave admission unknown.
        // Only an explicit rejection ends the command without observing its ID.
        const { kind, code, metadata } = parseApiError(error);
        if (metadata.admitted_conversation_id === conversationId && metadata.admitted_message_id === messageId) {
          return { admitted: true, dispatchId: messageId };
        }
        if (
          code === 'agentcore.wakeup_enqueue_failed' ||
          kind === 'network' ||
          kind === 'timeout' ||
          kind === 'dependency' ||
          kind === 'internal' ||
          kind === 'canceled'
        ) {
          return { admitted: false };
        }
        throw error;
      }
    },
  });

  const stopId = watchId || (live?.accepted && live.phase !== 'syncing' ? live.messageId : '');
  const stop = useMutation({
    gcTime: 0,
    retry: false,
    networkMode: 'always',
    mutationFn: async (messageId: string) => {
      const signal = boundSignal();
      if (!signal) return;
      await readForTenant(session, signal, (options) =>
        chatClient.stopTurn({ conversationId: session.conversationId, messageId }, options),
      );
    },
    onSettled: () => {
      if (boundSignal()) void reload();
    },
  });
  const stopping =
    !!stopId &&
    ((watchId === stopId && saved?.phase === 'cancelling') ||
      (stop.variables === stopId && (stop.isPending || stop.isSuccess)));
  const busy =
    stopping ||
    submission.isPending ||
    !!pendingControl ||
    unknownTurn ||
    (!!live && live.messageId !== appendId) ||
    (!!saved && !readBack) ||
    history.isError ||
    history.isPaused ||
    (saved?.turnClock === 0n && !failedStart) ||
    (!!live && (!saved?.turnClock || live.phase === 'syncing' || live.phase === 'retained')) ||
    (session.resume && !saved && !missing);

  async function submit(action: ChatAction, target: ChatTarget) {
    const binding = boundSignal();
    if (busy || submitting.current || !binding || !onlineManager.isOnline()) return;
    const state = client.getQueryState(queryKey);
    if (state?.data !== saved || state?.status === 'error') return;
    if (saved && (state?.status !== 'success' || state.fetchStatus !== 'idle' || state.isInvalidated)) return;
    const configuring = action.case === 'config';
    const append = !!saved?.turnOpen;
    if (append) {
      if (configuring || !saved.turnClock || !appendId || active.current?.configuring) return;
      if ((active.current?.messageId ?? watchId) !== appendId) return;
    } else if (active.current) return;

    const controller = new AbortController();
    submitting.current = controller;
    const signal = AbortSignal.any([binding, controller.signal]);
    const messageId = newChatId();
    // Joined inputs share the owner's output and cursor. Only a new owner or
    // an independent control needs a subscription of its own.
    const turn = append ? null : subscription(messageId, target, configuring ? undefined : draft);
    if (turn) {
      turn.configuring = configuring;
      turn.accepted = false;
      active.current = turn;
      setLive(preview(turn, 'submitting'));
    }
    if (configuring) {
      try {
        sessionStorage.setItem(controlKey, messageId);
      } catch {
        // Keep tracking in this view even if the browser disallows persistence.
      }
    } else {
      submitDraft(messageId);
      if (!saved) onFirstSend(draft.trim());
      else if (!append) rememberSession(session);
    }

    let admitted: boolean;
    try {
      ({ admitted } = await submission.mutateAsync({
        action,
        messageId,
        expectedTurnClock: saved?.turnClock ?? 0n,
        signal,
      }));
    } catch (error) {
      if (submitting.current !== controller || !currentTenant(session)) return;
      if (!configuring) resolveDraft(messageId, { error });
      if (turn) release(turn);
      if (!isUnauthenticatedError(error)) void reload();
      return;
    } finally {
      if (submitting.current === controller) submitting.current = null;
    }
    if (binding.aborted || !currentTenant(session) || (turn && !current(turn))) return;
    if (configuring) setReceipts((list) => [...list, { messageId, admitted }]);
    else resolveDraft(messageId, { admitted });
    if (!saved && admitted) {
      void client.invalidateQueries({ queryKey: chatConversationsKey(session), exact: true }, { cancelRefetch: false });
    }
    void reload();
    if (!turn) return;
    turn.accepted = admitted;
    setLive(preview(turn, admitted ? 'queued' : 'reconnecting'));
    void listen(turn);
  }

  async function send(target: ChatTarget) {
    if (session.resume && !saved?.turnClock) return;
    if (!draft.trim() || !target.providerId || !target.model.trim()) return;
    await submit({ case: 'input', value: { text: draft.trim(), ...(saved ? {} : target) } }, target);
  }

  async function submitControl(action: Extract<ChatAction, { case: 'config' }>) {
    if (!saved?.turnClock) return;
    await submit(action, { providerId: saved.providerId, model: saved.model });
  }

  const previous =
    readBack && !submission.isPending
      ? drafts
          .get(conversationId)
          ?.unconfirmed.findLast(({ messageId }) => messageId !== live?.messageId && !hasMessage(saved, messageId))
      : undefined;
  const recoverable = previous?.draft ?? '';
  const dispatchId = submission.data?.dispatchId;
  const awaitingDispatch =
    dispatchId &&
    (dispatchId === controlId ||
      drafts
        .get(conversationId)
        ?.unconfirmed.some(
          ({ messageId, error }) => messageId === dispatchId && !error && !recordedInput(saved, messageId),
        ));
  return {
    ...chatHistory,
    refresh,
    controlError: awaitingDispatch
      ? ('dispatch' as const)
      : submission.variables?.action.case === 'config'
        ? submission.error
        : null,
    dismissControlError: submission.reset,
    receipts: unconfirmed ? receipts.filter((entry) => entry !== pendingControl) : receipts,
    unconfirmed: unconfirmed && !live?.configuring,
    unknownTurn,
    confirmSettings,
    dismissReceipt: (id: string) => setReceipts((list) => list.filter((entry) => entry.messageId !== id)),
    submitControl,
    appending:
      submission.isPending &&
      submission.variables.action.case === 'input' &&
      submission.variables.messageId !== live?.messageId,
    items,
    live,
    busy,
    missing: (missing && !live) || failedStart,
    draft,
    setDraft,
    recoverable,
    restore: () => {
      if (!previous || busy || !boundSignal()) return;
      const input = drafts.get(conversationId);
      if (!input || input.draft || !input.unconfirmed.includes(previous)) return;
      const state = client.getQueryState<ConversationView | null>(queryKey);
      if (state?.status !== 'success' || state.fetchStatus !== 'idle' || state.data !== saved) return;
      if (hasMessage(state.data, previous.messageId)) return;
      saveInput({ draft: previous.draft, unconfirmed: input.unconfirmed.filter((entry) => entry !== previous) });
    },
    send,
    stop: stopId ? () => !stopping && stop.mutate(stopId) : undefined,
    stopping,
    stopError: stopId && stop.variables === stopId ? stop.error : null,
    turnError: previous?.error,
  };
}
