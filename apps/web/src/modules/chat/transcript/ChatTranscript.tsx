import type { ChatMessage } from '@memohai/core/chat-engine'
import { Button, ScrollArea, cn, touchFeedback, type MenuAction } from '@memohai/ui'
import { useVirtualizer } from '@tanstack/react-virtual'
import { ArrowDown, CircleAlert } from 'lucide-react'
import { useEffect, useEffectEvent, useLayoutEffect, useRef, useState, type ReactNode, type RefObject } from 'react'
import { defaultFsBeaconBus } from '@/data'
import type { HistoryTarget } from '@/data/chat/chatTurn'
import type { useConversationTranscript } from '@/data/chat/transcript'
import { useMessages } from '@/infra/i18n'
import { formatLocalizedApiError } from '@/shared/feedback/toast-error'
import { ScopedErrorBoundary } from '@/shared/feedback/ScopedErrorBoundary'
import { createSafeVirtualMeasureElement, estimateMessageHeight } from '../messages/estimate-height'
import { GenUiHistoryProvider } from '../genui/view-state'
import {
  MediaGalleryProvider,
  resolveFileCardImageItem,
  type FileCardAttachment,
  type LightboxMediaItem,
} from '../file-card'
import { AssistantMessageItem } from './AssistantMessageItem'
import { escapeAttrValue, useSendFlight, type PendingSendTarget } from './send-flight'
import { SystemMessageItem } from './SystemMessageItem'
import { UserMessageItem } from './UserMessageItem'
import { useTranscriptScroll } from './useTranscriptScroll'

export type { ReportIssuePayload } from './AssistantMessageItem'

const COLUMN_CLASS = 'mx-auto w-full max-w-[860px] px-4 sm:px-6 lg:px-10'
const INITIAL_VIEWPORT_HEIGHT_ESTIMATE_PX = 760
const sharedSafeMeasure = createSafeVirtualMeasureElement({
  getItemKey: el => el.getAttribute('data-msg-key') ?? el.getAttribute('data-index'),
  maxScopes: 12,
})

function estimateRow(messages: readonly ChatMessage[], index: number, scopeKey: string) {
  const item = messages[index]
  if (!item) return 96
  const cached = sharedSafeMeasure.getCachedHeight(item.id, scopeKey)
  if (cached !== undefined && cached > 0) return cached
  if (item.role === 'assistant' && item.__optimistic && item.streaming && !item.messages.length) return 1
  return estimateMessageHeight(item, { afterReply: messages[index - 1]?.role === 'assistant' })
}

function collectTranscriptGalleryItems(
  messages: readonly ChatMessage[],
  botId: string,
  teamId: string,
  fallbackName: string,
): LightboxMediaItem[] {
  const items: LightboxMediaItem[] = []
  const seenSrc = new Set<string>()
  const appendAttachment = (attachment: FileCardAttachment) => {
    const item = resolveFileCardImageItem({ attachment, botId, teamId, fallbackName })
    if (!item || seenSrc.has(item.src)) return
    seenSrc.add(item.src)
    items.push(item)
  }
  for (const msg of messages) {
    if (msg.role === 'user') {
      for (const att of msg.attachments) appendAttachment(att)
    } else if (msg.role === 'assistant') {
      for (const block of msg.messages) {
        if (block.type !== 'attachments') continue
        for (const att of block.attachments) appendAttachment(att)
      }
    }
  }
  return items
}

export interface ChatTranscriptProps {
  readonly conversation: ReturnType<typeof useConversationTranscript>
  readonly botId: string
  readonly sessionId: string
  readonly teamId: string
  readonly bottomOverlay: ReactNode
  readonly historyActions?: (target: HistoryTarget) => MenuAction[]
}

