import {
  apiRetryDelay,
  ChatOutcome,
  parseApiError,
  type ApiErrorKind,
  type ChatAttachment,
  type ChatInput,
  type ChatItem,
  type ChatPosition,
  type ChatUserMessage,
  type PendingAsk,
  type QuestionAnswer,
  type WatchTurnResponse,
} from '@memoh/api-sdk';
import { onlineManager, useMutation, useQueryClient } from '@tanstack/react-query';
import { useCallback, useEffect, useEffectEvent, useLayoutEffect, useMemo, useRef, useState } from 'react';
import { isUnauthenticatedError } from '#shared/api/errors';
import {
  activeMessage,
  chatClient,
  chatOptions,
  chatStreamClient,
  currentTenant,
  firstSendWindow,
  initializationFailed,
  invalidateConversationDirectory,
  invalidateSubagentDirectory,
  isWaitingTurn,
  readForTenant,
  retryStream,
  useChatHistory,
  type ChatSession,
  type ConversationView,
  type DirectoryItem,
} from './chatHistory';

export type ChatRow = {
  key: string;
  pos?: ChatPosition;
  previewKey?: string;
  hasNotice?: boolean;
  content: ChatItem['content'] | { case: 'preview'; value: string };
};
export type ChatTarget = Pick<ChatInput, 'providerId' | 'model' | 'reasoningEffort' | 'serviceTier'> & {
  acpConfigOverrides?: Record<string, string>;
};
export type ChatWorkspace = { workspaceId: string; workingDirectory: string };
export type ChatControlAction = Extract<
  NonNullable<Parameters<typeof chatClient.submitControl>[0]['action']>,
  { case: 'config' | 'compact' | 'resume' }
>;
type ChatAction =
  | Extract<NonNullable<Parameters<typeof chatClient.submitControl>[0]['action']>, { case: 'input' }>
  | ChatControlAction;
export type ControlKind = ChatControlAction['case'];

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

const CONVERSATION_SEARCH_PARAM = 'conversation';

export function readUrlConversationId(): string | undefined {
  if (typeof window === 'undefined') return undefined;
  try {
    const value = new URLSearchParams(window.location.search).get(CONVERSATION_SEARCH_PARAM)?.trim();
    return value || undefined;
  } catch {
    return undefined;
  }
}

export function syncUrlConversationId(conversationId: string | null) {
  if (typeof window === 'undefined') return;
  try {
    const url = new URL(window.location.href);
    if (!url.pathname.endsWith('/chat')) return;
    const current = url.searchParams.get(CONVERSATION_SEARCH_PARAM);
    if (conversationId) {
      if (current === conversationId) return;
      url.searchParams.set(CONVERSATION_SEARCH_PARAM, conversationId);
    } else {
      if (current === null) return;
      url.searchParams.delete(CONVERSATION_SEARCH_PARAM);
    }
    window.history.replaceState(window.history.state, '', `${url.pathname}${url.search}${url.hash}`);
  } catch {
    // Ignore history errors in restricted environments.
  }
}

