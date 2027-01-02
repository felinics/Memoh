import {
  ChatOutcome,
  apiRetryDelay,
  parseApiError,
  shouldRetryApiError,
  type ChatPosition,
  type ConversationState,
  type GetConversationRequest,
  type GetConversationResponse,
  type ObservedSettings,
} from '@memoh/api-sdk'
import {
  onlineManager,
  useQuery,
  useQueryClient,
  type QueryKey,
  type QueryObserverResult,
} from '@tanstack/react-query'
import { useEffect, useEffectEvent, useLayoutEffect, useMemo, useRef, useState, type RefObject } from 'react'

export interface ChatSession {
  tenantId: string;
  userId: string;
  conversationId: string;
  resume: boolean;
  directoryItem?: Pick<TeamSessionItem['session'], 'turnClock' | 'turnOpen' | 'title'>;
}

type Principal = Pick<ChatSession, 'tenantId' | 'userId'>;

import { chatClient, chatStreamClient, observationClient, getCurrentTeamId } from '../v2'
import { sessionKeys, type TeamSessionItem } from './sessions.queries'
import { currentWorkspaceSessionKey, workspaceSessionKey } from '../account/workspace-session'
export { chatClient }

export function chatOptions({ tenantId }: Principal, signal: AbortSignal) {
  return { signal, headers: { 'X-Memoh-Tenant-ID': tenantId } }
}

export function currentTenant({ tenantId, userId }: Principal) {
  return !!userId && !!tenantId && getCurrentTeamId() === tenantId && currentWorkspaceSessionKey() === workspaceSessionKey(userId, tenantId)
}

export function earlier(a: ChatPosition, b: ChatPosition) {
  return a.commitIndex < b.commitIndex || (a.commitIndex === b.commitIndex && a.partIndex < b.partIndex)
}

type WindowData = Pick<GetConversationResponse, 'items' | 'nextBefore' | 'recordedMessageIds' | 'pendingAsks'>;
type Clocks = Pick<ConversationState, 'revertClock' | 'headCommitIndex' | 'turnClock'>;
export type ConversationView = WindowData &
  Clocks &
  Pick<ConversationState, 'turnOpen' | 'activeMessageId' | 'pending' | 'phase' | 'canAppend' | 'errorCode'> &
  Pick<ConversationState, 'latestUsage' | 'title' | 'stage' | 'sessionType' | 'parentConversationId'> &
  Pick<ObservedSettings, 'providerId' | 'model'> &
  Partial<Pick<ConversationState, 'pendingTools'>> &
  Partial<Pick<ObservedSettings, 'reasoningEffort' | 'serviceTier' | 'thinkingBudgetTokens' | 'workspaceId' | 'workingDirectory' | 'protocol'>>;
type Conversation = ConversationView | null;

function project(state: ConversationState, { items, nextBefore, recordedMessageIds, pendingAsks }: WindowData): ConversationView {
  const { settings, outcome, errorCode } = state
  return {
    items,
    nextBefore,
    recordedMessageIds,
    pendingAsks,
    title: state.title,
    stage: state.stage,
    sessionType: state.sessionType,
    parentConversationId: state.parentConversationId,
    revertClock: state.revertClock,
    headCommitIndex: state.headCommitIndex,
    turnClock: state.turnClock,
    turnOpen: state.turnOpen,
    activeMessageId: state.activeMessageId,
    pending: state.pending,
    pendingTools: state.pendingTools,
    phase: state.phase,
    canAppend: state.canAppend,
    latestUsage: state.latestUsage,
    providerId: settings?.providerId ?? '',
    model: settings?.model ?? '',
    protocol: settings?.protocol,
    workspaceId: settings?.workspaceId,
    workingDirectory: settings?.workingDirectory,
    reasoningEffort: settings?.reasoningEffort,
    serviceTier: settings?.serviceTier,
    thinkingBudgetTokens: settings?.thinkingBudgetTokens,
    // A terminal outcome already has its own row. Only show an independent error here.
    errorCode:
      !state.turnOpen && (outcome === ChatOutcome.UNSPECIFIED || errorCode === 'operation_failed') ? errorCode : '',
  }
}

