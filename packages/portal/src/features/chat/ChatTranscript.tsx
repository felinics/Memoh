import {
  ChatOutcome,
  ChatSubagentEventKind,
  ChatWorkEventKind,
  type ChatExternalEvent,
  type ChatScheduleEvent,
  type ChatSubagentEvent,
  type ChatPosition,
} from '@memoh/api-sdk';
import {
  Button,
  Dialog,
  DialogFooter,
  IconButton,
  Menu,
  MenuContent,
  MenuItem,
  MenuTrigger,
  Spinner,
  cn,
  useCopyFeedback,
} from '@memoh/ui';
import { Markdown } from '@memoh/ui/markdown';
import {
  AlertCircle,
  AlertTriangle,
  ArrowUpRight,
  Bot,
  Check,
  Copy,
  GitFork,
  MoreHorizontal,
  PencilLine,
  RotateCcw,
} from 'lucide-react';
import { memo, useMemo, useState, type ReactNode } from 'react';
import { useMessages } from '#shared/i18n';
import { useActiveTenantId, useActiveTenantUserId } from '#shared/session/tenantStore';
import { useWorkRows, type DisplayRow } from './chatBranches';
import type { ChatSession } from './chatHistory';
import type { ChatRow } from './chatTurn';
import { formatWorkGroupHeading } from './chatToolPresentation';
import { AnsweredAskView } from './ChatAskForm';
import { ChatAttachmentList } from './ChatMedia';
import { DisclosureHeading, WorkRow } from './ChatWork';
import { VirtualTranscript } from './VirtualTranscript';

function MessageCopyAction({ value }: { value: string }) {
  const m = useMessages();
  const { copied, copy } = useCopyFeedback();
  const label = copied ? m.common_copied() : m.common_copy();
  return (
    <button
      type="button"
      onClick={() => void copy(value)}
      aria-label={label}
      title={label}
      className="inline-flex size-6 shrink-0 cursor-pointer items-center justify-center rounded-sm text-ink-3 opacity-0 transition-opacity group-focus-within/msg:opacity-100 group-hover/msg:opacity-100 hover:bg-hover hover:text-ink focus-visible:opacity-100 focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none"
    >
      {copied ? (
        <Check className="size-3.5 text-status-ok" aria-hidden="true" />
      ) : (
        <Copy className="size-3.5" aria-hidden="true" />
      )}
    </button>
  );
}

function NestingFrame({ depth, children }: { depth?: number; children: ReactNode }) {
  if (!depth) return children;
  if (depth === 1) {
    return (
      <div
        data-nesting-depth="1"
        data-testid="history-workgroup-guide"
        className="ml-[13.5px] border-l border-line-strong/55 pl-4"
      >
        {children}
      </div>
    );
  }
  return (
    <div
      data-nesting-depth="2"
      data-testid="history-progress-note-guide"
      className="ml-[13.5px] border-l border-line-strong/55 pl-4"
    >
      <div className="border-l border-line-strong/55 pl-4">{children}</div>
    </div>
  );
}

const ALERT_OUTCOMES = new Set<ChatOutcome>([
  ChatOutcome.MAX_TOKENS,
  ChatOutcome.CONTENT_FILTER,
  ChatOutcome.REQUEST_LIMIT,
  ChatOutcome.TOOL_LIMIT,
  ChatOutcome.INCOMPLETE,
  ChatOutcome.DEADLINE_EXCEEDED,
]);

const ERROR_OUTCOMES = new Set<ChatOutcome>([ChatOutcome.FAILED, ChatOutcome.UPSTREAM_FAILED]);

