import { ChatOutcome } from '@memoh/api-sdk';
import { Button, Spinner } from '@memoh/ui';
import { Markdown } from '@memoh/ui/markdown';
import { memo, useLayoutEffect, useRef, type ReactNode } from 'react';
import { useMessages } from '#shared/i18n';
import { useActiveTenantId, useActiveTenantUserId } from '#shared/session/tenantStore';
import { ProgressNote, ToolRow, WorkGroupView } from './ChatWork';
import type { ChatSession } from './chatHistory';
import type { ChatRow } from './chatTurn';

const FOLLOW_THRESHOLD = 48;

interface ScrollState {
  follow: boolean;
  anchor: { key: string; element: HTMLElement; offset: number } | null;
  firstKey: string;
  signal: string;
  scrollHeight: number;
}

type ScrollAnchor = NonNullable<ScrollState['anchor']>;

function rowElements(node: HTMLElement) {
  return Array.from(node.querySelectorAll<HTMLElement>('[data-row-key]'));
}

function visibleAnchor(node: HTMLElement): ScrollAnchor | null {
  const top = node.getBoundingClientRect().top;
  const bottom = node.getBoundingClientRect().bottom;
  const row = rowElements(node).find((element) => {
    const rect = element.getBoundingClientRect();
    return rect.bottom > top && rect.top < bottom;
  });
  const key = row?.dataset.rowKey;
  return row && key ? { key, element: row, offset: row.getBoundingClientRect().top - top } : null;
}

function restoreAnchor(node: HTMLElement, anchor: ScrollAnchor) {
  if (!anchor.element.isConnected) {
    const row = rowElements(node).find(
      ({ dataset }) => dataset.rowKey === anchor.key || dataset.previewKey === anchor.key,
    );
    if (!row?.dataset.rowKey) return false;
    anchor.element = row;
    anchor.key = row.dataset.rowKey;
  }
  const delta = anchor.element.getBoundingClientRect().top - node.getBoundingClientRect().top - anchor.offset;
  if (delta !== 0) node.scrollTop += delta;
  return true;
}

function syncViewport(node: HTMLDivElement, items: ChatRow[], signal: string, state: ScrollState) {
  const firstKey = items[0]?.key ?? '';
  const prepended = !!state.firstKey && firstKey !== state.firstKey && items.some((row) => row.key === state.firstKey);
  const structural = prepended || signal !== state.signal;
  if (prepended) {
    const restored = state.anchor ? restoreAnchor(node, state.anchor) : false;
    if (!restored) {
      const delta = node.scrollHeight - state.scrollHeight;
      if (delta > 0) node.scrollTop += delta;
      state.anchor = null;
    }
    state.follow = node.scrollHeight - node.scrollTop - node.clientHeight < 1;
    if (state.follow) state.anchor = null;
    else if (!state.anchor) state.anchor = visibleAnchor(node);
  } else if (state.follow) {
    node.scrollTop = node.scrollHeight;
    state.anchor = null;
  } else if (state.anchor && (structural || !state.anchor.element.isConnected)) {
    if (!restoreAnchor(node, state.anchor)) state.anchor = visibleAnchor(node);
  }
  state.firstKey = firstKey;
  state.signal = signal;
  state.scrollHeight = node.scrollHeight;
}

const TranscriptRow = memo(
  function TranscriptRow({
    row,
    session,
    revertClock,
    active,
  }: {
    row: ChatRow;
    session: ChatSession;
    revertClock: bigint;
    active: boolean;
  }) {
    const m = useMessages();
    const content = row.content;
    let body: ReactNode = null;
    switch (content.case) {
      case 'user':
        body = (
          <div className="ml-auto w-fit max-w-[90%] rounded-[18px] bg-hover px-4 py-2.5 sm:max-w-[80%]">
            <span className="sr-only">{m.chat_turn_you()}</span>
            <p dir="auto" className="whitespace-pre-wrap [overflow-wrap:anywhere]">
              {content.value.text}
            </p>
          </div>
        );
        break;
      case 'preview':
      case 'commentary':
      case 'finalText':
        if (content.value) {
          body = (
            <div className="min-w-0">
              <p className="mb-1 text-[12px] leading-5 font-medium text-ink-3">
                {content.case === 'commentary' ? m.chat_turn_commentary() : m.chat_turn_assistant()}
              </p>
              <Markdown content={content.value} isStreaming={content.case === 'preview'} dense />
            </div>
          );
        }
        break;
      case 'tool':
        body = <ToolRow tool={content.value} />;
        break;
      case 'progress':
        body = <ProgressNote text={content.value} />;
        break;
      case 'failureNotice':
        if (content.value.trim()) {
          body = (
            <p dir="auto" className="text-[13px] leading-5 whitespace-pre-wrap text-danger [overflow-wrap:anywhere]">
              {content.value}
            </p>
          );
        }
        break;
      case 'outcome': {
        if (row.hasNotice) break;
        const meta: Partial<Record<ChatOutcome, { label: string; tone: string }>> = {
          [ChatOutcome.SUCCESS]: { label: m.chat_turn_done(), tone: 'text-ink-3' },
          [ChatOutcome.FAILED]: { label: m.chat_turn_failure(), tone: 'text-danger' },
          [ChatOutcome.CANCELLED]: { label: m.chat_turn_cancelled(), tone: 'text-ink-3' },
          [ChatOutcome.INTERRUPTED]: { label: m.chat_turn_cutoff(), tone: 'text-status-warning' },
          [ChatOutcome.MAX_TOKENS]: { label: m.chat_turn_limit(), tone: 'text-status-warning' },
          [ChatOutcome.CONTENT_FILTER]: { label: m.chat_turn_filtered(), tone: 'text-status-warning' },
          [ChatOutcome.INCOMPLETE]: { label: m.chat_turn_incomplete(), tone: 'text-status-warning' },
          [ChatOutcome.DEADLINE_EXCEEDED]: { label: m.chat_turn_timeout(), tone: 'text-status-warning' },
          [ChatOutcome.UPSTREAM_FAILED]: { label: m.chat_turn_upstream(), tone: 'text-danger' },
          [ChatOutcome.REQUEST_LIMIT]: { label: m.chat_turn_requestLimit(), tone: 'text-status-warning' },
          [ChatOutcome.TOOL_LIMIT]: { label: m.chat_turn_toolLimit(), tone: 'text-status-warning' },
        };
        const item = meta[content.value];
        if (item) {
          body = (
            <div className="flex items-center gap-3 text-[12px] leading-5">
              <span className={item.tone}>{item.label}</span>
              <span className="h-px min-w-4 flex-1 bg-line" aria-hidden="true" />
            </div>
          );
        }
        break;
      }
      case 'work':
        body = <WorkGroupView session={session} revertClock={revertClock} group={content.value} active={active} />;
        break;
      default:
        break;
    }
    return body ? (
      <div data-row-key={row.key} data-preview-key={row.previewKey}>
        {body}
      </div>
    ) : null;
  },
  (previous, next) =>
    previous.row.key === next.row.key &&
    previous.row.previewKey === next.row.previewKey &&
    previous.row.content === next.row.content &&
    previous.row.hasNotice === next.row.hasNotice &&
    previous.session === next.session &&
    previous.revertClock === next.revertClock &&
    previous.active === next.active,
);