function sameHead(a: Clocks, b: Clocks) {
  return a.revertClock === b.revertClock && a.headCommitIndex === b.headCommitIndex
}

type Activity = Clocks & Pick<ConversationState, 'activeMessageId' | 'turnOpen' | 'phase' | 'canAppend' | 'pending'>;

// A stop belongs to the owner, not the history position at which it was seen.
function keepStop<T extends Activity>(next: T, ...others: (Activity | null | undefined)[]): T {
  if (!next.activeMessageId || next.phase === 'cancelling' || next.phase === 'failed') return next
  const stopped = others.find(
    (other) =>
      other?.phase === 'cancelling' &&
      other.revertClock === next.revertClock &&
      other.activeMessageId === next.activeMessageId,
  )
  if (!stopped) return next
  // At the same head and turn, the stop supersedes the pre-stop queue.
  // Across heads, queued inputs may already have entered history.
  const pending = sameHead(next, stopped) && next.turnClock === stopped.turnClock ? stopped.pending : next.pending
  return { ...next, phase: 'cancelling', canAppend: false, pending }
}

// Ack and close can both change eligibility without moving the head. An idle
// snapshot can likewise precede admission or follow the owner's release.
function needsStateCheck(a: Activity, b: Activity, source: 'update' | 'check' = 'update') {
  if (!sameHead(a, b) || a.turnClock !== b.turnClock) return false
  if (a.activeMessageId !== b.activeMessageId || a.turnOpen !== b.turnOpen) return true
  // A delayed check must not erase an append observed since it started.
  if (source === 'check') {
    if (a.pending.length !== b.pending.length || a.pending.some((item, i) => item.messageId !== b.pending[i].messageId))
      return true
  }
  if (!a.activeMessageId) return (a.phase === 'failed') !== (b.phase === 'failed')
  return a.phase !== 'cancelling' && b.phase !== 'cancelling' && a.canAppend !== b.canAppend
}

function behind(a: Clocks, b: Clocks) {
  return (
    a.revertClock < b.revertClock ||
    a.turnClock < b.turnClock ||
    (a.revertClock === b.revertClock && a.headCommitIndex < b.headCommitIndex)
  )
}

export function initializationFailed(head: Conversation | undefined) {
  return head?.phase === 'failed' && head.turnClock === 0n
}

export function activeMessage(head: Conversation | undefined) {
  if (!head || initializationFailed(head)) return ''
  // A queued follow-up to a system turn has no stream of its own.
  return head.activeMessageId
}

// Check both ends of the request: a late 401 must not log out a new principal.
export async function readForTenant<T>(
  session: Principal,
  signal: AbortSignal,
  read: (options: ReturnType<typeof chatOptions>) => Promise<T>,
) {
  function checkSession() {
    signal.throwIfAborted()
    if (!currentTenant(session)) throw new DOMException('Chat session changed', 'AbortError')
  }
  checkSession()
  try {
    return await read(chatOptions(session, signal))
  } finally {
    checkSession()
  }
}

type Page = GetConversationResponse & { state: ConversationState };

async function page(
  session: ChatSession,
  signal: AbortSignal,
  selection: Partial<
    Pick<GetConversationRequest, 'before' | 'expectedRevertClock' | 'knownHeadCommitIndex' | 'checkMessageIds'>
  >,
): Promise<Page> {
  const { before } = selection
  const result = await readForTenant(session, signal, (options) =>
    chatClient.getConversation({ ...selection, conversationId: session.conversationId }, options),
  )
  const { state } = result
  if (state?.conversationId !== session.conversationId) throw new Error('Invalid conversation state')
  if (before && (result.unchanged || (result.nextBefore && !earlier(result.nextBefore, before)))) {
    throw new Error('Invalid conversation cursor')
  }
  if (result.unchanged || result.items.length || !result.nextBefore) return { ...result, state }
  // An empty visible page can still have an earlier raw anchor.
  const previous = await page(session, signal, { expectedRevertClock: state.revertClock, before: result.nextBefore })
  if (previous.state.revertClock !== state.revertClock) throw new Error('Conversation changed during paging')
  return { ...result, state, items: previous.items, nextBefore: previous.nextBefore }
}

