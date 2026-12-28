import { ChatOutcome, type ChatPosition } from '@memoh/api-sdk';
import { Button, Spinner, cn } from '@memoh/ui';
import { Markdown } from '@memoh/ui/markdown';
import { memo, useMemo, useState, type ReactNode } from 'react';
import { useMessages } from '#shared/i18n';
import { useActiveTenantId, useActiveTenantUserId } from '#shared/session/tenantStore';
import { useWorkRows, type DisplayRow } from './chatBranches';
import type { ChatSession } from './chatHistory';
import type { ChatRow } from './chatTurn';
import { AnsweredAskView } from './ChatAskForm';
import { WorkRow } from './ChatWork';
import { VirtualTranscript } from './VirtualTranscript';

function NestingFrame({ depth, children }: { depth?: number; children: ReactNode }) {
  if (!depth) return children;
  if (depth === 1) {
    return (
      <div data-nesting-depth="1" className="ml-2 border-l border-line pl-3.5">
        {children}
      </div>
    );
  }
  return (
    <div data-nesting-depth="2" className="ml-2 border-l border-line pl-3.5">
      <div className="ml-2 border-l border-line pl-3.5">{children}</div>
    </div>
  );
}

const MessageRow = memo(function MessageRow({
  content,
  suppressHeading = false,
}: Pick<ChatRow, 'content'> & { suppressHeading?: boolean }) {
  const m = useMessages();
  switch (content.case) {
    case 'user':
      return (
        <div className="ml-auto w-fit max-w-[90%] rounded-[18px] bg-hover px-4 py-2.5 sm:max-w-[80%]">
          <span className="sr-only">{m.chat_turn_you()}</span>
          <p dir="auto" className="whitespace-pre-wrap [overflow-wrap:anywhere]">
            {content.value.text}
          </p>
        </div>
      );
    case 'answeredAsk':
      return <AnsweredAskView answered={content.value} />;
    case 'preview':
    case 'commentary':
    case 'finalText':
      return content.value ? (
        <div className="min-w-0">
          {!suppressHeading && (
            <p className="mb-1 text-[12px] font-medium text-ink-3">
              {content.case === 'commentary' ? m.chat_turn_commentary() : m.chat_turn_assistant()}
            </p>
          )}
          <Markdown content={content.value} isStreaming={content.case === 'preview'} dense />
        </div>
      ) : null;
    case 'failureNotice':
      return (
        <div
          role="alert"
          className="rounded-panel border border-danger/25 bg-danger/5 px-3.5 py-2.5 text-[13px] whitespace-pre-wrap text-danger [overflow-wrap:anywhere]"
        >
          {content.value}
        </div>
      );
    case 'outcome': {
      const messages: Partial<Record<ChatOutcome, string>> = {
        [ChatOutcome.SUCCESS]: m.chat_turn_done(),
        [ChatOutcome.FAILED]: m.chat_turn_failure(),
        [ChatOutcome.CANCELLED]: m.chat_turn_cancelled(),
        [ChatOutcome.INTERRUPTED]: m.chat_turn_cutoff(),
        [ChatOutcome.MAX_TOKENS]: m.chat_turn_limit(),
        [ChatOutcome.CONTENT_FILTER]: m.chat_turn_filtered(),
        [ChatOutcome.INCOMPLETE]: m.chat_turn_incomplete(),
        [ChatOutcome.UPSTREAM_FAILED]: m.chat_turn_upstream(),
        [ChatOutcome.DEADLINE_EXCEEDED]: m.chat_turn_timeout(),
        [ChatOutcome.REQUEST_LIMIT]: m.chat_turn_requestLimit(),
        [ChatOutcome.TOOL_LIMIT]: m.chat_turn_toolLimit(),
      };
      if (!messages[content.value]) return null;
      const muted = content.value === ChatOutcome.SUCCESS || content.value === ChatOutcome.CANCELLED;
      const failed = content.value === ChatOutcome.FAILED || content.value === ChatOutcome.UPSTREAM_FAILED;
      return (
        <div
          className={cn(
            'flex items-center gap-3 text-[12px]',
            muted ? 'text-ink-3' : failed ? 'text-danger' : 'text-status-warning',
          )}
        >
          <span className="h-px flex-1 bg-line" aria-hidden="true" />
          {messages[content.value]}
          <span className="h-px flex-1 bg-line" aria-hidden="true" />
        </div>
      );
    }
    default:
      return null;
  }
});

