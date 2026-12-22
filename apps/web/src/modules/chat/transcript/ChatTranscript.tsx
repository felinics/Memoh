import {
  TRANSCRIPT_PAGE_SIZE,
  createInvocationId,
  isRuntimeRunActive,
  normalizedRuntimeType,
  type ChatMessage,
  type UIToolApproval,
  type UITurn,
  type UIUserInput,
  type WSUserInputAnswer,
} from '@memohai/core/chat-engine'
import { useQueryClient } from '@tanstack/react-query'
import { useVirtualizer } from '@tanstack/react-virtual'
import { ArrowDown, CircleAlert } from 'lucide-react'
import {
  useCallback,
  useDeferredValue,
  useEffect,
  useEffectEvent,
  useLayoutEffect,
  useRef,
  useState,
  useSyncExternalStore,
  type ReactNode,
  type RefObject,
} from 'react'
import { Button, ScrollArea, cn, touchFeedback } from '@memohai/ui'
import {
  defaultFsBeaconBus,
  fetchMessages,
  forkSessionFromTurn,
  sessionKeys,
  useCurrentTeamId,
  useWorkspaceSessionKey,
  useMessagesQuery,
  useSessionQuery,
  useSessionsQuery,
} from '@/data'
import { useMessages } from '@/infra/i18n'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'
import { ScopedErrorBoundary } from '@/shared/feedback/ScopedErrorBoundary'
import type { ComposerPairWireOptions } from '../composer/useComposerPair'
import { useUserEditDraft } from '../composer/useUserEditDraft'
import {
  createSafeVirtualMeasureElement,
  estimateMessageHeight,
  type EstimateMessageHeightOptions,
} from '../messages/estimate-height'
import {
  DRAFT_SESSION_KEY,
  applyPersistedHistory,
  useChatRuntimeStore,
} from '../runtime/chat-runtime-store'
import { useQueueTurnAnchors } from '../queue/useQueueTurnAnchors'
import { GenUiHistoryProvider } from '../genui/view-state'
import { useLivePromptMessages } from '../prompts/live-prompts'
import { getChatRuntimeHost, type ChatRuntimeHost } from '../runtime/runtime-host'
import { useSessionFork } from '../session/useSessionFork'
import {
  MediaGalleryProvider,
  resolveFileCardImageItem,
  type FileCardAttachment,
  type LightboxMediaItem,
} from '../file-card'
import { AssistantMessageItem, type ReportIssuePayload } from './AssistantMessageItem'
import { isNotifyNotice } from './notify-notice'
import { ReplyContextDialog } from './ReplyContextDialog'
import { ChatForkDialog } from './ChatForkDialog'
import { ForkSourceDivider, extractForkSourceInfo } from './ForkSourceDivider'
import { escapeAttrValue, useSendFlight, type PendingSendTarget } from './send-flight'
import { SystemMessageItem } from './SystemMessageItem'
import { UserMessageItem } from './UserMessageItem'
import { useTranscriptScroll } from './useTranscriptScroll'

const COLUMN_CLASS = 'mx-auto w-full max-w-[860px] px-4 sm:px-6 lg:px-10'
const EMPTY_MESSAGES: readonly ChatMessage[] = []
const INITIAL_VIEWPORT_HEIGHT_ESTIMATE_PX = 760
function noopSubscribe(): () => void {
  return () => {}
}

function nullSnapshot(): null {
  return null
}

type TranscriptHandle = ReturnType<ChatRuntimeHost['engine']['getOrCreateTranscript']>

/** Isolated from `useVirtualizer` so React Compiler keeps `subscribe`/`getSnapshot` stable. */
function useTranscriptSnapshot(transcript: TranscriptHandle | null) {
  return useSyncExternalStore(
    transcript ? (listener) => transcript.subscribe(listener) : noopSubscribe,
    transcript ? () => transcript.getSnapshot() : nullSnapshot,
    transcript ? () => transcript.getSnapshot() : nullSnapshot,
  )
}

function estimateTranscriptItemHeight(
  message: ChatMessage,
  options?: EstimateMessageHeightOptions,
): number {
  if (
    message.role === 'assistant'
    && message.__optimistic === true
    && message.streaming
    && message.messages.length === 0
  ) {
    return 1
  }
  return estimateMessageHeight(message, options)
}

const sharedSafeMeasure = createSafeVirtualMeasureElement({
  getItemKey: (el) => el.getAttribute('data-msg-key') ?? el.getAttribute('data-index'),
  maxScopes: 12,
})

function estimateInitialBottomOffset(
  messages: readonly ChatMessage[],
  scopeKey: string,
  dense: boolean,
): number {
  if (messages.length === 0) return 0
  let total = 0
  for (let i = 0; i < messages.length; i += 1) {
    const item = messages[i]
    if (!item) continue
    const prevItem = i > 0 ? messages[i - 1] : undefined
    const cached = sharedSafeMeasure.getCachedHeight(item.id, scopeKey)
    total += cached !== undefined && cached > 0
      ? cached
      : estimateTranscriptItemHeight(item, {
          afterReply: prevItem?.role === 'assistant',
          dense,
        })
  }
  return Math.max(0, total - INITIAL_VIEWPORT_HEIGHT_ESTIMATE_PX)
}

function collectTranscriptGalleryItems(
  messages: readonly ChatMessage[],
  botId: string,
  teamId: string | undefined,
  fallbackName: string,
): LightboxMediaItem[] {
  const items: LightboxMediaItem[] = []
  const seenSrc = new Set<string>()

  const appendAttachment = (attachment: FileCardAttachment) => {
    const item = resolveFileCardImageItem({
      attachment,
      botId,
      teamId,
      fallbackName,
    })
    if (!item || seenSrc.has(item.src)) return
    seenSrc.add(item.src)
    items.push(item)
  }

  for (const msg of messages) {
    if (msg.role === 'user') {
      for (const att of msg.attachments ?? []) {
        appendAttachment(att)
      }
      continue
    }
    if (msg.role === 'assistant') {
      for (const block of msg.messages) {
        if (block.type !== 'attachments') continue
        for (const att of block.attachments) {
          appendAttachment(att)
        }
      }
    }
  }

  return items
}

export type { ReportIssuePayload } from './AssistantMessageItem'

