import type { ChatItem, ChatPosition, ChatTool, ChatWorkGroup } from '@memoh/api-sdk';
import { Button, Spinner, cn } from '@memoh/ui';
import { useInfiniteQuery } from '@tanstack/react-query';
import { ChevronRight, Clock, MessageSquare, Terminal, Wrench } from 'lucide-react';
import { useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactElement } from 'react';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { useLocale, useMessages, type PortalMessages } from '#shared/i18n';
import { formatDateTime, timestampToDate } from '#shared/lib/format';
import { QueryErrorState } from '#shared/ui/QueryErrorState';
import { chatClient, earlier, readForTenant, type ChatSession } from './chatHistory';

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value);
}

function posKey(pos?: ChatPosition) {
  return pos ? `${pos.commitIndex}:${pos.partIndex}` : '';
}

function parseJson(raw: string): unknown {
  try {
    const value: unknown = JSON.parse(raw);
    return value;
  } catch {
    return null;
  }
}

type WorkRange = Pick<ChatWorkGroup, 'first' | 'last'>;

function nextWorkRange(range: WorkRange, next?: ChatPosition, last?: ChatPosition) {
  if (!range.first || !range.last || !last) return;
  if (next) {
    if (!earlier(range.first, next) || earlier(range.last, next) || earlier(last, next)) return;
    return { first: next, last };
  }
  if (!earlier(range.last, last)) return;
  // The request is inclusive. Even an empty visible page covers its entire scanned interval.
  const { commitIndex, partIndex } = range.last;
  const first =
    partIndex === 0x7fffffff
      ? { ...range.last, commitIndex: commitIndex + 1n, partIndex: 0 }
      : { ...range.last, partIndex: partIndex + 1 };
  return { first, last };
}

// A note closes the preceding run, but never changes its identity.
function renderSections(items: ChatItem[], last?: ChatPosition) {
  const sections: ReactElement[] = [];
  let tools: ReactElement[] = [];
  const seen = new Set<string>();
  for (const { pos, content } of items) {
    if (pos && last && earlier(last, pos)) break;
    const key = posKey(pos);
    if (key && seen.has(key)) continue;
    if (key) seen.add(key);
    if (content.case === 'tool') {
      tools.push(<ToolRow key={key || content.value.instanceId} tool={content.value} />);
    } else if (content.case === 'progress') {
      sections.push(
        tools.length ? (
          <ToolSection key={tools[0].key} tools={tools} progress={content.value} />
        ) : (
          <ProgressNote key={key || `progress:${sections.length}`} text={content.value} />
        ),
      );
      tools = [];
    }
  }
  if (tools.length) sections.push(<ToolSection key={tools[0].key} tools={tools} />);
  return sections;
}

export function ProgressNote({ text }: { text: string }) {
  return (
    <p className="flex items-start gap-2 text-[13px] leading-5 text-ink-2">
      <span className="mt-2 size-1.5 shrink-0 rounded-full bg-ink-3" aria-hidden="true" />
      <span dir="auto" className="min-w-0 font-medium whitespace-pre-wrap [overflow-wrap:anywhere]">
        {text}
      </span>
    </p>
  );
}

function executionId(value: unknown) {
  return typeof value === 'string' &&
    /^exec_[0-7][0-9abcdefghjkmnpqrstvwxyz]{25}$/.test(value) &&
    value !== 'exec_00000000000000000000000000'
    ? value
    : undefined;
}

function executionStatus(report: Record<string, unknown>, m: PortalMessages) {
  switch (report.phase) {
    case 'registered':
      return m.workspace_registered();
    case 'start_unconfirmed':
      return m.workspace_unconfirmed();
    case 'running':
      return m.workspace_started();
    case 'finished': {
      const { exit_code: code, signal } = report;
      const facts: string[] = [];
      if (typeof code === 'number' && Number.isInteger(code) && code >= -2147483648 && code <= 2147483647) {
        facts.push(m.workspace_exit({ code: String(code) }));
      }
      if (typeof signal === 'string' && signal) {
        facts.push(/^SIG[A-Z0-9]{1,16}$/.test(signal) ? m.workspace_signal({ signal }) : m.workspace_signaled());
      }
      return facts.join(' ') || m.workspace_finished();
    }
    default:
      return m.workspace_outcome_unknown();
  }
}