export function ChatTranscript({
  session,
  revertClock,
  items,
  status,
  children,
  onOlder,
  loadingOlder,
}: {
  session: ChatSession;
  revertClock: bigint;
  items: ChatRow[];
  status?: string;
  children?: ReactNode;
  onOlder?: () => void;
  loadingOlder: boolean;
}) {
  const m = useMessages();
  const activeTenantId = useActiveTenantId();
  const activeUserId = useActiveTenantUserId();
  const active = activeTenantId === session.tenantId && activeUserId === session.userId;
  const viewportRef = useRef<HTMLDivElement>(null);
  const contentRef = useRef<HTMLDivElement>(null);
  const scrollRef = useRef<ScrollState>({ follow: true, anchor: null, firstKey: '', signal: '', scrollHeight: 0 });
  const resetRef = useRef('');
  const resetKey = JSON.stringify([session.tenantId, session.userId, session.conversationId, revertClock.toString()]);
  const layoutSignal = JSON.stringify([
    items.length,
    items[0]?.key ?? '',
    items[items.length - 1]?.key ?? '',
    status ?? '',
    loadingOlder,
    children != null,
  ]);

  useLayoutEffect(() => {
    const node = viewportRef.current;
    if (!node) return;
    if (resetRef.current !== resetKey) {
      resetRef.current = resetKey;
      scrollRef.current = { follow: true, anchor: null, firstKey: '', signal: '', scrollHeight: 0 };
    }
    syncViewport(node, items, layoutSignal, scrollRef.current);
  }, [items, layoutSignal, resetKey]);

  useLayoutEffect(() => {
    const node = viewportRef.current;
    const content = contentRef.current;
    let observer: ResizeObserver | undefined;
    if (node && content && typeof ResizeObserver !== 'undefined') {
      observer = new ResizeObserver(() => {
        const state = scrollRef.current;
        if (state.follow) node.scrollTop = node.scrollHeight;
        else if (state.anchor) restoreAnchor(node, state.anchor);
      });
      observer.observe(node);
      observer.observe(content);
    }
    return () => observer?.disconnect();
  }, []);

  function handleScroll() {
    const node = viewportRef.current;
    if (!node) return;
    const atBottom = node.scrollHeight - node.scrollTop - node.clientHeight < FOLLOW_THRESHOLD;
    scrollRef.current.follow = atBottom;
    scrollRef.current.anchor = atBottom ? null : visibleAnchor(node);
  }

  function loadOlder() {
    const node = viewportRef.current;
    if (!node || !onOlder || loadingOlder) return;
    scrollRef.current.follow = false;
    scrollRef.current.anchor = visibleAnchor(node);
    onOlder();
  }

  return (
    <div
      ref={viewportRef}
      className="scroll-thin min-h-0 flex-1 overflow-y-auto overscroll-contain"
      style={{ overflowAnchor: 'none' }}
      onScroll={handleScroll}
    >
      <div
        ref={contentRef}
        className="mx-auto flex min-h-full w-full max-w-3xl flex-col justify-center px-4 py-5 sm:px-6"
      >
        {(onOlder || loadingOlder) && (
          <div className="flex justify-center pb-3">
            <Button
              variant="ghost"
              size="xs"
              loading={loadingOlder}
              disabled={!onOlder || loadingOlder}
              onClick={loadOlder}
            >
              {m.chat_turn_older()}
            </Button>
          </div>
        )}
        {children}
        <div
          role="log"
          data-sentry-block=""
          aria-label={m.chat_nav_label()}
          className="space-y-4 text-[14.5px] leading-6 text-ink"
        >
          {items.map((row) => (
            <TranscriptRow
              key={`${resetKey}:${row.key}`}
              row={row}
              session={session}
              revertClock={revertClock}
              active={active}
            />
          ))}
          {status && (
            <output className="flex items-center gap-2 text-[13px] text-ink-3">
              <Spinner size="sm" />
              {status}
            </output>
          )}
        </div>
      </div>
    </div>
  );
}