// A page owns the work preceding its first raw anchor. Keep the raw cursor for
// paging, but replace the entire covered interval when joining visible rows.
function prepend(base: Pick<ConversationView, 'items' | 'nextBefore' | 'headCommitIndex'>, head: ConversationView) {
  const before = head.nextBefore
  if (!before || (base.nextBefore && !earlier(base.nextBefore, before))) return head
  const first = head.items[0]?.pos
  const start = first && earlier(first, before) ? first : before
  // Never bridge an unread gap. A disjoint new window can be paged back on demand.
  if (start.commitIndex > base.headCommitIndex) return head
  const prefix = base.items.filter(({ pos, content }) => {
    // Pending calls have no position and belong only to the latest head.
    const end = content.case === 'work' ? content.value.last : pos
    return end && earlier(end, start)
  })
  return { ...head, items: prefix.concat(head.items), nextBefore: base.nextBefore }
}

async function latest(
  session: ChatSession,
  signal: AbortSignal,
  saved: Conversation | undefined,
  completedClock?: bigint,
  checkMessageIds?: string[],
): Promise<Conversation> {
  let head: Page
  try {
    head = await page(session, signal, {
      expectedRevertClock: saved?.revertClock,
      knownHeadCommitIndex: saved?.headCommitIndex,
      checkMessageIds,
    })
  } catch (error) {
    const code = parseApiError(error).code
    // Only a read started before directory publication can miss admission.
    if (code === 'agentcore.session_not_found' && !saved?.turnClock && !completedClock) return null
    if (!saved || code !== 'agentcore.clock_conflict') throw error
    // A revert invalidates both the cursor and the conditional head.
    head = await page(session, signal, { checkMessageIds })
  }

  const { state, recordedMessageIds } = head
  if ((saved && behind(state, saved)) || state.turnClock < (completedClock ?? 0n)) {
    throw new Error('Conversation not yet available')
  }
  if (!head.unchanged) return project(state, head)
  if (!saved || !sameHead(saved, state)) throw new Error('Invalid chat head')
  return project(state, { items: saved.items, nextBefore: saved.nextBefore, recordedMessageIds, pendingAsks: head.pendingAsks })
}

function isView(value: unknown): value is ConversationView {
  return typeof value === 'object' && value !== null && 'headCommitIndex' in value && 'items' in value
}

// The stream owns any replacement received while a page was in flight. Merge
// at cache publication, not when the request resolves: an older page or an
// observation can still arrive between those two events.
function publish(base: unknown, incoming: unknown, observed?: ConversationState) {
  if (!isView(incoming)) return incoming
  if (observed && observed.revertClock > incoming.revertClock) return base ?? null
  const current =
    observed && sameHead(observed, incoming) && observed.turnClock >= incoming.turnClock
      ? project(observed, incoming)
      : incoming
  const head = keepStop(current, incoming, observed, isView(base) ? base : undefined)
  if (!isView(base)) return head
  if (head.revertClock !== base.revertClock) return behind(head, base) ? base : head
  let recordedMessageIds = head.recordedMessageIds.length ? head.recordedMessageIds : base.recordedMessageIds
  if (!sameHead(base, head)) {
    return behind(head, base) ? keepStop(base, head) : prepend(base, { ...head, recordedMessageIds })
  }
  // Conditional reads can check different IDs against the same snapshot.
  if (base.recordedMessageIds.length && recordedMessageIds !== base.recordedMessageIds) {
    recordedMessageIds = [...new Set([...base.recordedMessageIds, ...recordedMessageIds])]
  }
  // The observation may already have moved past this page. Its last matching
  // state is in the cache, but receipts and a longer prefix are still useful.
  const keepState =
    head.turnClock < base.turnClock || (observed && !sameHead(observed, head) && head.turnClock === base.turnClock)
  const { items, nextBefore } =
    head.nextBefore && (!base.nextBefore || earlier(base.nextBefore, head.nextBefore)) ? base : head
  return { ...(keepState ? keepStop(base, head) : head), items, nextBefore, recordedMessageIds }
}

type StateCheck = {
  signal: AbortSignal;
  request: Promise<ConversationState>;
  intervening?: Activity;
  trailing?: Promise<ConversationState>;
};