export interface ScrollToMessageRequest {
  readonly messageId: string
  readonly promptId?: string
  readonly nonce: number
}

export interface ChatTranscriptProps {
  readonly botId: string
  readonly botHandle?: string
  readonly sessionId: string | null
  readonly sessionTitle?: string | null
  readonly teamId?: string
  readonly viewId?: string
  readonly host?: ChatRuntimeHost
  readonly dense?: boolean
  readonly readOnly?: boolean
  readonly blockTurns?: boolean
  readonly verifyAcpTurn?: () => Promise<boolean>
  readonly onResetAgentSession?: () => void
  readonly managedModel?: boolean
  readonly canManagePlan?: boolean
  readonly wireOptions?: ComposerPairWireOptions
  readonly scrollToBottomSignal?: number
  readonly noticeFocus?: { readonly sessionId: string; readonly key: string; readonly consume: () => void }
  readonly scrollToMessageRequest?: ScrollToMessageRequest | null
  readonly emptyDraft?: boolean
  readonly draftContent?: ReactNode
  readonly bottomOverlay?: ReactNode
  readonly onOpenFile?: (path: string, source?: 'markdown') => void
  readonly onOpenBrowserPreview?: (address: string) => void
  readonly onOpenSubSession?: (sessionId: string) => void
  readonly onSelectSession?: (sessionId: string) => void
  readonly onSessionForked?: (botId: string, sessionId: string) => void
  readonly onSendPrompt?: (prompt: string) => void
  readonly onReportIssue?: (payload: ReportIssuePayload) => void
  readonly onOpenPlan?: () => void
  readonly onOpenProviders?: () => void
  readonly className?: string
}

export function ChatTranscript(props: ChatTranscriptProps) {
  const host = props.host ?? getChatRuntimeHost()
  const botId = props.botId.trim()
  const sessionId = props.sessionId?.trim() || null
  const scopeKey = `${botId}:${sessionId ?? DRAFT_SESSION_KEY}`
  const [body, setBody] = useState<{
    scopeKey: string
    promotedScopeKey?: string
    instance: number
  }>({ scopeKey, instance: 0 })
  const [dockElevated, setDockElevated] = useState(false)
  useLayoutEffect(() => {
    if (sessionId) return
    return host.subscribeSessionPromoted((event) => {
      if (event.botId !== botId || event.viewId !== (props.viewId ?? 'primary')) return
      setBody(current => ({ ...current, promotedScopeKey: `${botId}:${event.sessionId}` }))
    })
  }, [host, botId, sessionId, props.viewId])

  // Only the first send promotes a draft in place. Other switches get a fresh instance.
  if (body.scopeKey !== scopeKey) {
    setBody({
      scopeKey,
      instance: body.promotedScopeKey === scopeKey ? body.instance : body.instance + 1,
    })
  }

  // Defer mounting heavy rows, never the target of their actions or the composer.
  const bodyReady = useDeferredValue(body.instance) === body.instance
  const hasBottomOverlay = Boolean(props.bottomOverlay)
  const dockRef = useRef<HTMLDivElement>(null)
  const dockCardRef = useRef<HTMLDivElement>(null)
  const flightLayerRef = useRef<HTMLDivElement>(null)
  const dockHeightRef = useRef(0)
  const [dockHeight, setDockHeight] = useState(0)

  function measureDockHeightNow(): boolean {
    const el = dockCardRef.current
    if (!hasBottomOverlay || !el) return false
    const next = Math.ceil(el.offsetHeight)
    if (next > 0 && next !== dockHeightRef.current) {
      dockHeightRef.current = next
      setDockHeight(next)
      return true
    }
    return false
  }

  // Measure the max-w-[860px] ComposerDock wrapper with offsetHeight so ancestor entrance scale
  // transforms don't inflate dockHeight and wide-screen drawer slides don't retrigger RO.
  useLayoutEffect(() => {
    const el = dockCardRef.current
    if (!hasBottomOverlay || !el) {
      dockHeightRef.current = 0
      return
    }
    const measure = () => {
      const next = Math.ceil(el.offsetHeight)
      if (next > 0) {
        dockHeightRef.current = next
        setDockHeight((prev) => (prev === next ? prev : next))
      }
    }
    measure()
    if (typeof ResizeObserver === 'undefined') return
    const observer = new ResizeObserver(measure)
    observer.observe(el)
    return () => observer.disconnect()
  }, [hasBottomOverlay])

  return (
    <div className={cn('relative flex min-h-0 flex-1 flex-col', props.className)}>
      {props.draftContent ? (
        <div className="flex min-h-0 flex-1 overflow-y-auto px-5 pt-[calc(var(--safe-top,0px)+64px)]" style={{ marginBottom: dockHeight }}>
          {props.draftContent}
        </div>
      ) : props.emptyDraft ? null : bodyReady ? (
        <GenUiHistoryProvider key={body.instance}>
          <ChatTranscriptScopedBody
            {...props}
            dockHeight={dockHeight}
            hasBottomOverlay={hasBottomOverlay}
            dockRef={dockRef}
            flightLayerRef={flightLayerRef}
            onMeasureDockHeightNow={measureDockHeightNow}
            onDockElevatedChange={setDockElevated}
          />
        </GenUiHistoryProvider>
      ) : (
        <div className="min-h-0 flex-1" aria-busy="true" />
      )}

      {hasBottomOverlay && (
        <div
          ref={dockRef}
          data-dock-elevated={bodyReady && dockElevated}
          data-ime-dock=""
          className="pointer-events-none absolute inset-x-0 bottom-0 z-10"
        >
          <div
            aria-hidden="true"
            className="absolute top-6 right-2 bottom-0 left-0 bg-page"
          />
          <div
            ref={dockCardRef}
            className={cn(COLUMN_CLASS, 'relative max-md:px-2 pb-(--composer-bottom) md:pb-5 md:has-[[data-composer-workspace]:not(:empty),[data-composer-ring]]:pb-1')}
          >
            <div className="pointer-events-auto relative">
              {props.bottomOverlay}
            </div>
          </div>
        </div>
      )}

      <div
        ref={flightLayerRef}
        data-slot="send-flight-layer"
        aria-hidden="true"
        className="pointer-events-none absolute inset-0 z-15 overflow-hidden"
      />
    </div>
  )
}