const ScheduleEventRow = memo(function ScheduleEventRow({ event }: { event: ChatScheduleEvent }) {
  const m = useMessages();
  const title = event.scheduleId.trim()
    ? m.chat_event_scheduleWithId({ id: event.scheduleId.trim() })
    : m.chat_event_schedule();
  const description = event.description.trim();
  const message = event.message.trim();
  return (
    <div className="min-w-0 space-y-1 px-2 py-0.5" data-testid="history-schedule-event">
      <p className="text-[14px] font-bold text-ink">{title}</p>
      {description && description !== message && (
        <p dir="auto" className="text-[14px] whitespace-pre-wrap text-ink-3 [overflow-wrap:anywhere]">
          {description}
        </p>
      )}
      {message && (
        <p dir="auto" className="text-[14px] whitespace-pre-wrap text-ink [overflow-wrap:anywhere]">
          {event.message}
        </p>
      )}
    </div>
  );
});

const ExternalEventRow = memo(function ExternalEventRow({ event }: { event: ChatExternalEvent }) {
  const m = useMessages();
  const source = event.source.trim();
  const title = source ? m.chat_event_externalSource({ source }) : m.chat_event_external();
  return (
    <div className="min-w-0 space-y-1 px-2 py-0.5" data-testid="history-external-event">
      <div className="flex flex-wrap items-baseline gap-2">
        <p className="text-[14px] font-bold text-ink">{title}</p>
        {event.eventId.trim() && <code className="text-[12px] text-ink-3">{event.eventId.trim()}</code>}
      </div>
      {(event.text.trim() || event.attachments.length > 0) && (
        <div className="flex flex-col gap-2">
          {event.text.trim() && (
            <p dir="auto" className="text-[14px] whitespace-pre-wrap text-ink [overflow-wrap:anywhere]">
              {event.text}
            </p>
          )}
          {event.attachments.length > 0 && <ChatAttachmentList attachments={event.attachments} />}
        </div>
      )}
    </div>
  );
});

const SubagentEventRow = memo(function SubagentEventRow({
  event,
  onSelectConversation,
}: {
  event: ChatSubagentEvent;
  onSelectConversation?: (conversationId: string) => void;
}) {
  const m = useMessages();
  const id = event.subagentId.trim();
  const childConversationId = event.childConversationId?.trim() ?? '';
  const name = event.childName.trim();
  const target = name && id ? `${name} (#${id})` : name || (id ? `#${id}` : '');
  const isFailed = event.kind === ChatSubagentEventKind.FAILED;
  const isDim = event.kind === ChatSubagentEventKind.COMPLETED || isFailed;
  let heading = '';
  switch (event.kind) {
    case ChatSubagentEventKind.CREATED:
      heading = m.chat_event_subagentCreated({ target });
      break;
    case ChatSubagentEventKind.COMPLETED:
      heading = m.chat_event_subagentCompleted({ target });
      break;
    case ChatSubagentEventKind.FAILED:
      heading = m.chat_event_subagentFailed({ target });
      break;
    case ChatSubagentEventKind.ASK:
      heading = m.chat_event_subagentAsk({ target: id ? `#${id}` : target });
      break;
    default:
      return null;
  }
  return (
    <div
      className={cn(
        'mx-2 my-1 min-w-0 space-y-1 rounded-[10px] border px-3 py-2',
        isFailed ? 'border-danger/30 bg-danger/5' : 'border-border/70 bg-surface/50',
      )}
      data-testid="history-subagent-card"
    >
      <div className="flex flex-wrap items-center justify-between gap-2">
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          <Bot size={14} className={cn('shrink-0', isFailed ? 'text-danger' : 'text-accent')} aria-hidden="true" />
          <p className={cn('text-[14px] font-medium', isDim ? 'text-ink-2' : 'text-ink')}>{heading}</p>
          {event.kind === ChatSubagentEventKind.CREATED && event.role.trim() && (
            <span className="rounded bg-hover px-1.5 py-0.5 text-[11px] text-ink-3">{event.role.trim()}</span>
          )}
          {event.kind === ChatSubagentEventKind.ASK && event.askId > 0n && (
            <span className="rounded bg-warning/15 px-1.5 py-0.5 text-[11px] font-medium text-warning">
              {m.chat_event_subagentAskRef({ id: event.askId.toString() })}
            </span>
          )}
        </div>
        {childConversationId && onSelectConversation && (
          <button
            type="button"
            onClick={() => onSelectConversation(childConversationId)}
            className="inline-flex shrink-0 cursor-pointer items-center gap-1 rounded-md px-2 py-1 text-[12px] font-medium text-accent transition-colors hover:bg-accent/10"
          >
            {m.chat_subagent_open()}
            <ArrowUpRight size={12} aria-hidden="true" />
          </button>
        )}
      </div>
      {event.summary.trim() && (
        <p
          dir="auto"
          className={cn(
            'text-[14px] whitespace-pre-wrap [overflow-wrap:anywhere]',
            isFailed ? 'text-danger' : 'text-ink-2',
          )}
        >
          {event.summary}
        </p>
      )}
    </div>
  );
});