type RefreshSlot = {
  queryKey: QueryKey;
  observed?: ConversationState;
  checking?: StateCheck;
  reading?: {
    atStart?: ConversationState;
    trailing?: Promise<QueryObserverResult<Conversation>>;
    force?: boolean;
  };
  lastHead?: ConversationView;
};

class ObservationEnded extends Error {}

export function retryRead(attempt: number, error: unknown) {
  if (error instanceof ObservationEnded) return true
  const { code, kind, status } = parseApiError(error)
  if (code === 'rpc.canceled') return true
  if (kind === 'rate_limited') return shouldRetryApiError(attempt, error)
  if (status >= 400 && status < 500 && status !== 408) return false
  return kind === 'network' || kind === 'timeout' || kind === 'dependency' || shouldRetryApiError(attempt, error)
}

export function useChatHistory(
  session: ChatSession,
  pending: RefObject<{ completedClock?: bigint } | null>,
  unconfirmedIds?: () => string[] | undefined,
) {
  const { tenantId, userId, conversationId, resume, directoryItem } = session
  const client = useQueryClient()
  const queryKey = useMemo(
    () => ['v2', tenantId, 'chat', userId, conversationId],
    [tenantId, userId, conversationId],
  )
  const active = useRef<RefreshSlot | null>(null)
  useLayoutEffect(() => {
    active.current = { queryKey }
    return () => {
      active.current = null
    }
  }, [queryKey])
  function binding() {
    const slot = active.current
    return slot?.queryKey === queryKey ? slot : undefined
  }
  // First send promotes a draft to resume before admission. Only the receipt
  // or directory publication should start the first read for that binding.
  const [openedAsDraft] = useState(!resume)
  const cached = () => client.getQueryData<Conversation>(queryKey)
  const listed = !!directoryItem
  const [reconnecting, setReconnecting] = useState<QueryKey>()

  // A check covers only conflicts known at its start. The other reader can
  // publish meanwhile, or require one fresh sample behind the active request.
  async function checkState(slot: RefreshSlot, signal: AbortSignal): Promise<ConversationState> {
    const activeCheck = slot.checking
    if (activeCheck) {
      activeCheck.trailing ??= activeCheck.request
        .catch((error: unknown) => {
          // Only cancellation belongs to the other reader. Both queries must
          // apply their normal retry policy to a failed state read.
          if (!activeCheck.signal.aborted) throw error
        })
        .then(() => checkState(slot, signal))
      return activeCheck.trailing
    }
    const check: StateCheck = {
      signal,
      request: readForTenant(session, signal, async (options) => {
        const { state } = await observationClient.getConversationState({ conversationId }, options)
        if (state?.conversationId !== conversationId) throw new Error('Invalid conversation state')
        return state
      }),
    }
    slot.checking = check
    let state: ConversationState
    try {
      state = await check.request
    } finally {
      slot.checking = undefined
    }
    if (check.intervening && needsStateCheck(state, check.intervening, 'check')) {
      return check.trailing ?? checkState(slot, signal)
    }
    return state
  }

  const history = useQuery<Conversation>({
    queryKey,
    queryFn: async ({ signal }) => {
      const slot = binding()
      if (!slot) throw new DOMException('Chat session changed', 'AbortError')
      const atStart = slot.observed
      slot.reading = { atStart }
      const base = cached()
      const changed = base && atStart && atStart.revertClock > base.revertClock
      const view = await latest(
        session,
        signal,
        changed ? undefined : base,
        pending.current?.completedClock,
        unconfirmedIds?.(),
      )
      const during = slot.observed
      if (view && during && during !== atStart && needsStateCheck(view, during)) {
        const state = await checkState(slot, signal)
        if (slot === binding() && !behind(state, view) && (!slot.observed || !behind(state, slot.observed))) {
          slot.observed = keepStop(state, slot.observed)
          if (!sameHead(state, view)) void reload(false)
        }
      } else if (view && slot.checking) {
        // A new read can see idle again after a short-lived admission. Even
        // identical fields are new evidence; loading an older page is not.
        slot.checking.intervening = view
      }
      return view
    },
    structuralSharing: (previous, incoming) => {
      const slot = binding()
      return publish(previous, incoming, slot?.observed !== slot?.reading?.atStart ? slot?.observed : undefined)
    },
    enabled: (query) => !openedAsDraft || listed || !!query.state.data,
    retry: retryRead,
    retryDelay: apiRetryDelay,
    refetchOnReconnect: (query) => query.state.status !== 'error',
    refetchOnWindowFocus: false,
    refetchOnMount: 'always',
    staleTime: Infinity,
    gcTime: 0,
  })

  // A read started before directory publication can still return null. Let it finish
  // and retry only the missing head, once per handoff, without replaying the send.
  const absent = history.isSuccess && history.data === null && history.fetchStatus === 'idle'
  const refreshMissingHead = useEffectEvent(() => {
    if (currentTenant(session) && cached() === null) void history.refetch({ cancelRefetch: false })
  })
  useEffect(() => {
    if (listed) refreshMissingHead()
  }, [listed])

  useEffect(() => {
    const head = history.data
    const slot = active.current
    if (slot?.queryKey !== queryKey || !head?.turnClock || !currentTenant({ tenantId, userId })) return
    const previous = slot.lastHead
    slot.lastHead = head
    if (
      previous?.turnClock === head.turnClock &&
      previous.turnOpen === head.turnOpen &&
      previous.revertClock === head.revertClock &&
      previous.title === head.title
    ) {
      return
    }
    // Switching away can miss admission or completion. Skip only an up-to-date first read.
    if (!previous && directoryItem?.turnClock === head.turnClock.toString() && directoryItem.turnOpen === head.turnOpen) return
    void client.invalidateQueries({ queryKey: sessionKeys.directory(tenantId) })
  }, [client, directoryItem, history.data, tenantId, userId, queryKey])

  // TanStack serializes reads. Share one trailing request among notifications
  // that the active read cannot cover. A receipt always needs a read begun
  // after it arrived, even if the history position did not move.
  const read = () => history.refetch({ cancelRefetch: false })
  function reload(force = true) {
    const slot = binding()
    if (!slot || !currentTenant(session)) return Promise.resolve(history)
    const reading = slot.reading
    if (!reading || client.getQueryState(queryKey)?.fetchStatus === 'idle') return read()
    reading.force ||= force
    reading.trailing ??= read().then((result) => {
      reading.trailing = undefined
      if (slot !== active.current || !currentTenant(session)) return result
      // A retry or revision change may have already started a covering read.
      if (reading !== slot.reading) return result.fetchStatus === 'idle' ? result : read()
      const required = reading.force || !result.data || (slot.observed && behind(result.data, slot.observed))
      return required && !result.isError ? read() : result
    })
    return reading.trailing
  }

  const observation = useQuery({
    queryKey: [...queryKey, 'observe'],
    enabled: listed || !!history.data,
    gcTime: 0,
    retryDelay: apiRetryDelay,
    retry: retryRead,
    refetchOnReconnect: (query) => query.state.status !== 'error',
    refetchOnWindowFocus: false,
    queryFn: async ({ signal }) => {
      const slot = binding()
      if (!slot) throw new DOMException('Chat session changed', 'AbortError')
      const connection = new AbortController()
      const unsubscribe = onlineManager.subscribe((online) => {
        if (!online) connection.abort()
      })
      try {
        return await readForTenant(session, signal, async (options) => {
          const stream = chatStreamClient.observe(
            { conversationId },
            { ...options, signal: AbortSignal.any([signal, connection.signal]) },
          )
          for await (const frame of stream) {
            if (signal.aborted || connection.signal.aborted || slot !== active.current || !currentTenant(session))
              break
            let state = frame.state
            if (state?.conversationId !== conversationId) throw new Error('Invalid conversation state')
            setReconnecting(undefined)
            const saved = cached()
            if (saved && needsStateCheck(state, saved)) {
              state = await checkState(slot, AbortSignal.any([signal, connection.signal]))
              if (signal.aborted || connection.signal.aborted || slot !== active.current || !currentTenant(session))
                break
            } else if (slot.checking) {
              slot.checking.intervening = state
            }
            const query = client.getQueryState<Conversation>(queryKey)
            const base = query?.data
            const previous = slot.observed
            if ((base && behind(state, base)) || (previous && behind(state, previous))) {
              if (previous) slot.observed = keepStop(previous, state)
              if (base && query?.status === 'success') {
                const stopped = keepStop(base, state)
                if (stopped !== base) client.setQueryData(queryKey, stopped)
              }
              continue
            }
            state = keepStop(state, base, previous)
            slot.observed = state
            // A manual retry keeps the prior error until its data arrives.
            if (!query || (query.status === 'error' && query.fetchStatus === 'idle')) continue
            if (base && sameHead(base, state)) {
              client.setQueryData<Conversation>(queryKey, project(state, base))
            } else if (
              (base || previous) &&
              state.revertClock !== previous?.revertClock &&
              state.revertClock !== base?.revertClock
            ) {
              // A different revision revokes the old window's publication rights.
              void client.cancelQueries({ queryKey: [...queryKey, 'older'] })
              if (!base) void client.cancelQueries({ queryKey, exact: true })
              void history.refetch({ cancelRefetch: true })
            } else {
              void reload(false)
            }
          }
          throw new ObservationEnded('Chat observation ended')
        })
      } catch (error) {
        if (!signal.aborted && slot === active.current && currentTenant(session)) {
          setReconnecting(queryKey)
          if (connection.signal.aborted) throw new ObservationEnded('Chat observation offline')
        }
        throw error
      } finally {
        unsubscribe()
        connection.abort()
      }
    },
  })

  const revision = history.data?.revertClock
  const before = history.data?.nextBefore
  const older = useQuery({
    queryKey: [...queryKey, 'older', revision?.toString(), before?.commitIndex.toString(), before?.partIndex],
    enabled: false,
    gcTime: 0,
    retry: retryRead,
    retryDelay: apiRetryDelay,
    queryFn: async ({ signal }) => {
      if (!before || revision === undefined) return null
      try {
        const { state, items, nextBefore } = await page(session, signal, { expectedRevertClock: revision, before })
        return state.revertClock === revision ? { items, nextBefore, headCommitIndex: state.headCommitIndex } : null
      } catch (error) {
        if (parseApiError(error).code === 'agentcore.clock_conflict') return null
        throw error
      }
    },
  })

  async function loadOlder() {
    const slot = binding()
    if (!before || !slot || revision === undefined || older.fetchStatus !== 'idle' || !currentTenant(session)) return
    if (slot.observed && slot.observed.revertClock > revision) return
    const result = await older.refetch({ cancelRefetch: false })
    if (
      slot !== active.current ||
      (slot.observed && slot.observed.revertClock > revision) ||
      !result.isSuccess ||
      !currentTenant(session) ||
      client.getQueryState(queryKey)?.status !== 'success'
    )
      return
    const previous = result.data
    if (!previous) {
      if (cached()?.revertClock === revision) await reload()
      return
    }
    let loaded = 0
    client.setQueryData<Conversation>(queryKey, (current) => {
      if (!current || current.revertClock !== revision) return undefined
      // A poll can replace the protobuf object without moving the page boundary.
      const boundary = current.nextBefore
      if (boundary?.commitIndex !== before.commitIndex || boundary.partIndex !== before.partIndex) return undefined
      const combined = prepend(previous, current)
      loaded = combined.items.length - current.items.length
      return combined
    })
    return loaded
  }

  function afterRevert(state: ConversationState) {
    const slot = binding()
    if (!slot || !currentTenant(session) || state.conversationId !== conversationId) return
    if (slot.observed && behind(state, slot.observed)) return
    slot.observed = state
    void client.cancelQueries({ queryKey: [...queryKey, 'older'] })
    // Drop even the visible tail before reading the new revision. Never reuse its cursor.
    client.setQueryData<Conversation>(queryKey, (base) =>
      base && base.revertClock < state.revertClock ? null : base)
    void history.refetch({ cancelRefetch: true })
  }

  return {
    afterRevert,
    history,
    missing: resume && absent && history.isFetchedAfterMount,
    older,
    onOlder: before && !history.isError ? loadOlder : undefined,
    queryKey,
    observation,
    reconnecting:
      (reconnecting === queryKey && !observation.isError) || (history.isFetching && history.failureCount > 0),
    errorCode: history.data?.errorCode ?? '',
    thinkingBudgetTokens: history.data?.thinkingBudgetTokens,
    reload,
  }
}