interface ChatTranscriptScopedBodyProps extends ChatTranscriptProps {
  readonly dockHeight: number
  readonly hasBottomOverlay: boolean
  readonly dockRef: RefObject<HTMLDivElement | null>
  readonly flightLayerRef: RefObject<HTMLDivElement | null>
  readonly onMeasureDockHeightNow: () => boolean
  readonly onDockElevatedChange: (elevated: boolean) => void
}

function ChatTranscriptScopedBody({
  botId,
  botHandle,
  sessionId,
  sessionTitle,
  teamId,
  viewId = 'primary',
  host: hostProp,
  dense = false,
  readOnly = false,
  blockTurns = false,
  verifyAcpTurn,
  onResetAgentSession,
  managedModel,
  canManagePlan = false,
  wireOptions,
  scrollToBottomSignal = 0,
  noticeFocus,
  scrollToMessageRequest = null,
  dockHeight,
  hasBottomOverlay,
  dockRef,
  flightLayerRef,
  onMeasureDockHeightNow,
  onDockElevatedChange,
  onOpenFile,
  onOpenBrowserPreview,
  onOpenSubSession,
  onSelectSession,
  onSessionForked,
  onSendPrompt,
  onReportIssue,
  onOpenPlan,
  onOpenProviders,
}: ChatTranscriptScopedBodyProps) {
  const m = useMessages()
  const queryClient = useQueryClient()
  const { teamId: activeTeamId } = useCurrentTeamId()
  const effectiveTeamId = teamId ?? activeTeamId
  const host = hostProp ?? getChatRuntimeHost()
  const normalizedBotId = botId.trim()
  const normalizedSessionId = sessionId?.trim() || null
  const transcriptSessionKey = normalizedSessionId ?? DRAFT_SESSION_KEY
  const scopeKey = `${normalizedBotId}:${transcriptSessionKey}`

  const transcript = normalizedBotId
    ? host.engine.getOrCreateTranscript(normalizedBotId, transcriptSessionKey)
    : null
  const snapshot = useTranscriptSnapshot(transcript)

  const messages = useLivePromptMessages(
    host.engine.livePrompts, normalizedSessionId, snapshot?.visibleMessages ?? EMPTY_MESSAGES,
  )
  const workspace = useWorkspaceSessionKey()
  const loadingOlder = snapshot?.loadingOlder ?? false
  const hasMoreOlder = Boolean(normalizedSessionId && snapshot?.hasMoreOlder)

  const activeRun = useChatRuntimeStore((state) =>
    normalizedSessionId ? (state.activeRunsBySession[normalizedSessionId] ?? null) : null,
  )
  const isSessionStreaming = Boolean(activeRun && isRuntimeRunActive(activeRun.status))
    || messages.some((item) => item.streaming)

  const cachedSessionDetail = useSessionQuery(normalizedBotId, normalizedSessionId ?? '', {
    enabled: false,
    teamId: effectiveTeamId,
  })
  const cachedBotSessions = useSessionsQuery(normalizedBotId, undefined, {
    enabled: false,
    teamId: effectiveTeamId,
  })
  const resolvedSession =
    cachedSessionDetail.data
    ?? cachedBotSessions.data?.items?.find((item) => item.id?.trim() === normalizedSessionId)
    ?? null
  const sessionRuntimeType = resolvedSession ? normalizedRuntimeType(resolvedSession) : 'model'

  const messagesQuery = useMessagesQuery(
    normalizedBotId,
    {
      session_id: normalizedSessionId ?? '',
      limit: TRANSCRIPT_PAGE_SIZE,
    },
    {
      enabled: Boolean(normalizedBotId && normalizedSessionId),
      teamId,
    },
  )

  useEffect(() => {
    if (!normalizedBotId || !normalizedSessionId || !transcript || !messagesQuery.data) return
    let cancelled = false
    const turns = (messagesQuery.data.items ?? []) as unknown as UITurn[]
    void host.engine.commitInitialHistory(normalizedBotId, normalizedSessionId, () => {
      if (cancelled) return
      applyPersistedHistory(transcript, turns, normalizedSessionId)
    })
    return () => {
      cancelled = true
    }
  }, [host.engine, messagesQuery.data, normalizedBotId, normalizedSessionId, transcript])

  // Track already-reported completed tool calls so streaming deltas don't re-notify the bus.
  const observedToolIdsRef = useRef(new Set<string>())
  useEffect(() => {
    if (!normalizedBotId) return
    const seen = observedToolIdsRef.current
    for (let i = messages.length - 1; i >= 0; i -= 1) {
      const msg = messages[i]
      if (!msg || msg.role !== 'assistant') continue
      let anyNewInMsg = false
      for (const block of msg.messages) {
        if (block.type !== 'tool' || !block.done) continue
        const key = `${normalizedBotId}:${block.toolCallId || block.id}`
        if (seen.has(key)) continue
        seen.add(key)
        anyNewInMsg = true
        defaultFsBeaconBus.observeCompletedToolCall(normalizedBotId, block)
      }
      if (!anyNewInMsg && !msg.streaming) break
    }
  }, [messages, normalizedBotId])

  const editDraft = useUserEditDraft(transcript)
  const pendingTurn = editDraft.pendingTurn
  const verifyingTurnRef = useRef<((accepted: boolean) => void) | null>(null)

  useLayoutEffect(() => () => {
    // Activity hides the workspace during account checks without discarding state.
    // Invalidate unfinished verification, but let a dispatched turn settle its editor.
    verifyingTurnRef.current?.(false)
    verifyingTurnRef.current = null
  }, [scopeKey, effectiveTeamId, host])

  const [forkDialogTurnId, setForkDialogTurnId] = useState<string | null>(null)
  const pendingForkTitleRef = useRef(new Map<string, string | undefined>())

  const sessionFork = useSessionFork({
    getUserScopeGeneration: () => host.getScopeGeneration(),
    forkSessionTurn: async (bid, sid, tid) => {
      const titleKey = `${bid}\u0000${sid}\u0000${tid}`
      const customTitle = pendingForkTitleRef.current.get(titleKey)
      pendingForkTitleRef.current.delete(titleKey)
      const forked = await forkSessionFromTurn(
        bid,
        sid,
        tid,
        customTitle ? { title: customTitle } : undefined,
        teamId,
      )
      return {
        ...forked,
        id: forked.id ?? '',
        bot_id: forked.bot_id ?? bid,
      }
    },
    prefetchSessionHistory: async (bid, forkedSessionId) => {
      const res = await fetchMessages(
        bid,
        { session_id: forkedSessionId, limit: TRANSCRIPT_PAGE_SIZE },
        undefined,
        teamId,
      )
      const targetTranscript = host.engine.getOrCreateTranscript(bid, forkedSessionId)
      applyPersistedHistory(
        targetTranscript,
        (res.items ?? []) as unknown as UITurn[],
        forkedSessionId,
      )
    },
    activateForkedSession: (bid, forked) => {
      void queryClient.invalidateQueries({
        queryKey: sessionKeys.botLists(effectiveTeamId, bid),
      })
      if (forked.id) {
        onSessionForked?.(bid, forked.id)
      }
    },
    onError: (error) => {
      toastApiError(error, m.chat_forkFailed())
    },
  })

  const viewportRef = useRef<HTMLDivElement>(null)
  const listContainerRef = useRef<HTMLDivElement>(null)
  const sendFlight = useSendFlight()

  const bottomPaddingPx = hasBottomOverlay ? (dockHeight > 0 ? dockHeight : 116) + 24 : undefined

  // Pre-compute bottom scroll offset once on scope mount so cached multi-turn sessions
  // render only their bottom viewport rows on pass 1 instead of mounting top rows then discarding them.
  const [initialOffset] = useState(() => estimateInitialBottomOffset(messages, scopeKey, dense))

  const isPinnedRef = useRef<() => boolean>(() => true)

  // eslint-disable-next-line react-hooks/incompatible-library
  const virtualizer = useVirtualizer({
    count: messages.length,
    getScrollElement: () => viewportRef.current,
    initialOffset,
    // Let cached rows render in the deferred pass. A first send still needs the dock refs to mount first.
    initialRect: { width: 0, height: normalizedSessionId && dockHeight > 0 ? INITIAL_VIEWPORT_HEIGHT_ESTIMATE_PX : 0 },
    estimateSize: (index) => {
      const item = messages[index]
      if (!item) return 96
      const cached = sharedSafeMeasure.getCachedHeight(item.id, scopeKey)
      if (cached !== undefined && cached > 0) return cached
      const prevItem = index > 0 ? messages[index - 1] : undefined
      return estimateTranscriptItemHeight(item, {
        afterReply: prevItem?.role === 'assistant',
        dense,
      })
    },
    getItemKey: (index) => messages[index]?.id ?? index,
    measureElement: (el, _entry, instance) => {
      const rawIdx = Number(el.getAttribute('data-index') ?? '0')
      return sharedSafeMeasure.measureElement(
        el,
        Number.isFinite(rawIdx) ? rawIdx : 0,
        scopeKey,
        instance.options.estimateSize,
      )
    },
    useAnimationFrameWithResizeObserver: false,
    scrollPaddingStart: dense ? 12 : 80,
    scrollPaddingEnd: bottomPaddingPx ?? (dense ? 12 : 24),
    overscan: 3,
  })

  const [reference, setReference] = useState<{ scope: string; id: string } | null>(null)
  const referenceScope = workspace + scopeKey
  if (reference && reference.scope !== referenceScope) setReference(null)

  function locateReply(id: string) {
    const index = messages.findLastIndex((message) => message.role !== 'system' && message.externalMessageId === id)
    if (index >= 0) {
      scroll.releasePin()
      virtualizer.scrollToIndex(index, { align: 'center' })
      return
    }
    setReference({ scope: referenceScope, id })
  }

  const totalSize = virtualizer.getTotalSize()
  const virtualItems = virtualizer.getVirtualItems()

  const firstMessageId = messages[0]?.id ?? ''
  const lastMessageId = messages[messages.length - 1]?.id ?? ''
  const isInitialLoading =
    Boolean(normalizedSessionId)
    && messages.length === 0
    && messagesQuery.isLoading

  const scroll = useTranscriptScroll({
    scopeKey,
    viewportRef,
    listContainerRef,
    firstMessageId,
    lastMessageId,
    messageCount: messages.length,
    totalSize,
    isInitialLoading,
    isStreaming: isSessionStreaming,
    scrollToBottomSignal,
    dockHeight,
    hasBottomOverlay,
    canLoadOlder: Boolean(transcript && normalizedSessionId && hasMoreOlder && !loadingOlder),
    onResetScope: (nextScopeKey) => {
      sharedSafeMeasure.touchScope(nextScopeKey)
    },
    onScrollToEndIndex: (lastIndex) => {
      virtualizer.scrollToIndex(lastIndex, { align: 'end' })
    },
    loadOlderFailed: snapshot?.loadOlderFailed ?? false,
    onLoadOlder: async () => {
      if (!transcript) return 0
      try {
        return await transcript.loadOlderMessages()
      } catch (error) {
        toastApiError(error, m.chat_loadOlderFailed())
        return 0
      }
    },
  })

  useQueueTurnAnchors(
    messages,
    () => {
      scroll.pinAndFlushToBottom()
    },
    () => {
      scroll.pinAndFlushToBottom()
    },
    scopeKey,
  )

  const finishNotice = useEffectEvent(() => noticeFocus?.consume())
  const showNotice = useEffectEvent((index: number) => {
    scroll.releasePin()
    virtualizer.scrollToIndex(index, { align: 'center' })
  })

  // A click requests one jump. Wait for the requested session's history,
  // then for the virtual row to mount. A later refresh must not steal scroll.
  const noticeKey = noticeFocus?.sessionId === normalizedSessionId ? noticeFocus?.key : undefined
  const noticeReady = Boolean(noticeKey && messagesQuery.isSuccess && !messagesQuery.isFetching
    && (messages.length || !messagesQuery.data?.items.length))
  const noticeIndex = noticeReady
    ? messages.findLastIndex((item) => item.role === 'assistant' && item.messages.some(isNotifyNotice))
    : -1
  const noticeRow = messages[noticeIndex]?.id
  useEffect(() => {
    if (!noticeReady) return
    if (!noticeRow) {
      finishNotice()
      return
    }
    showNotice(noticeIndex)
    const frame = requestAnimationFrame(() => {
      const row = listContainerRef.current?.querySelector<HTMLElement>(
        `[data-msg-row="${escapeAttrValue(noticeRow)}"]`,
      )
      const notices = row?.querySelectorAll<HTMLElement>('[data-slot="notify-notice"]')
      notices?.[notices.length - 1]?.scrollIntoView({ block: 'center' })
      finishNotice()
    })
    return () => cancelAnimationFrame(frame)
  }, [noticeKey, noticeReady, noticeIndex, noticeRow])

  useEffect(() => {
    if (!scrollToMessageRequest) return
    const targetIdx = messages.findIndex(
      (item) =>
        item.id === scrollToMessageRequest.messageId
        || item.turnId === scrollToMessageRequest.messageId,
    )
    if (targetIdx < 0) return
    virtualizer.scrollToIndex(targetIdx, { align: 'center' })
    const raf = requestAnimationFrame(() => {
      const container = listContainerRef.current
      if (!container) return
      const promptEl = scrollToMessageRequest.promptId
        ? container.querySelector<HTMLElement>(
            `[data-prompt-id="${escapeAttrValue(scrollToMessageRequest.promptId)}"]`,
          )
        : null
      const rowEl =
        promptEl
        ?? container.querySelector<HTMLElement>(
          `[data-msg-row="${escapeAttrValue(scrollToMessageRequest.messageId)}"]`,
        )
      rowEl?.scrollIntoView({ block: 'center', behavior: 'smooth' })
    })
    return () => {
      cancelAnimationFrame(raf)
    }
  }, [scrollToMessageRequest, messages, virtualizer])

  const measureDockHeight = useEffectEvent(() => onMeasureDockHeightNow())
  const syncDockElevatedToParent = useEffectEvent((elevated: boolean) => {
    onDockElevatedChange(elevated)
  })

  useLayoutEffect(() => {
    isPinnedRef.current = scroll.isPinned
    virtualizer.shouldAdjustScrollPositionOnItemSizeChange = (item, _delta, instance) => {
      if (isPinnedRef.current()) return false
      // In scrolled-up ('free') mode, only compensate scrollOffset for items strictly above the
      // viewport so expanding visible disclosures (error Details, Thought, Explored) grows downward
      // and keeps the clicked toggle stationary under the pointer.
      const listOffset = listContainerRef.current?.offsetTop ?? 0
      return item.start + item.size + listOffset <= (instance.scrollOffset ?? 0)
    }
  }, [scroll.isPinned, virtualizer])

  useLayoutEffect(() => {
    syncDockElevatedToParent(scroll.hasContentUnderDock)
  }, [scroll.hasContentUnderDock])

  useLayoutEffect(() => {
    sendFlight?.setListElement(listContainerRef.current)
    return () => {
      sendFlight?.clearActiveGhosts()
      sendFlight?.setListElement(null)
    }
  }, [sendFlight, isInitialLoading])

  const flightFallbackRafRef = useRef<number | null>(null)

  const clearFlightFallbackRaf = useEffectEvent(() => {
    if (flightFallbackRafRef.current !== null) {
      cancelAnimationFrame(flightFallbackRafRef.current)
      flightFallbackRafRef.current = null
    }
  })

  useEffect(() => {
    return () => {
      clearFlightFallbackRaf()
    }
  }, [])

  const playPendingSendFlight = useEffectEvent((target: PendingSendTarget) => {
    if (!sendFlight || !listContainerRef.current || !viewportRef.current) return
    scroll.pinAndFlushToBottom()
    sendFlight.play(scopeKey, target.messageId, dockRef.current, flightLayerRef.current)
  })

  const scrollToLastRowForFlight = useEffectEvent(() => {
    scroll.pinAndFlushToBottom()
    virtualizer.scrollToIndex(messages.length - 1, { align: 'end' })
  })

  const remeasureRowForFlight = useEffectEvent((el: HTMLElement) => {
    virtualizer.measureElement(el)
  })

  // Play the send flight cleanly once the newly appended user row, composer dock height,
  // and virtual row height have settled.
  useLayoutEffect(() => {
    if (!sendFlight || messages.length === 0) {
      return
    }
    const target = sendFlight.findPendingTarget(scopeKey, messages)
    if (!target) {
      clearFlightFallbackRaf()
      return
    }

    const list = listContainerRef.current
    const viewport = viewportRef.current
    if (!list || !viewport) {
      return
    }

    const row = list.querySelector<HTMLElement>(
      `[data-msg-row="${escapeAttrValue(target.messageId)}"]`,
    )

    const scheduleFlightFallback = () => {
      if (flightFallbackRafRef.current !== null) return
      flightFallbackRafRef.current = requestAnimationFrame(() => {
        flightFallbackRafRef.current = null
        const curList = listContainerRef.current
        const curRow = curList?.querySelector<HTMLElement>(
          `[data-msg-row="${escapeAttrValue(target.messageId)}"]`,
        )
        if (!curRow) return
        measureDockHeight()
        playPendingSendFlight(target)
      })
    }

    if (!row) {
      scrollToLastRowForFlight()
      scheduleFlightFallback()
      return
    }

    clearFlightFallbackRaf()

    if (measureDockHeight()) {
      row.style.visibility = 'hidden'
      scheduleFlightFallback()
      return
    }

    const virtualWrapper = row.closest<HTMLElement>('[data-msg-key]')
    if (virtualWrapper) {
      const rowIndex = Number(virtualWrapper.getAttribute('data-index') ?? '-1')
      const vItem =
        Number.isFinite(rowIndex) && rowIndex >= 0
          ? virtualItems.find((item) => item.index === rowIndex)
          : undefined
      const measuredHeight = virtualWrapper.offsetHeight
      if (vItem && measuredHeight > 0 && Math.abs(measuredHeight - vItem.size) > 0.5) {
        row.style.visibility = 'hidden'
        remeasureRowForFlight(virtualWrapper)
        scheduleFlightFallback()
        return
      }
    }

    playPendingSendFlight(target)
  }, [scopeKey, messages, totalSize, sendFlight, virtualItems, dockHeight])

  async function submitTurnAction(turnId: string, nextText?: string) {
    if (!normalizedBotId || !normalizedSessionId || readOnly || blockTurns || isSessionStreaming) return
    const finish = editDraft.beginSubmission(turnId, nextText !== undefined)
    if (!finish) return
    const generation = host.getScopeGeneration()
    verifyingTurnRef.current = finish

    let sent = false
    try {
      if (verifyAcpTurn && !await verifyAcpTurn()) return
      if (verifyingTurnRef.current !== finish || host.getScopeGeneration() !== generation || !host.isBotActive(normalizedBotId)) return
      if (stableActionsRef.current.streaming || stableActionsRef.current.activeEdit !== editDraft.activeDraft) return
      if (!useChatRuntimeStore.getState().wsConnected) {
        toastApiError(new Error(m.chat_tools_userInputConnectionLost()), m.chat_tools_userInputConnectionLost())
        return
      }

      const original = nextText === undefined
        ? undefined : messages.find((item) => item.role === 'user' && item.turnId === turnId)
      const action = nextText === undefined
        ? { type: 'retry_message' as const }
        : {
            type: 'edit_message' as const,
            text: nextText,
            ...(original?.role === 'user' && original.attachments?.length ? { attachments: original.attachments } : {}),
          }
      host.setScopeError(`${normalizedBotId}:${normalizedSessionId}`, null)
      verifyingTurnRef.current = null
      sent = host.engine.sendWebSocketMessage(normalizedBotId, {
        ...action,
        invocation_id: createInvocationId(),
        session_id: normalizedSessionId,
        turn_id: turnId,
        ...wireOptions,
      }, finish)
      if (!sent) {
        toastApiError(new Error(m.chat_sendFailed()), m.chat_sendFailed())
        return
      }
      scroll.markPinned()
    } finally {
      if (verifyingTurnRef.current === finish) verifyingTurnRef.current = null
      if (!sent) finish(false)
    }
  }

  function handleFork(turnId: string) {
    if (!normalizedBotId || !normalizedSessionId) return
    const trimmedTurnId = turnId.trim()
    if (!trimmedTurnId) return
    setForkDialogTurnId(trimmedTurnId)
  }

  async function handleConfirmFork(nextTitle: string | undefined) {
    if (!normalizedBotId || !normalizedSessionId || !forkDialogTurnId) return
    const tid = forkDialogTurnId
    if (sessionFork.isForkingTurn(normalizedBotId, normalizedSessionId, tid)) return
    const titleKey = `${normalizedBotId}\u0000${normalizedSessionId}\u0000${tid}`
    pendingForkTitleRef.current.set(titleKey, nextTitle || undefined)
    const forked = await sessionFork.forkTurn(normalizedBotId, normalizedSessionId, tid)
    pendingForkTitleRef.current.delete(titleKey)
    if (forked) {
      setForkDialogTurnId(null)
    }
  }

  function handleRespondApproval(
    approval: UIToolApproval,
    decision: 'approve' | 'reject',
    optionId?: string,
  ) {
    if (!normalizedBotId || !normalizedSessionId) return
    void host.engine.decisions.respondToolApproval(
      approval,
      decision,
      { botId: normalizedBotId, sessionId: normalizedSessionId, viewId },
      optionId,
    )
  }

  function handleRespondUserInput(
    userInput: UIUserInput,
    payload: { answers?: WSUserInputAnswer[]; canceled?: boolean },
  ) {
    if (!normalizedBotId || !normalizedSessionId) return
    void host.engine.decisions.respondUserInput(
      userInput,
      payload,
      { botId: normalizedBotId, sessionId: normalizedSessionId, viewId },
    )
  }

  const stableActionsRef = useRef({
    activeEdit: editDraft.activeDraft,
    streaming: isSessionStreaming,
    beginEdit: editDraft.beginEdit,
    updateEditText: editDraft.updateEditText,
    cancelEdit: editDraft.cancelEdit,
    submitEdit: submitTurnAction,
    retry: submitTurnAction,
    fork: handleFork,
    openFile: onOpenFile,
    openBrowserPreview: onOpenBrowserPreview,
    openSubSession: onOpenSubSession,
    sendPrompt: onSendPrompt,
    respondApproval: handleRespondApproval,
    respondUserInput: handleRespondUserInput,
    reportIssue: onReportIssue,
    openPlan: onOpenPlan,
    openProviders: onOpenProviders,
  })

  useLayoutEffect(() => {
    stableActionsRef.current = {
      activeEdit: editDraft.activeDraft,
      streaming: isSessionStreaming,
      beginEdit: editDraft.beginEdit,
      updateEditText: editDraft.updateEditText,
      cancelEdit: editDraft.cancelEdit,
      submitEdit: submitTurnAction,
      retry: submitTurnAction,
      fork: handleFork,
      openFile: onOpenFile,
      openBrowserPreview: onOpenBrowserPreview,
      openSubSession: onOpenSubSession,
      sendPrompt: onSendPrompt,
      respondApproval: handleRespondApproval,
      respondUserInput: handleRespondUserInput,
      reportIssue: onReportIssue,
      openPlan: onOpenPlan,
      openProviders: onOpenProviders,
    }
  })

  // ChatTranscriptScopedBody opts out of React Compiler (useVirtualizer); keep stable callback
  // identities so virtualizer size adjustments during drawer slides never re-render message items.
  const stableBeginEdit = useCallback((turnId: string, currentText: string) => {
    stableActionsRef.current.beginEdit(turnId, currentText)
  }, [])
  const stableChangeEditText = useCallback((turnId: string, nextText: string) => {
    stableActionsRef.current.updateEditText(turnId, nextText)
  }, [])
  const stableCancelEdit = useCallback((turnId: string) => {
    stableActionsRef.current.cancelEdit(turnId)
  }, [])
  const stableSubmitEdit = useCallback((turnId: string, nextText: string) => {
    stableActionsRef.current.submitEdit(turnId, nextText)
  }, [])
  const stableRetry = useCallback((turnId: string) => {
    stableActionsRef.current.retry(turnId)
  }, [])
  const stableFork = useCallback((turnId: string) => {
    stableActionsRef.current.fork(turnId)
  }, [])
  const stableOpenFile = useCallback((path: string, source?: 'markdown') => {
    stableActionsRef.current.openFile?.(path, source)
  }, [])
  const stableOpenBrowserPreview = useCallback((address: string) => {
    stableActionsRef.current.openBrowserPreview?.(address)
  }, [])
  const stableOpenSubSession = useCallback((sid: string) => {
    stableActionsRef.current.openSubSession?.(sid)
  }, [])
  const stableSendPrompt = useCallback((prompt: string) => {
    stableActionsRef.current.sendPrompt?.(prompt)
  }, [])
  const stableRespondApproval = useCallback(
    (approval: UIToolApproval, decision: 'approve' | 'reject', optionId?: string) => {
      stableActionsRef.current.respondApproval(approval, decision, optionId)
    },
    [],
  )
  const stableRespondUserInput = useCallback(
    (userInput: UIUserInput, payload: { answers?: WSUserInputAnswer[]; canceled?: boolean }) => {
      stableActionsRef.current.respondUserInput(userInput, payload)
    },
    [],
  )
  const stableReportIssue = useCallback((payload: ReportIssuePayload) => {
    stableActionsRef.current.reportIssue?.(payload)
  }, [])
  const stableOpenPlan = useCallback(() => {
    stableActionsRef.current.openPlan?.()
  }, [])
  const stableOpenProviders = useCallback(() => {
    stableActionsRef.current.openProviders?.()
  }, [])

  let latestAssistantIndex = -1
  let latestUserIndex = -1
  for (let i = messages.length - 1; i >= 0; i -= 1) {
    const role = messages[i]?.role
    if (latestAssistantIndex === -1 && role === 'assistant') {
      latestAssistantIndex = i
    }
    if (latestUserIndex === -1 && role === 'user') {
      latestUserIndex = i
    }
    if (latestAssistantIndex !== -1 && latestUserIndex !== -1) break
  }

  const isInitialError = Boolean(normalizedSessionId) && messages.length === 0 && !isInitialLoading && messagesQuery.isError

  const forkSourceInfo = extractForkSourceInfo(resolvedSession?.metadata)
  const forkAnchorMessageId = forkSourceInfo?.anchorMessageId ?? null
  const hasInlineForkAnchor = Boolean(
    forkAnchorMessageId
    && messages.some(
      (item) =>
        item.id === forkAnchorMessageId
        || item.serverId === forkAnchorMessageId
        || item.turnId === forkAnchorMessageId,
    ),
  )

  const jumpButton = (
    <button
      {...touchFeedback}
      type="button"
      onClick={scroll.handleJumpToBottom}
      data-jump-to-bottom
      aria-label={m.v15_chat_backToBottom()}
      tabIndex={scroll.showJumpButton ? 0 : -1}
      style={{
        ...(hasBottomOverlay
          ? { bottom: (dockHeight > 0 ? dockHeight : 116) + 16 }
          : undefined),
      }}
      className={cn(
        'absolute left-1/2 z-10 grid size-9 -translate-x-1/2 place-items-center rounded-full border border-card-border bg-capsule text-ink shadow-[var(--capsule-shadow)] outline-none transition-[opacity,background-color] duration-150 hover:bg-capsule-hover focus-visible:bg-capsule-hover focus-visible:ring-2 focus-visible:ring-accent max-md:size-(--phone-hit-target)',
        !hasBottomOverlay && 'bottom-4',
        scroll.showJumpButton
          ? 'pointer-events-auto opacity-100 ease-out'
          : 'pointer-events-none opacity-0 ease-in',
      )}
    >
      <ArrowDown size={16} strokeWidth={1.65} aria-hidden="true" />
    </button>
  )

  const currentSessionTitle =
    sessionTitle?.trim()
    || resolvedSession?.title?.trim()
    || m.chat_untitledSession()
  const isForkDialogPending = Boolean(
    normalizedSessionId
    && forkDialogTurnId
    && sessionFork.isForkingTurn(normalizedBotId, normalizedSessionId, forkDialogTurnId),
  )
  const getGalleryItems = () =>
    collectTranscriptGalleryItems(
      messages,
      normalizedBotId,
      teamId,
      m.chat_unknownMessage(),
    )

  return (
    <MediaGalleryProvider getItems={getGalleryItems}>
      <ScrollArea
        data-slot="chat-scroll-root"
        overflowEdgeThreshold={{ yStart: 32 }}
        viewportRef={viewportRef}
        viewportClassName="[overflow-anchor:none]"
        overscroll="y"
        onScroll={scroll.handleScroll}
        targetScrollContainer
        className="min-h-0 flex-1"
      >
        <div
          className={cn(
            dense
              ? 'w-full px-4 pt-3 pb-3'
              : cn(COLUMN_CLASS, 'pt-[calc(var(--safe-top,0px)+var(--phone-bar-height,48px)+12px)] pb-6 md:pt-20'),
          )}
          style={bottomPaddingPx !== undefined ? { paddingBottom: bottomPaddingPx } : undefined}
        >
          {/* Keep the first row at the same height before and after pagination resolves. */}
          {(!dense || hasMoreOlder || loadingOlder) && !isInitialError && !isInitialLoading && (
            <div className="flex min-h-8 items-start justify-center text-center text-[13px] text-ink-3 select-none">
              {loadingOlder ? m.common_loading() : hasMoreOlder && snapshot?.loadOlderFailed ? (
                <div role="alert" className="flex items-center gap-2 text-ink-2">
                  {m.chat_loadOlderFailed()}
                  <Button size="xs" variant="secondary" onClick={scroll.loadOlder}>
                    {m.common_retry()}
                  </Button>
                </div>
              ) : null}
            </div>
          )}

          {forkSourceInfo && !hasInlineForkAnchor && !isInitialLoading && !isInitialError && (
            <ForkSourceDivider
              metadata={resolvedSession?.metadata}
              sessions={cachedBotSessions.data?.items}
              onSelectSession={onSelectSession}
            />
          )}

          {isInitialLoading ? (
            <div className="py-12 text-center text-[14px] text-ink-3 select-none">
              {m.common_loading()}
            </div>
          ) : isInitialError ? (
            <div
              role="alert"
              className="flex flex-col items-center justify-center gap-3 py-16 text-center"
            >
              <CircleAlert
                size={22}
                strokeWidth={1.65}
                className="text-danger"
                aria-hidden="true"
              />
              <p className="max-w-sm text-[14px] text-ink-2">
                {messagesQuery.error instanceof TypeError
                  ? m.common_networkError()
                  : formatLocalizedApiError(messagesQuery.error, m.common_loadFailed()).message}
              </p>
              <Button
                size="sm"
                variant="secondary"
                onClick={() => void messagesQuery.refetch()}
              >
                {m.common_retry()}
              </Button>
            </div>
          ) : (
            <div
              ref={listContainerRef}
              className="relative w-full"
              style={{ height: totalSize }}
            >
              {virtualItems.map((virtualRow) => {
                const msg = messages[virtualRow.index]
                if (!msg) return null
                const prevMsg = virtualRow.index > 0 ? messages[virtualRow.index - 1] : undefined
                const nextMsg = messages[virtualRow.index + 1]
                return (
                  <div
                    key={msg.id}
                    ref={virtualizer.measureElement}
                    data-index={virtualRow.index}
                    data-msg-key={msg.id}
                    style={{
                      transform: `translateY(${virtualRow.start}px)`,
                    }}
                    className="absolute inset-x-0 top-0 [contain:layout_style]"
                  >
                    <ScopedErrorBoundary resetKey={msg.id} compact>
                      {msg.role === 'user' ? (
                        <UserMessageItem
                          message={msg}
                          runtimeType={sessionRuntimeType}
                          // Attachments share the message frame. Acceptance binds the turn ID.
                          uploading={Boolean(
                            msg.attachments.length && msg.__optimistic && !msg.turnId && msg.invocationId
                            && nextMsg?.role === 'assistant' && nextMsg.streaming
                            && nextMsg.invocationId === msg.invocationId
                          )}
                          botId={normalizedBotId}
                          teamId={teamId}
                          dense={dense}
                          afterReply={prevMsg?.role === 'assistant'}
                          canEdit={
                            virtualRow.index === latestUserIndex && !blockTurns && !pendingTurn
                            && !readOnly
                            && !isSessionStreaming
                            && Boolean(normalizedSessionId)
                          }
                          editPending={pendingTurn === msg.turnId}
                          isEditing={Boolean(msg.turnId && editDraft.isEditing(msg.turnId))}
                          editDraftText={
                            msg.turnId ? editDraft.getEditDraft(msg.turnId)?.text : undefined
                          }
                          onLocateReply={msg.reply?.message_id && normalizedSessionId && workspace ? locateReply : undefined}
                          onBeginEdit={stableBeginEdit}
                          onChangeEditText={stableChangeEditText}
                          onCancelEdit={stableCancelEdit}
                          onSubmitEdit={stableSubmitEdit}
                          onOpenFile={onOpenFile ? stableOpenFile : undefined}
                        />
                      ) : msg.role === 'assistant' ? (
                        <AssistantMessageItem
                          message={msg}
                          botId={normalizedBotId}
                          botHandle={botHandle}
                          teamId={teamId}
                          dense={dense}
                          isLatest={virtualRow.index === latestAssistantIndex}
                          isSessionStreaming={isSessionStreaming}
                          canRetry={(msg.turnPosition !== 1 || prevMsg?.role === 'user') && !readOnly && !blockTurns && !pendingTurn && !isSessionStreaming && Boolean(normalizedSessionId)}
                          canFork={
                            !readOnly
                            && !isSessionStreaming
                            && Boolean(normalizedSessionId)
                            && Boolean(onSessionForked)
                          }
                          runtimeType={sessionRuntimeType}
                          managedModel={managedModel}
                          canManagePlan={canManagePlan}
                          isForking={Boolean(
                            normalizedSessionId
                            && msg.turnId
                            && sessionFork.isForkingTurn(normalizedBotId, normalizedSessionId, msg.turnId),
                          )}
                          onRetry={stableRetry}
                          onResetAgentSession={msg.id === lastMessageId ? onResetAgentSession : undefined}
                          onFork={stableFork}
                          onOpenFile={onOpenFile ? stableOpenFile : undefined}
                          onOpenBrowserPreview={onOpenBrowserPreview ? stableOpenBrowserPreview : undefined}
                          onOpenSubSession={onOpenSubSession ? stableOpenSubSession : undefined}
                          onSendPrompt={onSendPrompt ? stableSendPrompt : undefined}
                          onRespondApproval={readOnly ? undefined : stableRespondApproval}
                          onRespondUserInput={readOnly ? undefined : stableRespondUserInput}
                          onReportIssue={onReportIssue ? stableReportIssue : undefined}
                          onOpenPlan={onOpenPlan ? stableOpenPlan : undefined}
                          onOpenProviders={onOpenProviders ? stableOpenProviders : undefined}
                        />
                      ) : (
                        <SystemMessageItem message={msg} />
                      )}
                    </ScopedErrorBoundary>
                    {forkAnchorMessageId
                      && (msg.id === forkAnchorMessageId
                        || msg.serverId === forkAnchorMessageId
                        || msg.turnId === forkAnchorMessageId) && (
                        <ForkSourceDivider
                          metadata={resolvedSession?.metadata}
                          sessions={cachedBotSessions.data?.items}
                          onSelectSession={onSelectSession}
                        />
                      )}
                  </div>
                )
              })}
            </div>
          )}
        </div>
      </ScrollArea>

      {jumpButton}
      {reference?.scope === referenceScope && normalizedSessionId && transcript && (
        <ReplyContextDialog
          teamId={effectiveTeamId}
          botId={normalizedBotId}
          sessionId={normalizedSessionId}
          externalId={reference.id}
          transcript={transcript}
          onClose={() => setReference(null)}
        />
      )}

      <ChatForkDialog
        open={Boolean(forkDialogTurnId)}
        sessionTitle={currentSessionTitle}
        pending={isForkDialogPending}
        onOpenChange={(nextOpen) => {
          if (!nextOpen && !isForkDialogPending) {
            setForkDialogTurnId(null)
          }
        }}
        onConfirm={handleConfirmFork}
      />
    </MediaGalleryProvider>
  )
}