const MessageRow = memo(function MessageRow({
  content,
  suppressHeading = false,
  actions,
  onSelectConversation,
}: Pick<ChatRow, 'content'> & {
  suppressHeading?: boolean;
  actions?: ReactNode;
  onSelectConversation?: (conversationId: string) => void;
}) {
  const m = useMessages();
  switch (content.case) {
    case 'user':
      if (!content.value.text.trim() && content.value.attachments.length === 0) {
        return (
          <div className="flex justify-end px-2 py-1" data-testid="history-user-bubble">
            <span className="sr-only">{m.chat_turn_you()}</span>
            <p className="text-[12px] text-ink-3">{m.chat_turn_emptyUser()}</p>
          </div>
        );
      }
      return (
        <div className="group/msg flex items-end justify-end gap-1.5 px-2 py-1">
          {actions && (
            <div className="shrink-0 opacity-0 transition-opacity group-focus-within/msg:opacity-100 group-hover/msg:opacity-100 max-md:opacity-100">
              {actions}
            </div>
          )}
          {content.value.text.trim() && <MessageCopyAction value={content.value.text} />}
          <div
            data-testid="history-user-bubble"
            className="w-fit max-w-[82%] rounded-2xl rounded-br-[4px] bg-selected px-3.5 py-2.25 text-ink select-text sm:max-w-[680px]"
          >
            <span className="sr-only">{m.chat_turn_you()}</span>
            <div className="flex flex-col gap-2">
              {content.value.text && (
                <p dir="auto" className="text-[14px] leading-[21px] whitespace-pre-wrap [overflow-wrap:anywhere]">
                  {content.value.text}
                </p>
              )}
              {content.value.attachments.length > 0 && <ChatAttachmentList attachments={content.value.attachments} />}
            </div>
          </div>
        </div>
      );
    case 'schedule':
      return <ScheduleEventRow event={content.value} />;
    case 'answeredAsk':
      return <AnsweredAskView answered={content.value} />;
    case 'externalEvent':
      return <ExternalEventRow event={content.value} />;
    case 'subagentEvent':
      return <SubagentEventRow event={content.value} onSelectConversation={onSelectConversation} />;
    case 'compactionRejected':
      return (
        <div
          role="alert"
          data-testid="history-compaction-rejected"
          className="mx-2 my-1 rounded-[8px] bg-danger/10 px-2 py-1.5"
        >
          <p className="text-[13px] font-medium text-danger">{m.chat_event_compactionRejected()}</p>
          {content.value.reason.trim() && (
            <p dir="auto" className="mt-0.5 text-[14px] whitespace-pre-wrap text-ink [overflow-wrap:anywhere]">
              {content.value.reason}
            </p>
          )}
        </div>
      );
    case 'preview':
    case 'commentary':
    case 'finalText':
      return content.value ? (
        <div className="group/msg min-w-0 px-2 select-text">
          {(!suppressHeading || actions) && (
            <div className="mb-1 flex items-center justify-between gap-2 py-0.5">
              {!suppressHeading ? (
                <p
                  data-testid={
                    content.case === 'preview' ? 'history-streaming-assistant-heading' : 'history-assistant-heading'
                  }
                  className={cn(
                    'leading-[21px]',
                    content.case === 'commentary'
                      ? 'text-[12.5px] font-medium text-ink-3'
                      : 'text-[14px] font-bold text-ink',
                  )}
                >
                  {content.case === 'commentary' ? m.chat_turn_commentary() : m.chat_turn_assistant()}
                </p>
              ) : (
                <span />
              )}
              <div className="flex shrink-0 items-center gap-1">
                {content.case !== 'preview' && !suppressHeading && <MessageCopyAction value={content.value} />}
                {actions && (
                  <div className="shrink-0 opacity-0 transition-opacity group-focus-within/msg:opacity-100 group-hover/msg:opacity-100 max-md:opacity-100">
                    {actions}
                  </div>
                )}
              </div>
            </div>
          )}
          <Markdown content={content.value} isStreaming={content.case === 'preview'} dense />
        </div>
      ) : null;
    case 'failureNotice':
      return (
        <div
          role="alert"
          data-testid="history-alert"
          className="mx-2 my-1 rounded-md border border-danger/25 bg-danger/10 px-2.5 py-1.5 select-text"
        >
          <p className="flex items-center gap-1.5 text-[13px] leading-[18px] font-medium text-danger">
            <AlertCircle className="size-3.5 shrink-0" aria-hidden="true" />
            <span>{m.chat_turn_failureTitle()}</span>
          </p>
          <p
            dir="auto"
            className="mt-0.5 text-[13.5px] leading-5 whitespace-pre-wrap text-danger [overflow-wrap:anywhere]"
          >
            {content.value}
          </p>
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
      const label = messages[content.value];
      if (!label) return null;
      if (content.value === ChatOutcome.SUCCESS) {
        return (
          <div
            data-testid="history-turn-divider"
            className="flex items-center gap-2.5 px-2 py-1.5 text-[12px] leading-[17px] text-ink-3 tabular-nums"
          >
            <span className="shrink-0">{label}</span>
            <span className="h-px flex-1 bg-line-strong/55" aria-hidden="true" />
          </div>
        );
      }
      if (ALERT_OUTCOMES.has(content.value)) {
        return (
          <output
            data-testid="history-alert"
            className="mx-2 my-1 block rounded-md border border-status-warning/25 bg-status-warning/12 px-2.5 py-1.5 select-text"
          >
            <p className="flex items-center gap-1.5 text-[13px] leading-[18px] font-medium text-status-warning">
              <AlertTriangle className="size-3.5 shrink-0" aria-hidden="true" />
              <span>{label}</span>
            </p>
          </output>
        );
      }
      if (ERROR_OUTCOMES.has(content.value)) {
        return (
          <div
            role="alert"
            data-testid="history-alert"
            className="mx-2 my-1 rounded-md border border-danger/25 bg-danger/10 px-2.5 py-1.5 select-text"
          >
            <p className="flex items-center gap-1.5 text-[13px] leading-[18px] font-medium text-danger">
              <AlertCircle className="size-3.5 shrink-0" aria-hidden="true" />
              <span>{label}</span>
            </p>
          </div>
        );
      }
      return (
        <div className="flex items-center gap-2.5 px-2 py-1 text-[12px] leading-[17px] text-ink-3">
          <span className="shrink-0">{label}</span>
          <span className="h-px flex-1 bg-line-strong/55" aria-hidden="true" />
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
  canEditHistory?: boolean;
  historyActionPending?: boolean;
  onRevert?: (commitIndex: bigint, resume: boolean) => Promise<boolean>;
  onRevertAndEdit?: (commitIndex: bigint, text: string) => Promise<void>;
  onFork?: (commitIndex: bigint) => Promise<void>;
  onSelectConversation?: (conversationId: string) => void;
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
  canEditHistory = false,
  historyActionPending = false,
  onRevert,
  onRevertAndEdit,
  onFork,
  onSelectConversation,
}: TranscriptProps) {
  const m = useMessages();
  const [following, setFollowing] = useState(true);
  const [jump, setJump] = useState(0);
  const [confirmRevert, setConfirmRevert] = useState<bigint | null>(null);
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
  type TailSlot =
    | { kind: 'row'; key: string; index: number; depth: number; parentKey?: string }
    | { kind: 'streamGroup'; key: string; toolCount: bigint; reasoningCount: bigint; expanded: boolean };
  const projectedTail = useMemo(() => {
    const out: TailSlot[] = [];
    let attachedToOpen = trailingOpenGroup;
    let index = 0;
    while (index < tail.length) {
      const row = tail[index];
      const isWork =
        row.content.case === 'tool' || row.content.case === 'reasoningText' || row.content.case === 'workEvent';
      if (attachedToOpen && isWork) {
        if (openWorkExpanded) out.push({ kind: 'row', key: row.key, index, depth: 1, parentKey: openWorkKey });
        index += 1;
        continue;
      }
      if (!isWork) {
        attachedToOpen = false;
        out.push({ kind: 'row', key: row.key, index, depth: 0 });
        index += 1;
        continue;
      }
      attachedToOpen = false;
      const start = index;
      let toolCount = 0n;
      let reasoningCount = 0n;
      while (index < tail.length) {
        const candidate = tail[index];
        if (candidate.content.case === 'tool') toolCount += 1n;
        else if (candidate.content.case === 'reasoningText') reasoningCount += 1n;
        else break;
        index += 1;
      }
      const groupKey = `stream-group:${tail[start].key}`;
      const groupControl = !readOnly ? disclosure(groupKey, true) : undefined;
      const expanded = groupControl ? groupControl.expanded : true;
      out.push({ kind: 'streamGroup', key: groupKey, toolCount, reasoningCount, expanded });
      if (expanded) {
        for (let i = start; i < index; i += 1) {
          out.push({ kind: 'row', key: tail[i].key, index: i, depth: 1, parentKey: groupKey });
        }
      }
    }
    return out;
  }, [tail, trailingOpenGroup, openWorkExpanded, openWorkKey, readOnly, disclosure]);
  // The layout depends on the tail's identities, not on each text delta.
  const [slots, setSlots] = useState(() => projectedTail);
  if (
    slots.length !== projectedTail.length ||
    slots.some((slot, i) => {
      const next = projectedTail[i];
      if (next.kind !== slot.kind || next.key !== slot.key) return true;
      if (next.kind === 'streamGroup' && slot.kind === 'streamGroup') {
        return (
          next.toolCount !== slot.toolCount ||
          next.reasoningCount !== slot.reasoningCount ||
          next.expanded !== slot.expanded
        );
      }
      if (next.kind === 'row' && slot.kind === 'row') {
        return next.index !== slot.index || next.depth !== slot.depth;
      }
      return true;
    })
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
    if ('kind' in slot && slot.kind === 'streamGroup') {
      const heading = formatWorkGroupHeading(slot.toolCount, 0n, slot.reasoningCount, m);
      const groupControl = !readOnly ? disclosure(slot.key, true) : undefined;
      return (
        <DisclosureHeading control={groupControl} variant="group" tone="muted" className="text-[14px]">
          <span className="sr-only">{m.chat_turn_work()}: </span>
          <span className="font-normal text-ink-3">{heading.primary}</span>
        </DisclosureHeading>
      );
    }
    const tailEntry = 'index' in slot ? slot : undefined;
    const baseRow: DisplayRow | undefined = tailEntry ? tail[tailEntry.index] : 'content' in slot ? slot : undefined;
    if (!baseRow) return null;
    const row: DisplayRow = tailEntry && tailEntry.depth ? { ...baseRow, depth: tailEntry.depth } : baseRow;
    const kind = row.content.case;
    if (
      !row.page &&
      kind !== 'tool' &&
      kind !== 'work' &&
      kind !== 'progress' &&
      kind !== 'reasoningText' &&
      kind !== 'workEvent'
    ) {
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
        ((kind === 'finalText' || kind === 'preview') && (prevKind === 'finalText' || prevKind === 'preview')) ||
        (kind === 'commentary' && prevKind === 'commentary');
      const commitIndex = row.pos?.commitIndex;
      const editable =
        canEditHistory &&
        !readOnly &&
        !tailEntry &&
        commitIndex !== undefined &&
        commitIndex > 0n &&
        (kind === 'user' || kind === 'commentary' || kind === 'finalText');
      const editableUserText =
        row.content.case === 'user' && commitIndex !== undefined && commitIndex > 1n
          ? row.content.value.text
          : undefined;
      const actions = editable ? (
        <Menu>
          <MenuTrigger
            render={
              <IconButton
                quiet
                size="xs"
                label={m.chat_history_actions()}
                disabled={historyActionPending}
                className="text-ink-3 hover:bg-hover hover:text-ink"
              >
                <MoreHorizontal size={14} aria-hidden="true" />
              </IconButton>
            }
          />
          <MenuContent align="end" className="w-44">
            {onRevert && (
              <MenuItem disabled={historyActionPending} onClick={() => setConfirmRevert(commitIndex)}>
                <RotateCcw size={13} aria-hidden="true" />
                {m.chat_history_revert()}
              </MenuItem>
            )}
            {onFork && (
              <MenuItem disabled={historyActionPending} onClick={() => void onFork(commitIndex)}>
                <GitFork size={13} aria-hidden="true" />
                {m.chat_history_fork()}
              </MenuItem>
            )}
            {onRevertAndEdit && editableUserText !== undefined && (
              <MenuItem
                disabled={historyActionPending}
                onClick={() => void onRevertAndEdit(commitIndex - 1n, editableUserText)}
              >
                <PencilLine size={13} aria-hidden="true" />
                {m.chat_history_revertAndEdit()}
              </MenuItem>
            )}
          </MenuContent>
        </Menu>
      ) : undefined;
      return (
        <MessageRow
          content={row.content}
          suppressHeading={suppressHeading}
          actions={actions}
          onSelectConversation={onSelectConversation}
        />
      );
    }
    const control =
      !readOnly &&
      (kind === 'tool' ||
        kind === 'reasoningText' ||
        (kind === 'workEvent' && row.content.value.kind === ChatWorkEventKind.EXECUTION_UPDATED))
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
      {confirmRevert !== null && onRevert && (
        <Dialog
          open
          title={m.chat_history_revertTitle()}
          description={m.chat_history_revertBody()}
          onOpenChange={(open) => !open && !historyActionPending && setConfirmRevert(null)}
        >
          <DialogFooter>
            <Button
              type="button"
              variant="ghost"
              disabled={historyActionPending}
              onClick={() => setConfirmRevert(null)}
            >
              {m.common_cancel()}
            </Button>
            <Button
              type="button"
              variant="danger"
              loading={historyActionPending}
              onClick={() => {
                const target = confirmRevert;
                void onRevert(target, false).then((ok) => {
                  if (ok) setConfirmRevert(null);
                });
              }}
            >
              {m.chat_history_revertConfirm()}
            </Button>
            <Button
              type="button"
              variant="danger"
              loading={historyActionPending}
              onClick={() => {
                const target = confirmRevert;
                void onRevert(target, true).then((ok) => {
                  if (ok) setConfirmRevert(null);
                });
              }}
            >
              {m.chat_history_revertAndResume()}
            </Button>
          </DialogFooter>
        </Dialog>
      )}
    </div>
  );
}
