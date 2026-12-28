import { ChatOutcome, type ChatPosition } from '@memoh/api-sdk';
import { Button, Spinner, cn } from '@memoh/ui';
import { Markdown } from '@memoh/ui/markdown';
import { memo, useMemo, useState, type ReactNode } from 'react';
import { useMessages } from '#shared/i18n';
import { useActiveTenantId, useActiveTenantUserId } from '#shared/session/tenantStore';
import { useWorkRows, type DisplayRow } from './chatBranches';
import type { ChatSession } from './chatHistory';
import type { ChatRow } from './chatTurn';
import { WorkRow } from './ChatWork';
import { VirtualTranscript } from './VirtualTranscript';

const MessageRow = memo(function MessageRow({ content }: Pick<ChatRow, 'content'>) {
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
    case 'preview':
    case 'commentary':
    case 'finalText':
      return content.value ? (
        <div className="min-w-0">
          <p className="mb-1 text-[12px] font-medium text-ink-3">
            {content.case === 'commentary' ? m.chat_turn_commentary() : m.chat_turn_assistant()}
          </p>
          <Markdown content={content.value} isStreaming={content.case === 'preview'} dense />
        </div>
      ) : null;
    case 'failureNotice':
      return (
        <p role="alert" className="text-[13px] whitespace-pre-wrap text-danger [overflow-wrap:anywhere]">
          {content.value}
        </p>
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
  const { display, disclosure } = useWorkRows(visible, {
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
  // The layout depends on the tail's identities, not on each text delta.
  const [slots, setSlots] = useState(() => tail.map(({ key }, index) => ({ key, index })));
  if (slots.length !== tail.length || slots.some(({ key, index }) => tail[index].key !== key)) {
    setSlots(tail.map(({ key }, index) => ({ key, index })));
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
    const row: DisplayRow | undefined = 'index' in slot ? tail[slot.index] : 'content' in slot ? slot : undefined;
    if (!row) return null;
    const kind = row.content.case;
    if (!row.page && kind !== 'tool' && kind !== 'work' && kind !== 'progress' && kind !== 'reasoningText')
      return <MessageRow content={row.content} />;
    const control =
      !readOnly && (kind === 'tool' || kind === 'reasoningText')
        ? disclosure(row.previewKey ?? row.key)
        : row.disclosure;
    return (
      <div className={cn(row.depth && 'border-l border-line pl-3', row.depth === 2 && 'ml-4')}>
        <WorkRow row={row} control={control} />
      </div>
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