// Conversation owns the keyed lifetime, including the draft's first send. The
// dock and virtual rows therefore never need a second notion of selection.
export function ChatTranscript(props: ChatTranscriptProps) {
  const [dockElevated, setDockElevated] = useState(false)
  const dockRef = useRef<HTMLDivElement>(null)
  const dockCardRef = useRef<HTMLDivElement>(null)
  const flightLayerRef = useRef<HTMLDivElement>(null)
  const dockHeightRef = useRef(0)
  const [dockHeight, setDockHeight] = useState(0)

  // offsetHeight ignores the shell's entrance scale and sidebar transforms.
  function measureDockHeightNow(): boolean {
    const el = dockCardRef.current
    if (!el) return false
    const next = Math.ceil(el.offsetHeight)
    if (next <= 0 || next === dockHeightRef.current) return false
    dockHeightRef.current = next
    setDockHeight(next)
    return true
  }
  useLayoutEffect(() => {
    const el = dockCardRef.current
    if (!el) return
    measureDockHeightNow()
    if (typeof ResizeObserver === 'undefined') return
    const observer = new ResizeObserver(measureDockHeightNow)
    observer.observe(el)
    return () => observer.disconnect()
  }, [])

  return (
    <div className="relative flex min-h-0 flex-1 flex-col">
      <GenUiHistoryProvider>
        <ChatTranscriptScopedBody
          {...props}
          dockHeight={dockHeight}
          dockRef={dockRef}
          flightLayerRef={flightLayerRef}
          onMeasureDockHeightNow={measureDockHeightNow}
          onDockElevatedChange={setDockElevated}
        />
      </GenUiHistoryProvider>
      <div
        ref={dockRef}
        data-dock-elevated={dockElevated}
        data-ime-dock=""
        className="pointer-events-none absolute inset-x-0 bottom-0 z-10"
      >
        <div aria-hidden="true" className="absolute top-6 right-2 bottom-0 left-0 bg-page" />
        <div ref={dockCardRef} className={cn(COLUMN_CLASS, 'relative max-md:px-2 pb-(--composer-bottom) md:pb-5 md:has-[[data-composer-tools]]:pb-1')}>
          <div className="pointer-events-auto relative">{props.bottomOverlay}</div>
        </div>
      </div>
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
  readonly dockRef: RefObject<HTMLDivElement | null>
  readonly flightLayerRef: RefObject<HTMLDivElement | null>
  readonly onMeasureDockHeightNow: () => boolean
  readonly onDockElevatedChange: (elevated: boolean) => void
}

function ChatTranscriptScopedBody({
  botId, sessionId, teamId, conversation, historyActions,
  dockHeight, dockRef, flightLayerRef, onMeasureDockHeightNow, onDockElevatedChange,
}: ChatTranscriptScopedBodyProps) {
  const m = useMessages()
  const scopeKey = `${botId}:${sessionId}`
  const { messages, history, loadingOlder, onOlder, loadOlderFailed, loadingWork } = conversation
  const isSessionStreaming = messages.some(item => item.streaming)
  const isInitialLoading = !messages.length && history.isLoading
  const isInitialError = !messages.length && history.isError
  const latestAssistantIndex = messages.findLastIndex(message => message.role === 'assistant')

  // Streaming deltas must not re-notify the workspace of completed tool calls.
  const observedToolIdsRef = useRef(new Set<string>())
  useEffect(() => {
    const seen = observedToolIdsRef.current
    for (let i = messages.length - 1; i >= 0; i -= 1) {
      const msg = messages[i]
      if (!msg || msg.role !== 'assistant') continue
      let anyNewInMsg = false
      for (const block of msg.messages) {
        if (block.type !== 'tool' || !block.done) continue
        const key = `${botId}:${block.toolCallId || block.id}`
        if (seen.has(key)) continue
        seen.add(key)
        anyNewInMsg = true
        defaultFsBeaconBus.observeCompletedToolCall(botId, block)
      }
      if (!anyNewInMsg && !msg.streaming) break
    }
  }, [messages, botId])

  const viewportRef = useRef<HTMLDivElement>(null)
  const listContainerRef = useRef<HTMLDivElement>(null)
  const sendFlight = useSendFlight()
  const bottomPaddingPx = (dockHeight || 116) + 24
  const [initialOffset] = useState(() => Math.max(0,
    messages.reduce((total, _, index) => total + estimateRow(messages, index, scopeKey), 0) - INITIAL_VIEWPORT_HEIGHT_ESTIMATE_PX,
  ))
  const isPinnedRef = useRef<() => boolean>(() => true)
  // eslint-disable-next-line react-hooks/incompatible-library -- The virtualizer owns its mutable measurements outside React.
  const virtualizer = useVirtualizer({
    count: messages.length,
    getScrollElement: () => viewportRef.current,
    initialOffset,
    initialRect: { width: 0, height: dockHeight > 0 ? INITIAL_VIEWPORT_HEIGHT_ESTIMATE_PX : 0 },
    estimateSize: index => estimateRow(messages, index, scopeKey),
    getItemKey: index => messages[index]?.id ?? index,
    measureElement: (el, _entry, instance) => {
      const rawIdx = Number(el.getAttribute('data-index') ?? '0')
      return sharedSafeMeasure.measureElement(el, Number.isFinite(rawIdx) ? rawIdx : 0, scopeKey, instance.options.estimateSize)
    },
    useAnimationFrameWithResizeObserver: false,
    scrollPaddingStart: 80,
    scrollPaddingEnd: bottomPaddingPx,
    overscan: 3,
  })
  const totalSize = virtualizer.getTotalSize()
  const virtualItems = virtualizer.getVirtualItems()
  const scroll = useTranscriptScroll({
    scopeKey, viewportRef, listContainerRef,
    firstMessageId: messages[0]?.id ?? '',
    lastMessageId: messages.at(-1)?.id ?? '',
    messageCount: messages.length,
    totalSize, isInitialLoading,
    // History work rows arrive after the text. Follow their initial height, not later disclosure clicks.
    isStreaming: isSessionStreaming || loadingWork,
    scrollToBottomSignal: 0,
    dockHeight,
    hasBottomOverlay: true,
    canLoadOlder: !!onOlder && !loadingOlder,
    onResetScope: key => sharedSafeMeasure.touchScope(key),
    onScrollToEndIndex: index => virtualizer.scrollToIndex(index, { align: 'end' }),
    loadOlderFailed,
    onLoadOlder: async () => (await onOlder?.()) ?? 0,
  })

  const measureDockHeight = useEffectEvent(() => onMeasureDockHeightNow())
  const syncDockElevatedToParent = useEffectEvent((elevated: boolean) => onDockElevatedChange(elevated))
  useLayoutEffect(() => {
    isPinnedRef.current = scroll.isPinned
    virtualizer.shouldAdjustScrollPositionOnItemSizeChange = (item, _delta, instance) => {
      if (isPinnedRef.current()) return false
      // Only compensate for disclosures strictly above the visible viewport.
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
  }, [sendFlight, isInitialLoading, isInitialError])

  const flightFallbackRafRef = useRef<number | null>(null)
  const clearFlightFallbackRaf = useEffectEvent(() => {
    if (flightFallbackRafRef.current !== null) {
      cancelAnimationFrame(flightFallbackRafRef.current)
      flightFallbackRafRef.current = null
    }
  })
  useEffect(() => () => clearFlightFallbackRaf(), [])
  const playPendingSendFlight = useEffectEvent((target: PendingSendTarget) => {
    if (!sendFlight || !listContainerRef.current || !viewportRef.current) return
    scroll.pinAndFlushToBottom()
    sendFlight.play(scopeKey, target.messageId, dockRef.current, flightLayerRef.current)
  })
  const scrollToLastRowForFlight = useEffectEvent(() => {
    scroll.pinAndFlushToBottom()
    virtualizer.scrollToIndex(messages.length - 1, { align: 'end' })
  })
  const remeasureRowForFlight = useEffectEvent((el: HTMLElement) => virtualizer.measureElement(el))

  // Start the send flight only once the dock and virtual row agree on their heights.
  useLayoutEffect(() => {
    if (!sendFlight || messages.length === 0) return
    const target = sendFlight.findPendingTarget(scopeKey, messages)
    if (!target) {
      clearFlightFallbackRaf()
      return
    }
    const list = listContainerRef.current
    if (!list || !viewportRef.current) return
    const selector = `[data-msg-row="${escapeAttrValue(target.messageId)}"]`
    const row = list.querySelector<HTMLElement>(selector)
    const scheduleFlightFallback = () => {
      if (flightFallbackRafRef.current !== null) return
      flightFallbackRafRef.current = requestAnimationFrame(() => {
        flightFallbackRafRef.current = null
        if (!listContainerRef.current?.querySelector(selector)) return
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
    const wrapper = row.closest<HTMLElement>('[data-msg-key]')
    if (wrapper) {
      const index = Number(wrapper.getAttribute('data-index') ?? '-1')
      const item = virtualItems.find(entry => entry.index === index)
      const height = wrapper.offsetHeight
      if (item && height > 0 && Math.abs(height - item.size) > 0.5) {
        row.style.visibility = 'hidden'
        remeasureRowForFlight(wrapper)
        scheduleFlightFallback()
        return
      }
    }
    playPendingSendFlight(target)
  }, [scopeKey, messages, totalSize, sendFlight, virtualItems, dockHeight])

  const getGalleryItems = () => collectTranscriptGalleryItems(messages, botId, teamId, m.chat_unknownMessage())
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
          className={cn(COLUMN_CLASS, 'pt-[calc(var(--safe-top,0px)+var(--phone-bar-height,48px)+12px)] pb-6 md:pt-20')}
          style={{ paddingBottom: bottomPaddingPx }}
        >
          {isInitialLoading ? (
            <div className="py-12 text-center text-[14px] text-ink-3 select-none" aria-busy="true">
              {m.common_loading()}
            </div>
          ) : isInitialError ? (
            <div role="alert" className="flex flex-col items-center justify-center gap-3 py-16 text-center">
              <CircleAlert size={22} strokeWidth={1.65} className="text-danger" aria-hidden="true" />
              <p className="max-w-sm text-[14px] text-ink-2">
                {history.error instanceof TypeError ? m.common_networkError() : formatLocalizedApiError(history.error, m.common_loadFailed()).message}
              </p>
              <Button size="sm" variant="secondary" onClick={() => void history.refetch()}>{m.common_retry()}</Button>
            </div>
          ) : (
            <>
              <div className="flex min-h-8 items-start justify-center text-center text-[13px] text-ink-3 select-none">
                {loadingOlder ? m.common_loading() : onOlder && loadOlderFailed ? (
                  <div role="alert" className="flex items-center gap-2 text-ink-2">
                    {m.chat_loadOlderFailed()}
                    <Button size="xs" variant="secondary" onClick={scroll.loadOlder}>{m.common_retry()}</Button>
                  </div>
                ) : null}
              </div>
              <div ref={listContainerRef} className="relative w-full" style={{ height: totalSize }}>
                {virtualItems.map(({ index, start }) => {
                  const msg = messages[index]
                  if (!msg) return null
                  const target = conversation.historyTargets.get(msg.id)
                  const actions = target && historyActions?.(target)
                  return (
                    <div
                      key={msg.id}
                      ref={virtualizer.measureElement}
                      data-index={index}
                      data-msg-key={msg.id}
                      style={{ transform: `translateY(${start}px)` }}
                      className="absolute inset-x-0 top-0 [contain:layout_style]"
                    >
                      <ScopedErrorBoundary resetKey={msg.id} compact>
                        {msg.role === 'user' ? (
                          <UserMessageItem
                            message={msg}
                            historyActions={actions}
                            botId={botId}
                            teamId={teamId}
                            afterReply={messages[index - 1]?.role === 'assistant'}
                          />
                        ) : msg.role === 'assistant' ? (
                          <AssistantMessageItem
                            message={msg}
                            historyActions={actions}
                            botId={botId}
                            teamId={teamId}
                            isLatest={index === latestAssistantIndex}
                            isSessionStreaming={isSessionStreaming}
                          />
                        ) : <SystemMessageItem message={msg} />}
                      </ScopedErrorBoundary>
                    </div>
                  )
                })}
              </div>
            </>
          )}
        </div>
      </ScrollArea>
      <button
        {...touchFeedback}
        type="button"
        onClick={scroll.handleJumpToBottom}
        data-jump-to-bottom
        aria-label={m.v15_chat_backToBottom()}
        tabIndex={scroll.showJumpButton ? 0 : -1}
        style={{ bottom: bottomPaddingPx - 8 }}
        className={cn(
          'absolute left-1/2 z-10 grid size-9 -translate-x-1/2 place-items-center rounded-full border border-card-border bg-capsule text-ink shadow-[var(--capsule-shadow)] outline-none transition-[opacity,background-color] duration-150 hover:bg-capsule-hover focus-visible:bg-press focus-visible:ring-2 focus-visible:ring-accent max-md:size-(--phone-hit-target)',
          scroll.showJumpButton ? 'pointer-events-auto opacity-100 ease-out' : 'pointer-events-none opacity-0 ease-in',
        )}
      >
        <ArrowDown size={16} strokeWidth={1.65} aria-hidden="true" />
      </button>
    </MediaGalleryProvider>
  )
}