function JsonBlock({ raw, value }: { raw: string; value: unknown }) {
  const text = value == null ? raw : (JSON.stringify(value, null, 2) ?? raw);
  return (
    <pre dir="ltr" className="scroll-thin max-h-72 overflow-auto whitespace-pre-wrap [overflow-wrap:anywhere]">
      {text}
    </pre>
  );
}

export function ToolRow({ tool }: { tool: ChatTool }) {
  const { locale } = useLocale();
  const m = useMessages();
  const wait = tool.name === 'await_event';
  const start = tool.name === 'start_execution';
  const hasResult = !!tool.resultJson;
  const parsed = parseJson(tool.argumentsJson);
  const args = isRecord(parsed) ? parsed : null;
  const result = hasResult ? parseJson(tool.resultJson) : null;
  const report = (start || wait) && isRecord(result) ? result : null;
  const execId = executionId(report?.execution_id) ?? executionId(args?.execution_id);
  const isExecutionWait =
    wait &&
    (execId !== undefined ||
      report?.phase !== undefined ||
      report?.kill_requested !== undefined ||
      typeof report?.timed_out === 'boolean');
  if (wait && !isExecutionWait) {
    const deadline = !hasResult ? timestampToDate(tool.timeoutAt) : null;
    let detail = typeof args?.message === 'string' ? args.message : undefined;
    const rawIds = args?.events ?? args?.event_ids;
    if (!detail && Array.isArray(rawIds)) {
      const list: unknown[] = rawIds;
      const ids: string[] = [];
      for (const id of list) {
        if (typeof id === 'string' && id.trim()) ids.push(id.trim());
      }
      if (ids.length) detail = ids.join(', ');
    }
    const cancelled = tool.isError && result === 'Tool execution cancelled.';
    const failed = hasResult && tool.isError && !cancelled;
    let status = !hasResult ? m.chat_turn_waiting() : m.chat_turn_call();
    if (cancelled) status = m.chat_turn_cancelled();
    else if (failed) status = m.chat_turn_toolError();
    else if (hasResult) {
      status = m.chat_turn_result();
      if (isRecord(result)) {
        if (result.simulated === true) status = m.chat_turn_simulated();
        else if (result.type === 'Work.Event.AwaitTimedOut' || result.status === 'timed_out')
          status = m.chat_turn_waitExpired();
        else if (
          (result.interrupted === true && result.reason === 'incoming_message') ||
          (result.status === 'interrupted' && result.reason === 'user_input')
        ) {
          status = m.chat_turn_waitInterrupted();
        } else if (result.status === 'interrupted' && result.reason === 'sibling_event_triggered') {
          status = m.chat_turn_waitSiblingTriggered();
        } else if (result.status === 'event_occurred') {
          status = m.chat_turn_waitOccurred();
        }
      }
    }
    return (
      <details className="group/tool text-[13px] text-ink-2">
        <summary className="flex w-fit max-w-full cursor-pointer list-none flex-wrap items-center gap-x-2 gap-y-0.5 rounded-control py-1 hover:text-ink focus-visible:ring-2 focus-visible:ring-accent [&::-webkit-details-marker]:hidden">
          <Clock className="size-3.5 shrink-0" aria-hidden="true" />
          <span className="shrink-0 font-medium text-ink-2">{m.chat_turn_wait()}</span>
          {detail && (
            <code className="min-w-0 truncate text-[12px] text-ink-3" title={detail}>
              {detail}
            </code>
          )}
          <span className={cn('text-ink-3', failed && 'text-danger')}>{status}</span>
          <ChevronRight className="size-3.5 shrink-0 group-open/tool:rotate-90" aria-hidden="true" />
        </summary>
        <dl className="mt-1 space-y-1 border-l border-line pl-4 text-[12px] leading-relaxed">
          <dt className="text-ink-3">{m.chat_turn_arguments()}</dt>
          <dd>
            <JsonBlock raw={tool.argumentsJson} value={parsed} />
          </dd>
          {deadline && (
            <>
              <dt className="pt-1 text-ink-3">{m.chat_turn_waitDeadline()}</dt>
              <dd>
                <time dateTime={deadline.toISOString()} title={deadline.toISOString()}>
                  {formatDateTime(tool.timeoutAt, locale)}
                </time>
              </dd>
            </>
          )}
          {hasResult && (
            <>
              <dt className={cn('pt-1', failed ? 'text-danger' : 'text-ink-3')}>{status}</dt>
              <dd>
                <JsonBlock raw={tool.resultJson} value={result} />
              </dd>
            </>
          )}
        </dl>
      </details>
    );
  }
  const Icon = isExecutionWait ? Clock : start ? Terminal : Wrench;
  const label = isExecutionWait
    ? m.chat_turn_waitExecution()
    : start
      ? m.chat_turn_startExecution()
      : m.chat_turn_call();
  // Only project public execution facts. Neither tool arguments nor diagnostics are safe to expand.
  const cancelled = tool.isError && result === 'Tool execution cancelled.';
  const failed = !cancelled && (tool.isError || !!report?.error);
  let status: string | undefined;
  if (cancelled) status = m.chat_turn_cancelled();
  else if (report && (report.phase || report.execution_id)) status = executionStatus(report, m);
  else if (failed) status = m.chat_turn_toolError();
  else if (hasResult) status = start || isExecutionWait ? m.workspace_outcome_unknown() : m.chat_turn_result();
  else if (start || isExecutionWait) status = m.chat_turn_call();
  return (
    <div className="flex flex-wrap items-center gap-x-2 gap-y-0.5 py-1 text-[13px] text-ink-2">
      <Icon className="size-3.5 shrink-0" aria-hidden="true" />
      <span className="font-medium">{label}</span>
      {execId && <code className="text-[12px] break-all text-ink-3">{execId}</code>}
      {status && <span className={cn('text-ink-3', failed && 'text-danger')}>{status}</span>}
      {report?.timed_out === true && <span>{m.chat_turn_waitExpired()}</span>}
      {report?.kill_requested === true && <span>{m.workspace_stop_requested()}</span>}
    </div>
  );
}