export function currentSession(userId: string, tenantId: string): ChatSession & { sentAt?: number } {
  const urlConversationId = readUrlConversationId();
  if (urlConversationId) {
    return { tenantId, userId, conversationId: urlConversationId, resume: true };
  }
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

// A late receipt may retire only its own registration, never its successor.
function storeId(key: string, value: string | null, expected?: string) {
  try {
    if (value !== null) sessionStorage.setItem(key, value);
    else if (expected === undefined || sessionStorage.getItem(key) === expected) sessionStorage.removeItem(key);
  } catch {
    // The current conversation remains usable in memory.
  }
}

export function rememberSession({ userId, tenantId, conversationId }: ChatSession, clear = false, sentAt?: number) {
  const pending = sentAt === undefined ? undefined : JSON.stringify({ conversationId, sentAt });
  storeId(storageKey(userId, tenantId), clear ? null : (pending ?? conversationId), pending);
}

const systemFailures = new Set([ChatOutcome.MAX_TOKENS, ChatOutcome.CONTENT_FILTER, ChatOutcome.INCOMPLETE]);

export function savedRows(items: ChatItem[] = []): ChatRow[] {
  if (!items.length) return emptyRows;
  // A legacy notice and its localized outcome may arrive on separate pages.
  const notices = new Map<bigint, boolean>();
  for (const { pos, content } of items) {
    if (!pos) continue;
    if (content.case === 'outcome' && systemFailures.has(content.value)) notices.set(pos.commitIndex, false);
    if (
      content.case === 'failureNotice' &&
      content.value.trim() &&
      content.value.trim() !== 'The provider could not complete the request.' &&
      !notices.has(pos.commitIndex)
    ) {
      notices.set(pos.commitIndex, true);
    }
  }
  const rows: ChatRow[] = [];
  for (const { pos, content } of items) {
    // Only inputs and tools have an exact identity shared with the stream.
    let previewKey: string | undefined;
    if (content.case === 'user' && content.value.messageId) {
      previewKey = `user:${content.value.messageId}`;
    } else if (content.case === 'tool') {
      previewKey = `tool:${content.value.instanceId}`;
      if (!pos) {
        rows.push({ key: previewKey, content });
        continue;
      }
    }
    if (!pos) throw new Error('Missing conversation position');
    const notice = notices.get(pos.commitIndex);
    if (content.case === 'failureNotice' && notice === false) continue;
    const hasNotice = content.case === 'outcome' && !!notice;
    const posKey = `${pos.commitIndex}:${pos.partIndex}`;
    rows.push({ key: content.case === 'work' ? `group:${posKey}` : posKey, pos, previewKey, content, hasNotice });
  }
  return rows;
}

type SavedRows = {
  rows: ChatRow[];
  tools: Map<string, number>;
  users: Map<string, number>;
  notices: Map<string, number>;
};

const emptyRows: ChatRow[] = [];
const emptyIndex = new Map<string, number>();
const emptySaved: SavedRows = {
  rows: emptyRows,
  tools: emptyIndex,
  users: emptyIndex,
  notices: emptyIndex,
};

function indexSavedRows(rows: ChatRow[]): SavedRows {
  if (!rows.length) return emptySaved;
  const tools = new Map<string, number>();
  const users = new Map<string, number>();
  const notices = new Map<string, number>();
  for (let i = 0; i < rows.length; i++) {
    const { content } = rows[i];
    if (content.case === 'tool') tools.set(content.value.instanceId, i);
    else if (content.case === 'user') users.set(content.value.messageId, i);
    else if (content.case === 'failureNotice') notices.set(content.value, i);
  }
  return { rows, tools, users, notices };
}

type PreviewRow = ChatRow & { commitIndex?: bigint };
type LiveItem = PreviewRow & { through: bigint };

const emptyLiveItems: LiveItem[] = [];

interface RequestOutput {
  base: bigint;
  commitIndex?: bigint;
  reasoning: Map<bigint, string>;
  text: Map<bigint, string>;
  tools: Map<string, PreviewRow>;
}

interface Subscription {
  messageId: string;
  target: ChatTarget;
  configuring?: boolean;
  draft?: string;
  user?: ChatUserMessage;
  accepted: boolean;
  completedClock?: bigint;
  controlApplied?: boolean;
  failureNotice?: string;
  afterOffset: string;
  outputs: Map<number, RequestOutput>;
  lastTools: LiveItem[];
  controller: AbortController;
  retryTimer?: number;
  retries: number;
  error?: unknown;
}

export function subscription(
  messageId: string,
  target: ChatTarget,
  draft?: string,
  attachments: ChatAttachment[] = [],
): Subscription {
  const hasUser = Boolean(draft || attachments.length > 0);
  return {
    messageId,
    target,
    draft,
    user: hasUser
      ? { $typeName: 'memoh.agentsession.v1.ChatUserMessage', messageId, text: draft?.trim() ?? '', attachments }
      : undefined,
    accepted: !hasUser,
    afterOffset: '',
    outputs: new Map(),
    lastTools: emptyLiveItems,
    controller: new AbortController(),
    retries: 0,
  };
}

interface LiveTurn extends Pick<Subscription, 'messageId' | 'target' | 'accepted' | 'failureNotice' | 'configuring'> {
  user?: ChatUserMessage;
  items: LiveItem[];
  tools: LiveItem[];
  phase: string;
}

export function preview(turn: Subscription, phase: string): LiveTurn {
  const { messageId, target, user, accepted, outputs } = turn;
  const items: LiveItem[] = [];
  const toolItems: LiveItem[] = [];
  let toolsChanged = false;
  let through = 0n;
  // Requests run sequentially. Reasoning and text within one request share
  // native indices; tools follow the response in settlement order.
  for (const [request, { reasoning, text, tools, commitIndex, base }] of outputs) {
    if (base > through) through = base;
    const drafts: { index: bigint; kind: 'reasoning' | 'text'; value: string }[] = [];
    for (const [index, value] of reasoning) {
      if (value.trim()) drafts.push({ index, kind: 'reasoning', value });
    }
    for (const [index, value] of text) {
      if (value.trim()) drafts.push({ index, kind: 'text', value });
    }
    drafts.sort((a, b) =>
      a.index < b.index ? -1 : a.index > b.index ? 1 : a.kind === b.kind ? 0 : a.kind === 'reasoning' ? -1 : 1,
    );
    for (const { index, kind, value } of drafts) {
      items.push(
        kind === 'reasoning'
          ? {
              key: `reasoning:${messageId}:${request}:${index}`,
              through,
              commitIndex,
              content: { case: 'reasoningText', value },
            }
          : {
              key: `reply:${messageId}:${request}:${index}`,
              through,
              commitIndex,
              content: { case: 'preview', value },
            },
      );
    }
    // A receipt advances later requests, never a sibling or a missing earlier marker.
    let next = commitIndex && commitIndex > through ? commitIndex : through;
    for (const tool of tools.values()) {
      const commit = tool.commitIndex || commitIndex;
      let row = turn.lastTools[toolItems.length];
      if (
        !row ||
        row.key !== tool.key ||
        row.content !== tool.content ||
        row.commitIndex !== commit ||
        row.through !== through
      ) {
        toolsChanged = true;
        row = { ...tool, through, commitIndex: commit };
      }
      items.push(row);
      toolItems.push(row);
      if (tool.commitIndex && tool.commitIndex > next) next = tool.commitIndex;
    }
    through = next;
  }
  const stableTools = !toolItems.length
    ? emptyLiveItems
    : !toolsChanged && toolItems.length === turn.lastTools.length
      ? turn.lastTools
      : toolItems;
  turn.lastTools = stableTools;
  return {
    messageId,
    target,
    accepted,
    configuring: turn.configuring,
    failureNotice: turn.failureNotice,
    phase,
    user,
    items,
    tools: stableTools,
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
    case 'textDelta':
    case 'reasoningDelta': {
      let output = turn.outputs.get(requestIndex);
      if (!output) {
        output = { base: 0n, reasoning: new Map(), text: new Map(), tools: new Map() };
        turn.outputs.set(requestIndex, output);
      }
      if (event.case === 'requestCommitIndex') {
        output.commitIndex = event.value;
        phase = 'streaming';
      } else if (event.case === 'tool') {
        const key = `tool:${event.value.instanceId}`;
        output.tools.set(key, { key, content: event, commitIndex: update.toolCommitIndex });
        phase = 'executing';
      } else if (event.value) {
        // Resume, progress, compaction and retries may advance history without
        // a preview marker. The dispatch head already includes those commits.
        if (update.requestBaseCommitIndex > output.base) output.base = update.requestBaseCommitIndex;
        const target = event.case === 'reasoningDelta' ? output.reasoning : output.text;
        target.set(outputIndex, (target.get(outputIndex) ?? '') + event.value);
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
function replayHead(head: ConversationView, messageId: string) {
  let through = head.headCommitIndex;
  for (let i = head.items.length - 1; i >= 0 && through > 0n; i--) {
    const { pos, content } = head.items[i];
    if (!pos) continue;
    if (pos.commitIndex !== through || content.case !== 'user') break;
    if (content.value.messageId === messageId) return 0n;
    through--;
  }
  return through;
}

type PreviewGate = { through: bigint; replay: bigint; hideUncommitted: boolean };

type LiveEvidence = {
  pending: Map<string, ChatUserMessage>;
  livePending: boolean;
  gate?: PreviewGate;
  showNotice: boolean;
};

const emptyPending = new Map<string, ChatUserMessage>();
const emptyEvidence: LiveEvidence = { pending: emptyPending, livePending: false, showNotice: false };

function visiblePreviewRow(row: LiveItem, gate: PreviewGate) {
  if (row.commitIndex !== undefined) return row.commitIndex > gate.through;
  return !gate.hideUncommitted && gate.replay <= row.through;
}

function deriveLiveEvidence(
  saved: SavedRows,
  head: ConversationView | null | undefined,
  liveMessageId: string | undefined,
  liveUser: ChatUserMessage | undefined,
  liveFailure: string | undefined,
): LiveEvidence {
  if (!liveMessageId && !head?.pending.length) return emptyEvidence;
  const pending = head?.pending.length
    ? new Map(head.pending.map((user) => [user.messageId, user]))
    : new Map<string, ChatUserMessage>();
  const queued = !!liveMessageId && pending.has(liveMessageId);
  // A paged head can omit the original user row while the subscription is
  // still running. A receipt also retires an echo before the queue catches up.
  if (liveMessageId && liveUser && !queued && !(head?.nextBefore && head.activeMessageId === liveMessageId)) {
    pending.set(liveMessageId, liveUser);
  }
  if (pending.size) {
    const recorded = head?.recordedMessageIds.length ? new Set(head.recordedMessageIds) : undefined;
    for (const id of pending.keys()) {
      if (recorded?.has(id) || saved.users.has(id)) pending.delete(id);
    }
  }
  const livePending = !!liveMessageId && pending.has(liveMessageId);
  // The fixed head covers entire commit groups, including invisible items,
  // folded work and earlier pages. An outcome does not close the subscription.
  const gate =
    liveMessageId && (livePending || activeMessage(head) === liveMessageId)
      ? {
          through: head?.headCommitIndex ?? 0n,
          replay: head && !(queued && livePending) ? replayHead(head, liveMessageId) : 0n,
          hideUncommitted: liveFailure !== undefined,
        }
      : undefined;
  const anchor = liveMessageId ? (saved.users.get(liveMessageId) ?? -1) : -1;
  const showNotice = !!liveFailure && (saved.notices.get(liveFailure) ?? -1) <= anchor;
  if (!pending.size && !gate && !showNotice) return emptyEvidence;
  return { pending: pending.size ? pending : emptyPending, livePending, gate, showNotice };
}

function stableRows(saved: SavedRows, evidence: LiveEvidence, liveTools: LiveItem[]): ChatRow[] {
  const { gate } = evidence;
  if (!gate || !liveTools.length) return saved.rows;
  let next: ChatRow[] | undefined;
  for (const row of liveTools) {
    if (row.content.case !== 'tool' || !row.content.value.resultJson || !visiblePreviewRow(row, gate)) continue;
    const index = saved.tools.get(row.content.value.instanceId);
    if (index === undefined || saved.rows[index].key !== row.key) continue;
    if (!next) next = saved.rows.slice();
    next[index] = row;
  }
  return next ?? saved.rows;
}

function tailRows(saved: SavedRows, evidence: LiveEvidence, live: LiveTurn | null): ChatRow[] {
  const { pending, livePending, gate, showNotice } = evidence;
  if (!pending.size && !(live && gate) && !showNotice) return emptyRows;
  const items: ChatRow[] = [];
  let tailTools: Map<string, number> | undefined;
  function appendPreview(turn: LiveTurn, previewGate: PreviewGate) {
    for (const row of turn.items) {
      if (!visiblePreviewRow(row, previewGate)) continue;
      if (row.content.case === 'tool') {
        const id = row.content.value.instanceId;
        if (saved.tools.has(id)) continue;
        const tailIndex = tailTools?.get(id);
        if (tailIndex !== undefined) {
          if (row.content.value.resultJson && items[tailIndex].key === row.key) items[tailIndex] = row;
          continue;
        }
        (tailTools ??= new Map()).set(id, items.length);
      }
      items.push(row);
    }
  }
  if (live && gate && !livePending) appendPreview(live, gate);
  for (const [messageId, user] of pending) {
    items.push({ key: `user:${messageId}`, content: { case: 'user', value: user } });
    if (live && gate && live.messageId === messageId) appendPreview(live, gate);
  }
  if (live?.failureNotice && showNotice) {
    items.push({ key: `notice:${live.messageId}`, content: { case: 'failureNotice', value: live.failureNotice } });
  }
  return items.length ? items : emptyRows;
}

export function transcript(rows: ChatRow[], head: ConversationView | null | undefined, live: LiveTurn | null) {
  if (!live && !head?.pending.length) return rows;
  const saved = indexSavedRows(rows);
  const evidence = deriveLiveEvidence(saved, head, live?.messageId, live?.user, live?.failureNotice);
  const stable = stableRows(saved, evidence, live?.tools ?? emptyLiveItems);
  const tail = tailRows(saved, evidence, live);
  return tail.length ? [...stable, ...tail] : stable;
}

const unknownAdmission = new Set<ApiErrorKind>(['network', 'timeout', 'dependency', 'internal', 'canceled']);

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
  kind?: ControlKind;
  result?: ControlResult;
};

type StopTarget =
  | { kind: 'message'; key: string; messageId: string }
  | { kind: 'turn'; key: string; revertClock: bigint; turnClock: bigint };

// Queue state describes what can run next. Only a matching durable row or
// receipt confirms an input, including one that has already left the page.
function recordedInput(head: ConversationView | null | undefined, messageId: string) {
  return (
    head?.recordedMessageIds.includes(messageId) ||
    head?.items.some(
      ({ content }) =>
        (content.case === 'user' || content.case === 'answeredAsk') && content.value.messageId === messageId,
    )
  );
}

const emptyPendingAsks: PendingAsk[] = [];

export interface AskAnswerSubmission {
  askId: bigint;
  expectedRevertClock: bigint;
  answers: Record<string, QuestionAnswer>;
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
  onFirstSend: (text: string) => () => boolean,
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
  const [sentVersion, setSentVersion] = useState(0);
  const { queryKey, reload, missing, ...chatHistory } = useChatHistory(session, active, directoryItem, () =>
    drafts.get(conversationId)?.unconfirmed.map(({ messageId }) => messageId),
  );
  const { history } = chatHistory;
  const revoked =
    chatHistory.accessLost || (!!history.data && history.data.revertClock < (chatHistory.revisionFloor ?? 0n));
  const saved = revoked ? undefined : history.data;
  const watchId = activeMessage(saved);
  const pendingControl = receipts.find((entry) => !entry.result || entry.result.status === 'unconfirmed');
  const unconfirmed = pendingControl?.result?.status === 'unconfirmed';
  const controlId = unconfirmed ? undefined : pendingControl?.messageId;
  const readBack = history.isSuccess && history.fetchStatus === 'idle' && history.isFetchedAfterMount;
  const canAppend = !!saved?.turnOpen && saved.canAppend;
  const failedStart = !session.listed && initializationFailed(saved) && !live && readBack && drafts.has(conversationId);
  const waitingTurn = isWaitingTurn(saved);
  // System work can have a phase and a clock without a customer message ID.
  const ownerlessTurn = !!saved?.turnOpen && !watchId && !pendingControl && !live?.configuring;
  const systemTurn = ownerlessTurn && !!saved.phase && saved.phase !== 'failed' && saved.turnClock > 0n;
  const unknownTurn = ownerlessTurn && !systemTurn;
  const indexed = useMemo(() => indexSavedRows(savedRows(saved?.items)), [saved?.items]);
  const liveMessageId = live?.messageId;
  const liveUser = live?.user;
  const liveFailure = live?.failureNotice;
  const liveTools = live?.tools ?? emptyLiveItems;
  const evidence = useMemo(
    () => deriveLiveEvidence(indexed, saved, liveMessageId, liveUser, liveFailure),
    [indexed, liveFailure, liveMessageId, liveUser, saved],
  );
  const stableItems = useMemo(() => stableRows(indexed, evidence, liveTools), [evidence, indexed, liveTools]);
  const tailItems = useMemo(() => tailRows(indexed, evidence, live), [evidence, indexed, live]);
  const readItems = useMemo(() => {
    let merged: ChatRow[] | undefined;
    return () => (tailItems.length ? (merged ??= [...stableItems, ...tailItems]) : stableItems);
  }, [stableItems, tailItems]);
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
    if (live?.phase === 'retained' && history.fetchStatus === 'idle') void refresh('background');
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

  function release(turn: Subscription, receipt?: ControlResult) {
    if (active.current !== turn) return;
    window.clearTimeout(turn.retryTimer);
    if (turn.configuring) {
      if (receipt?.status !== 'unconfirmed') storeId(controlKey, null, turn.messageId);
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
        const stream = chatStreamClient.watchTurn(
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
    // A configuration watch can also be reattached by a manual retry.
    await settle(turn, turn.configuring ? 'manual' : 'background');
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
    if (revoked || !history.isSuccess || history.fetchStatus !== 'idle') return;
    if (phase === 'retained') resumeReadback();
    else if ((controlId || watchId) && !phase) attach();
  }, [revoked, history.isSuccess, history.fetchStatus, watchId, controlId, phase]);

  // The query can advance between rendering a choice and acting on it.
  function matchesHistory(intent: 'submit' | 'recover') {
    const state = client.getQueryState(queryKey);
    if (state?.data !== saved || state?.status === 'error') return false;
    if (intent === 'submit' && !saved) return true;
    return state?.status === 'success' && state.fetchStatus === 'idle' && (intent !== 'submit' || !state.isInvalidated);
  }

  function confirmSettings() {
    if (!unconfirmed || !pendingControl || active.current || !boundSignal()) return;
    if (!saved || saved.turnOpen || !matchesHistory('recover')) return;
    // Acknowledge the displayed settings, not success of the missing command.
    storeId(controlKey, null, pendingControl.messageId);
    setReceipts((list) => list.filter((entry) => entry !== pendingControl));
  }

  // Automatic and manual readback settle the same submission. A failed read is
  // not a rejection: keep the preview and never offer an unverified resend.
  async function refresh(source: 'manual' | 'background' = 'manual') {
    const turn = active.current;
    if (!boundSignal()) return;
    if (submission.isError) submission.reset();
    if (!turn && unconfirmed && pendingControl && saved && history.isSuccess) {
      // Reattach to the original ID. Settlement reads the current settings again.
      setReceipts((list) => list.map((entry) => (entry === pendingControl ? { ...entry, result: undefined } : entry)));
      return;
    }
    if (turn && live?.phase === 'retained') await settle(turn, source);
    else {
      const seq = stopSeq.current;
      const result = await reload(source);
      if (
        boundSignal() &&
        stopSeq.current === seq &&
        result.isSuccess &&
        stop.variables?.kind === 'turn' &&
        (stop.isSuccess || stop.isError) &&
        result.data?.phase !== 'cancelling'
      ) {
        stop.reset();
      }
    }
  }

  async function settle(turn: Subscription, source: 'manual' | 'background') {
    setLive((value) => value && { ...value, phase: 'syncing' });
    const result = await reload(source);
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
        ? (queued || turn.retries < 2) && retryStream(turn.retries, turn.error)
        : queued || turn.controller.signal.aborted;
      if (retry) {
        turn.accepted ||= queued;
        return reconnect(turn, head?.phase || 'running');
      }
    }
    if (queued || receipt.status !== 'unconfirmed') historyOnly.current = messageId;
    if (!turn.configuring && !recorded && turn.error && receipt.status !== 'unconfirmed') {
      resolveDraft(messageId, { error: turn.error });
    }
    release(turn, receipt);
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
        const { kind, code, metadata, status } = parseApiError(error);
        const needsReceipt = action.case !== 'input' || expectedTurnClock === 0n;
        if (needsReceipt && isUnauthenticatedError(error)) throw error;
        if (metadata.admitted_conversation_id === conversationId && metadata.admitted_message_id === messageId) {
          return { admitted: true, dispatchId: messageId };
        }
        const partial = 'admitted_conversation_id' in metadata || 'admitted_message_id' in metadata;
        if (needsReceipt && (partial || status < 400 || status >= 500 || status === 408)) return { admitted: false };
        if (code === 'agentcore.wakeup_enqueue_failed' || unknownAdmission.has(kind)) return { admitted: false };
        throw error;
      }
    },
  });

  const stopId = revoked ? '' : watchId || (live?.accepted && live.phase !== 'syncing' ? live.messageId : '');
  const stopTarget: StopTarget | null = stopId
    ? { kind: 'message', key: `msg:${stopId}`, messageId: stopId }
    : !live && !submission.isPending && (waitingTurn || systemTurn) && saved && saved.turnClock > 0n
      ? {
          kind: 'turn',
          key: `turn:${saved.revertClock}:${saved.turnClock}`,
          revertClock: saved.revertClock,
          turnClock: saved.turnClock,
        }
      : null;
  const stopSeq = useRef(0);
  const stop = useMutation({
    gcTime: 0,
    retry: false,
    networkMode: 'always',
    mutationFn: async (target: StopTarget) => {
      const signal = boundSignal();
      if (!signal) return;
      await readForTenant(session, signal, (options) =>
        chatClient.stopTurn(
          target.kind === 'message'
            ? { conversationId: session.conversationId, messageId: target.messageId }
            : {
                conversationId: session.conversationId,
                targetTurn: { revertClock: target.revertClock, turnClock: target.turnClock },
              },
          options,
        ),
      );
    },
    onMutate: () => ++stopSeq.current,
    onSettled: async (_data, error, target, seq) => {
      if (!boundSignal()) return;
      // Publish errors immediately. Only a clock-targeted stop needs the refreshed phase to release its lock.
      const read = reload();
      if (error || target.kind === 'message') return;
      const result = await read;
      if (boundSignal() && stopSeq.current === seq && result.isSuccess) stop.reset();
    },
  });
  const stopKey = stopTarget?.key ?? '';
  const sameStop = !!stopTarget && stop.variables?.key === stopKey;
  const byTurn = stopTarget?.kind === 'turn';
  const cancelling = (byTurn || !!watchId) && saved?.phase === 'cancelling';
  const dispatched = sameStop && (stop.isPending || stop.isSuccess);
  const stopping = cancelling || dispatched;
  const stopError = sameStop && stop.isError ? stop.error : null;
  const stopDisabled = byTurn
    ? stopping || (!!stopError && !readBack)
    : dispatched || ((cancelling || !!stopError) && (!readBack || (!!saved && !watchId)));
  const clickableStop = useRef('');
  useLayoutEffect(() => {
    clickableStop.current = stopDisabled ? '' : stopKey;
    return () => {
      clickableStop.current = '';
    };
  });
  function stopTurn() {
    if (!stopTarget || stopDisabled || !boundSignal() || clickableStop.current !== stopKey) return;
    // Consume the click before mutation observers publish their pending state.
    clickableStop.current = '';
    stop.mutate(stopTarget);
  }
  // A resume watch outlives admission. Once the server acknowledges this exact
  // owner, keep watching its output without locking the composer until Finish.
  const controlOwnsTurn = canAppend && !!watchId && controlId === watchId;
  const busy =
    revoked ||
    stopping ||
    submission.isPending ||
    (!!pendingControl && !controlOwnsTurn) ||
    ((!!saved?.turnOpen || !!live) && !canAppend) ||
    (!!live && live.messageId !== watchId) ||
    (!!saved && !readBack) ||
    history.isError ||
    history.isPaused ||
    (saved?.turnClock === 0n && !failedStart) ||
    (!!live && (!saved?.turnClock || live.phase === 'syncing' || live.phase === 'retained')) ||
    (session.resume && !saved && !missing);

  function canJoinTurn() {
    const stream = active.current;
    return canAppend && (!stream || (stream.messageId === watchId && (!stream.configuring || controlOwnsTurn)));
  }

  async function submit(action: ChatAction, target: ChatTarget): Promise<void> {
    const binding = boundSignal();
    if (!onlineManager.isOnline()) return;
    const isControl = action.case !== 'input';
    const allowLiveConfig = action.case === 'config' && !!saved?.turnOpen && !!saved.turnClock;
    if (submitting.current || !binding) return;
    if (allowLiveConfig) {
      if (revoked || stopping || submission.isPending || !!pendingControl || history.isError || history.isPaused)
        return;
    } else {
      if (busy || !matchesHistory('submit')) return;
    }
    const configuring = isControl;
    const append = !!saved?.turnOpen;
    if (append) {
      if (allowLiveConfig) {
        if (active.current?.configuring) return;
      } else if (configuring || !saved.turnClock || !canJoinTurn()) return;
    } else if (active.current) return;

    const controller = new AbortController();
    submitting.current = controller;
    const signal = AbortSignal.any([binding, controller.signal]);
    const messageId = newChatId();
    // Joined inputs share the owner's output and cursor. Only a new owner or
    // an independent control needs a subscription of its own.
    const inputAttachments = action.case === 'input' ? (action.value.attachments ?? []) : [];
    const turn = append
      ? null
      : subscription(
          messageId,
          target,
          configuring ? undefined : draft,
          configuring ? [] : (inputAttachments as ChatAttachment[]),
        );
    if (turn) {
      turn.configuring = configuring;
      turn.accepted = false;
      active.current = turn;
      setLive(preview(turn, 'submitting'));
    }
    let rejectFirst: (() => boolean) | undefined;
    if (configuring) {
      if (!append) storeId(controlKey, messageId);
    } else {
      const firstLabel = draft.trim() || inputAttachments[0]?.name || '[attachment]';
      if (!saved) rejectFirst = onFirstSend(firstLabel);
      setSentVersion((version) => version + 1);
      const pending = drafts.get(conversationId)?.unconfirmed ?? [];
      saveInput({ draft: '', unconfirmed: [...pending, { messageId, draft }] });
      if (saved && !append) rememberSession(session);
    }

    const result = await submission
      .mutateAsync({ action, messageId, expectedTurnClock: saved?.turnClock ?? 0n, signal })
      .catch((error: unknown) => ({ error }));
    if (submitting.current !== controller) return;
    submitting.current = null;
    if (binding.aborted || !currentTenant(session) || (turn && !current(turn))) return;
    if ('error' in result) {
      const { error } = result;
      const signedOut = isUnauthenticatedError(error);
      if (configuring && signedOut) return;
      if (!configuring) resolveDraft(messageId, { error });
      if (turn) release(turn);
      if (!signedOut && !rejectFirst?.()) void reload();
      return;
    }
    const { admitted } = result;
    if (configuring) {
      const extra = action.case === 'config' ? {} : { kind: action.case };
      setReceipts((list) => [
        ...list,
        append
          ? { messageId, admitted, ...extra, result: admitted ? { status: 'completed' } : undefined }
          : { messageId, admitted, ...extra },
      ]);
    } else resolveDraft(messageId, { admitted });
    if (admitted) {
      const parentId = saved?.parentConversationId?.trim();
      if (!saved) {
        invalidateConversationDirectory(client, session);
      } else if (parentId) {
        invalidateSubagentDirectory(client, session, parentId);
      }
    }
    void reload();
    if (turn) {
      turn.accepted = admitted;
      setLive(preview(turn, admitted ? 'queued' : 'reconnecting'));
      void listen(turn);
    }
  }

  async function send(target: ChatTarget, workspace?: ChatWorkspace, attachments: ChatAttachment[] = []) {
    if (session.resume && !saved?.turnClock) return;
    const isAcpTarget = target.acpConfigOverrides !== undefined;
    if (
      (!draft.trim() && attachments.length === 0) ||
      !target.providerId ||
      (!isAcpTarget && !(saved ? target.model : target.model.trim()))
    )
      return;
    const initial = saved ? {} : { ...target, ...workspace };
    await submit(
      { case: 'input', value: { text: draft.trim(), ...(attachments.length > 0 ? { attachments } : {}), ...initial } },
      target,
    );
  }

  async function submitControl(action: ChatControlAction) {
    if (!saved?.turnClock) return;
    return submit(action, { providerId: saved.providerId, model: saved.model });
  }

  const [cancellingPendingId, setCancellingPendingId] = useState<string | null>(null);
  const [historyActionPending, setHistoryActionPending] = useState(false);
  const [historyActionError, setHistoryActionError] = useState<unknown>(null);

  async function cancelPendingInput(messageId: string): Promise<boolean> {
    const signal = boundSignal();
    if (!signal || !messageId || cancellingPendingId) return false;
    setCancellingPendingId(messageId);
    setHistoryActionError(null);
    try {
      const res = await readForTenant(session, signal, (options) =>
        chatClient.cancelPendingInput({ conversationId, messageId }, options),
      );
      void reload();
      return res.removed;
    } catch (error) {
      if (!signal.aborted && currentTenant(session)) setHistoryActionError(error);
      return false;
    } finally {
      setCancellingPendingId((currentId) => (currentId === messageId ? null : currentId));
    }
  }

  async function revertConversation(targetCommitIndex: bigint, resume: boolean): Promise<boolean> {
    const signal = boundSignal();
    if (!signal || !saved?.turnClock || saved.turnOpen || waitingTurn || historyActionPending) return false;
    setHistoryActionPending(true);
    setHistoryActionError(null);
    try {
      await readForTenant(session, signal, (options) =>
        chatClient.revertConversation(
          {
            conversationId,
            expectedRevertClock: saved.revertClock,
            targetCommitIndex,
            resume,
          },
          options,
        ),
      );
      chatHistory.onWorkConflict(saved.revertClock);
      invalidateConversationDirectory(client, session);
      return true;
    } catch (error) {
      if (!signal.aborted && currentTenant(session)) setHistoryActionError(error);
      return false;
    } finally {
      setHistoryActionPending(false);
    }
  }

  async function forkConversation(targetCommitIndex?: bigint): Promise<string | null> {
    const signal = boundSignal();
    if (!signal || !saved?.turnClock || saved.turnOpen || waitingTurn || historyActionPending) return null;
    setHistoryActionPending(true);
    setHistoryActionError(null);
    try {
      const targetConversationId = newChatId();
      const res = await readForTenant(session, signal, (options) =>
        chatClient.forkConversation(
          {
            conversationId,
            targetConversationId,
            expectedRevertClock: saved.revertClock,
            ...(targetCommitIndex !== undefined ? { targetCommitIndex } : {}),
          },
          options,
        ),
      );
      invalidateConversationDirectory(client, session);
      return res.conversationId || targetConversationId;
    } catch (error) {
      if (!signal.aborted && currentTenant(session)) setHistoryActionError(error);
      return null;
    } finally {
      setHistoryActionPending(false);
    }
  }

  const canResume =
    !!saved &&
    saved.turnClock > 0n &&
    !saved.turnOpen &&
    !waitingTurn &&
    saved.stage !== '' &&
    saved.stage !== 'empty' &&
    saved.stage !== 'await_pending';

  const canCompact =
    !!saved &&
    saved.turnClock > 0n &&
    !saved.turnOpen &&
    !waitingTurn &&
    saved.stage !== '' &&
    saved.stage !== 'empty' &&
    saved.stage !== 'tool_pending' &&
    saved.stage !== 'await_pending';

  const tenantId = session.tenantId;
  const userId = session.userId;
  const parentConversationId = saved?.parentConversationId?.trim() ?? '';
  const isSubagent = saved?.sessionType === 'subagent' || !!parentConversationId;
  const subagentStateRef = useRef<{ key: string; sig: string }>({ key: '', sig: '' });
  const subagentStateSig =
    saved && parentConversationId
      ? `${saved.revertClock}:${saved.turnClock}:${saved.turnOpen}:${waitingTurn}:${saved.outcome}:${saved.pendingAsks?.length ?? 0}`
      : '';
  useEffect(() => {
    if (!parentConversationId || !subagentStateSig || !currentTenant({ tenantId, userId })) return;
    const prev = subagentStateRef.current;
    if (prev.key !== controlKey) {
      subagentStateRef.current = { key: controlKey, sig: subagentStateSig };
      return;
    }
    if (prev.sig === subagentStateSig) return;
    subagentStateRef.current = { key: controlKey, sig: subagentStateSig };
    invalidateSubagentDirectory(client, { tenantId, userId }, parentConversationId);
  }, [client, controlKey, parentConversationId, subagentStateSig, tenantId, userId]);
  const canAnswerAsk = !isSubagent && !busy && !!saved?.turnClock;

  async function submitAskResponse(input: AskAnswerSubmission): Promise<void> {
    const binding = boundSignal();
    if (!onlineManager.isOnline()) throw new Error('Offline');
    if (!canAnswerAsk || submitting.current || !binding || !matchesHistory('submit')) {
      throw new Error('Cannot submit form in the current session state');
    }
    const append = !!saved.turnOpen;
    if (append) {
      if (!canJoinTurn()) {
        throw new Error('Cannot submit form while another operation is active');
      }
    } else if (active.current) {
      throw new Error('Cannot submit form while another turn is active');
    }

    const controller = new AbortController();
    submitting.current = controller;
    const signal = AbortSignal.any([binding, controller.signal]);
    const messageId = newChatId();
    const target = { providerId: saved.providerId, model: saved.model };
    const turn = append ? null : subscription(messageId, target);
    if (turn) {
      turn.accepted = false;
      active.current = turn;
      setLive(preview(turn, 'submitting'));
    }
    setSentVersion((version) => version + 1);
    if (!append) rememberSession(session);

    try {
      let admitted = false;
      try {
        const admission = await readForTenant(session, signal, (options) =>
          chatClient.submitControl(
            {
              conversationId,
              messageId,
              expectedTurnClock: saved.turnClock,
              action: {
                case: 'submitAskResponse',
                value: {
                  askId: input.askId,
                  expectedRevertClock: input.expectedRevertClock,
                  answers: input.answers,
                },
              },
            },
            options,
          ),
        );
        admitted = admission.conversationId === conversationId && admission.messageId === messageId;
        if (!admitted) throw new Error('Unexpected form admission');
      } catch (error) {
        const { metadata } = parseApiError(error);
        if (metadata.admitted_conversation_id === conversationId && metadata.admitted_message_id === messageId) {
          admitted = true;
        } else {
          throw error;
        }
      }

      if (submitting.current !== controller) return;
      submitting.current = null;
      if (binding.aborted || !currentTenant(session) || (turn && !current(turn))) return;
      void reload();
      if (turn) {
        turn.accepted = admitted;
        setLive(preview(turn, admitted ? 'queued' : 'reconnecting'));
        void listen(turn);
      }
    } catch (error) {
      if (submitting.current === controller) submitting.current = null;
      if (turn && active.current === turn) release(turn);
      if (!isUnauthenticatedError(error) && !binding.aborted && currentTenant(session)) {
        void reload();
      }
      throw error;
    }
  }

  const local = !session.resume && !saved;
  const pendingInputs = drafts.get(conversationId)?.unconfirmed;
  const previous = !submission.isPending
    ? pendingInputs?.findLast(({ messageId, error }) =>
        local ? !!error : readBack && messageId !== live?.messageId && !hasMessage(saved, messageId),
      )
    : undefined;
  const dispatchId = submission.data?.dispatchId;
  const awaitingDispatch =
    dispatchId &&
    (dispatchId === controlId ||
      pendingInputs?.some(
        ({ messageId, error }) => messageId === dispatchId && !error && !recordedInput(saved, messageId),
      ));
  const controlErrorId =
    submission.isError && submission.variables.action.case !== 'input' ? submission.variables.messageId : undefined;
  return {
    ...chatHistory,
    refresh,
    reload,
    controlErrorId,
    controlError: awaitingDispatch ? ('dispatch' as const) : controlErrorId ? submission.error : null,
    dismissControlError: submission.reset,
    receipts: unconfirmed ? receipts.filter((entry) => entry !== pendingControl) : receipts,
    unconfirmed: unconfirmed && !live?.configuring,
    unknownTurn,
    waitingTurn,
    systemTurn,
    confirmSettings,
    dismissReceipt: (id: string) => setReceipts((list) => list.filter((entry) => entry.messageId !== id)),
    submitControl,
    canResume,
    canCompact,
    cancelPendingInput,
    cancellingPendingId,
    revertConversation,
    forkConversation,
    historyActionPending,
    historyActionError,
    dismissHistoryActionError: () => setHistoryActionError(null),
    submitAskResponse,
    pendingAsks: saved?.pendingAsks ?? emptyPendingAsks,
    isSubagent,
    canAnswerAsk,
    appending:
      submission.isPending &&
      submission.variables.action.case === 'input' &&
      submission.variables.messageId !== live?.messageId,
    stableItems,
    tailItems,
    sentVersion,
    get items(): ChatRow[] {
      return readItems();
    },
    live,
    busy,
    missing: (missing && !live) || failedStart,
    draft,
    setDraft,
    recoverable: previous?.draft ?? '',
    restore: () => {
      if (!previous || busy || !boundSignal()) return;
      const input = drafts.get(conversationId);
      if (!input || input.draft || !input.unconfirmed.includes(previous)) return;
      if (!local && (!matchesHistory('recover') || hasMessage(saved, previous.messageId))) return;
      saveInput({ draft: previous.draft, unconfirmed: input.unconfirmed.filter((entry) => entry !== previous) });
    },
    send,
    stop: stopTarget ? stopTurn : undefined,
    stopId: stopId || stopKey,
    stopDisabled,
    stopping,
    stopError,
    turnError: previous?.error,
  };
}