interface TranscriptProps {
  session: ChatSession;
  revertClock: bigint;
  headCommitIndex: bigint;
  nextBefore?: ChatPosition;
  stableItems: ChatRow[];
  tailItems: ChatRow[];
  readOnly: boolean;
  sentVersion: number;
  onWorkConflict: (clock: bigint) => void;
  onAccessLost?: () => void;
  status?: string;
  children?: ReactNode;
  onOlder?: () => void;
  loadingOlder: boolean;
}

export function ChatTranscript(props: TranscriptProps) {
  const { session, revertClock, readOnly } = props;
  const tenantId = useActiveTenantId();
  const userId = useActiveTenantUserId();
  if (tenantId !== session.tenantId || userId !== session.userId) return null;
  return (
    <TranscriptWindow key={`${tenantId}:${userId}:${session.conversationId}:${revertClock}:${readOnly}`} {...props} />
  );
}

function TranscriptWindow({
  session,
  revertClock,
  headCommitIndex,
  nextBefore,
  stableItems,
  tailItems,
  readOnly,
  sentVersion,
  onWorkConflict,
  onAccessLost,
  onOlder,
  loadingOlder,
  children,
  status,
}: TranscriptProps) {
  const m = useMessages();
  const [following, setFollowing] = useState(true);
  const [jump, setJump] = useState(0);
  const [reading, setReading] = useState({ stableItems, headCommitIndex, sentVersion });
  // Keep the last contiguous window while reading. Its end is not the live tail.
  const detached =
    !following &&
    sentVersion === reading.sentVersion &&
    !!nextBefore &&
    nextBefore.commitIndex > reading.headCommitIndex &&
    reading.stableItems.length > 0 &&
    (stableItems[0]?.pos?.commitIndex ?? nextBefore.commitIndex) > reading.headCommitIndex;
  if (
    !detached &&
    (reading.stableItems !== stableItems ||
      reading.headCommitIndex !== headCommitIndex ||
      reading.sentVersion !== sentVersion)
  )
    setReading({ stableItems, headCommitIndex, sentVersion });
  const visible = detached ? reading.stableItems : stableItems;
  const { display, disclosure, openWorkKey, openWorkExpanded } = useWorkRows(visible, {
    session,
    revertClock,
    active: !readOnly,
    onWorkConflict,
    onAccessLost,
  });
  const canPage = !readOnly && !detached && !!(onOlder || loadingOlder);
  const hasIntro = !!children && display.length === 0;
  const tail = detached ? [] : tailItems;
  const showStatus = !!status && !detached;
  const trailingOpenGroup =
    !!openWorkKey &&
    visible.length > 0 &&
    (visible.at(-1)?.key === openWorkKey || (visible.at(-1)?.content.case === 'tool' && !visible.at(-1)?.pos));
  const projectedTail = useMemo(() => {
    if (!trailingOpenGroup) return tail.map((row, index) => ({ key: row.key, index, depth: 0 }));
    const out: { key: string; index: number; depth: number; parentKey?: string }[] = [];
    let attachedToOpen = true;
    for (let index = 0; index < tail.length; index += 1) {
      const row = tail[index];
      const isWork = row.content.case === 'tool' || row.content.case === 'reasoningText';
      if (attachedToOpen && isWork) {
        if (openWorkExpanded) out.push({ key: row.key, index, depth: 1, parentKey: openWorkKey });
      } else {
        attachedToOpen = false;
        out.push({ key: row.key, index, depth: 0 });
      }
    }
    return out;
  }, [tail, trailingOpenGroup, openWorkExpanded, openWorkKey]);
  // The layout depends on the tail's identities, not on each text delta.
  const [slots, setSlots] = useState(() => projectedTail);
  if (
    slots.length !== projectedTail.length ||
    slots.some(
      (slot, i) =>
        projectedTail[i].key !== slot.key ||
        projectedTail[i].index !== slot.index ||
        projectedTail[i].depth !== slot.depth,
    )
  ) {
    setSlots(projectedTail);
  }
  const rows = useMemo(
    () => [
      ...(canPage ? [{ key: 'older', anchorable: false }] : []),
      ...(hasIntro ? [{ key: 'intro', anchorable: false }] : []),
      ...display,
      ...slots,
      ...(showStatus ? [{ key: 'status', anchorable: false }] : []),
    ],
    [canPage, hasIntro, display, slots, showStatus],
  );
  function renderRow(index: number) {
    const slot = rows[index];
    if (slot.key === 'older')
      return (
        <div className="flex justify-center">
          <Button
            size="xs"
            variant="ghost"
            disabled={!onOlder || loadingOlder}
            loading={loadingOlder}
            onClick={onOlder}
          >
            {m.chat_turn_older()}
          </Button>
        </div>
      );
    if (slot.key === 'intro') return children;
    if (slot.key === 'status')
      return (
        <output className="flex items-center gap-2 text-[13px] text-ink-3">
          <Spinner size="sm" />
          {status}
        </output>
      );
    const tailEntry = 'index' in slot ? slot : undefined;
    const baseRow: DisplayRow | undefined = tailEntry ? tail[tailEntry.index] : 'content' in slot ? slot : undefined;
    if (!baseRow) return null;
    const row: DisplayRow = tailEntry && tailEntry.depth ? { ...baseRow, depth: tailEntry.depth } : baseRow;
    const kind = row.content.case;
    if (!row.page && kind !== 'tool' && kind !== 'work' && kind !== 'progress' && kind !== 'reasoningText') {
      const prevSlot = index > 0 ? rows[index - 1] : undefined;
      const prevRow: DisplayRow | undefined = prevSlot
        ? 'index' in prevSlot
          ? tail[prevSlot.index]
          : 'content' in prevSlot
            ? prevSlot
            : undefined
        : undefined;
      const prevKind = prevRow?.content.case;
      const suppressHeading =
        (kind === 'finalText' || kind === 'preview') && (prevKind === 'finalText' || prevKind === 'preview');
      return <MessageRow content={row.content} suppressHeading={suppressHeading} />;
    }
    const control =
      !readOnly && (kind === 'tool' || kind === 'reasoningText')
        ? disclosure(row.previewKey ?? row.key, row.key.startsWith('reasoning:'))
        : row.disclosure;
    return (
      <NestingFrame depth={row.depth}>
        <WorkRow row={row} control={control} />
      </NestingFrame>
    );
  }
  return (
    <div className="relative min-h-0 flex-1" data-sentry-block="">
      <VirtualTranscript
        rows={rows}
        detached={detached}
        renderRow={renderRow}
        resetKey={`${sentVersion}:${jump}`}
        onFollowChange={(follow) => {
          if (!detached) setFollowing(follow);
        }}
        onNearStart={canPage && !loadingOlder ? onOlder : undefined}
        label={m.chat_nav_label()}
      />
      {detached && (
        <div className="absolute inset-x-0 bottom-2 flex justify-center">
          <Button
            variant="secondary"
            size="sm"
            onClick={() => {
              setFollowing(true);
              setJump((value) => value + 1);
            }}
          >
            {m.chat_turn_latest()}
          </Button>
        </div>
      )}
    </div>
  );
}