function ToolSection({ tools, progress }: { tools: ReactElement[]; progress?: string }) {
  const section = useRef<HTMLDetailsElement>(null);
  const grouped = progress !== undefined;
  // Only reconcile when a note arrives or disappears. Native details own subsequent toggles.
  useLayoutEffect(() => {
    const parent = section.current;
    if (!parent) return;
    const open = !grouped || !!parent.querySelector('details[open]');
    if (!open && parent.contains(document.activeElement)) parent.querySelector('summary')?.focus();
    if (parent.open !== open) parent.open = open;
  }, [grouped]);

  return (
    <details ref={section} className="group/progress text-[13px] text-ink-2">
      <summary
        hidden={!grouped}
        className={
          grouped
            ? 'flex w-fit max-w-full cursor-pointer list-none items-start gap-2 rounded-control py-1 hover:text-ink focus-visible:ring-2 focus-visible:ring-accent [&::-webkit-details-marker]:hidden'
            : undefined
        }
      >
        <ChevronRight className="mt-0.5 size-3.5 shrink-0 group-open/progress:rotate-90" aria-hidden="true" />
        <span dir="auto" className="min-w-0 font-medium whitespace-pre-wrap [overflow-wrap:anywhere]">
          {progress}
        </span>
        <span className="shrink-0 text-[12px] text-ink-3">{grouped && tools.length}</span>
      </summary>
      <div className={grouped ? 'mt-1 space-y-1 border-l border-line pl-4' : 'space-y-1.5'}>{tools}</div>
    </details>
  );
}

export function WorkGroupView({
  session,
  revertClock,
  group,
  active,
}: {
  session: ChatSession;
  revertClock: bigint;
  group: ChatWorkGroup;
  active: boolean;
}) {
  const m = useMessages();
  const [expanded, setExpanded] = useState(false);
  const total = group.toolCount + group.progressCount;
  const loadable = active && !!group.first && !!group.last && total > 0n;
  const enabled = expanded && loadable;
  // The group is stable within a revision. Each page param owns its actual request bounds.
  const queryKey = [
    ...portalQueryKeys.currentTenant(session.tenantId),
    'chat',
    session.userId,
    session.conversationId,
    'work',
    revertClock.toString(),
    posKey(group.first),
  ];
  const query = useInfiniteQuery({
    queryKey,
    queryFn: ({ pageParam, signal }) =>
      readForTenant(session, signal, (options) =>
        chatClient.getChatWork(
          {
            conversationId: session.conversationId,
            expectedRevertClock: revertClock,
            ...pageParam,
          },
          options,
        ),
      ),
    initialPageParam: { first: group.first, last: group.last },
    getNextPageParam: (page, _pages, range) => nextWorkRange(range, page.nextFirst, group.last),
    enabled,
    staleTime: Infinity,
  });
  const pages = query.data?.pages;
  const { fetchNextPage, hasNextPage, fetchStatus, isSuccess } = query;
  // Only follow a previously exhausted tail. Leave unread pages behind the load-more button.
  const follow = enabled && isSuccess && hasNextPage && fetchStatus === 'idle';
  useEffect(() => {
    if (follow && !pages?.at(-1)?.nextFirst) void fetchNextPage({ cancelRefetch: false });
  }, [follow, fetchNextPage, pages]);
  const sections = useMemo(
    () => renderSections(pages?.flatMap((page) => page.items) ?? [], group.last),
    [pages, group.last],
  );
  const loadMore = () => void fetchNextPage({ cancelRefetch: false });
  const retry = query.isFetchNextPageError ? loadMore : () => void query.refetch();
  if (total <= 0n) return null;

  return (
    <div className="text-[13px] text-ink-2">
      <button
        type="button"
        className="flex w-fit max-w-full cursor-pointer flex-wrap items-center gap-x-2 gap-y-1 rounded-control py-1 text-left hover:text-ink focus-visible:ring-2 focus-visible:ring-accent disabled:cursor-default disabled:opacity-60 disabled:hover:text-ink-2"
        aria-expanded={loadable ? expanded : undefined}
        disabled={!loadable}
        onClick={() => setExpanded((value) => !value)}
      >
        <ChevronRight
          className={cn('size-3.5 shrink-0 transition-transform', enabled && 'rotate-90')}
          aria-hidden="true"
        />
        <span className="min-w-0 font-medium">{m.chat_turn_work()}</span>
        {group.toolCount > 0n && (
          <span className="flex shrink-0 items-center gap-1 text-[12px] text-ink-3">
            <Wrench className="size-3" aria-hidden="true" />
            {group.toolCount.toString()}
          </span>
        )}
        {group.progressCount > 0n && (
          <span className="flex shrink-0 items-center gap-1 text-[12px] text-ink-3">
            <MessageSquare className="size-3" aria-hidden="true" />
            {group.progressCount.toString()}
          </span>
        )}
      </button>
      {enabled && (
        <div key={JSON.stringify(queryKey)} className="mt-1 space-y-1.5 border-l border-line pl-3">
          {query.isPending && (
            <p className="flex items-center gap-2 py-1 text-[12px] text-ink-3">
              {fetchStatus !== 'paused' && <Spinner size="sm" />}
              {fetchStatus === 'paused' ? m.error_offlineBanner() : m.common_loading()}
            </p>
          )}
          {sections}
          {query.isError && <QueryErrorState compact error={query.error} retrying={query.isFetching} onRetry={retry} />}
          {hasNextPage && isSuccess && (
            <Button
              variant="ghost"
              size="xs"
              loading={query.isFetchingNextPage}
              disabled={query.isFetching}
              onClick={loadMore}
            >
              {m.chat_turn_moreWork()}
            </Button>
          )}
        </div>
      )}
    </div>
  );
}
