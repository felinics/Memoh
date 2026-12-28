import type { ChatTool } from '@memoh/api-sdk';
import { Button, Spinner, cn } from '@memoh/ui';
import { ChevronRight, Clock, Terminal, Wrench } from 'lucide-react';
import { memo, useMemo, type ReactNode } from 'react';
import { useLocale, useMessages, type PortalMessages } from '#shared/i18n';
import { isRecord } from '#shared/lib/browser';
import { formatDateTime, timestampToDate } from '#shared/lib/format';
import { QueryErrorState } from '#shared/ui/QueryErrorState';
import type { DisplayRow } from './chatBranches';

function parseJson(raw: string): unknown {
  try {
    return JSON.parse(raw);
  } catch {
    return null;
  }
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
  return (
    <pre dir="ltr" className="scroll-thin max-h-72 overflow-auto whitespace-pre-wrap [overflow-wrap:anywhere]">
      {value == null ? raw : (JSON.stringify(value, null, 2) ?? raw)}
    </pre>
  );
}

type Disclosure = DisplayRow['disclosure'];

function Heading({ control, children }: { control: Disclosure; children: ReactNode }) {
  return (
    <button
      type="button"
      aria-expanded={control?.expanded}
      disabled={!control}
      onClick={control?.toggle}
      className="flex max-w-full cursor-pointer items-start gap-2 rounded-control py-1 text-left text-[13px] text-ink-2 hover:text-ink focus-visible:ring-2 focus-visible:ring-accent disabled:cursor-default"
    >
      <ChevronRight className={cn('mt-0.5 size-3.5 shrink-0', control?.expanded && 'rotate-90')} aria-hidden="true" />
      {children}
      {control?.count != null && <span className="tabular-nums text-ink-3">{control.count.toString()}</span>}
    </button>
  );
}

const ToolRow = memo(function ToolRow({ tool, control }: { tool: ChatTool; control: Disclosure }) {
  const m = useMessages();
  const { locale } = useLocale();
  const wait = tool.name === 'await_event';
  const start = tool.name === 'spawn_script';
  const hasResult = !!tool.resultJson;
  const parsed = useMemo(() => parseJson(tool.argumentsJson), [tool.argumentsJson]);
  const result = useMemo(() => (hasResult ? parseJson(tool.resultJson) : null), [hasResult, tool.resultJson]);
  const args = isRecord(parsed) ? parsed : null;
  const report = (start || wait) && isRecord(result) ? result : null;
  const execId = executionId(report?.execution_id) ?? executionId(args?.execution_id);
  const isExecutionWait =
    wait &&
    (execId !== undefined ||
      report?.phase !== undefined ||
      report?.kill_requested !== undefined ||
      typeof report?.timed_out === 'boolean');
  const cancelled = tool.isError && result === 'Tool execution cancelled.';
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
      <>
        <Heading control={control}>
          <Clock className="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />
          <span className="shrink-0 font-medium">{m.chat_turn_wait()}</span>
          {detail && (
            <code className="min-w-0 truncate text-[12px] text-ink-3" title={detail}>
              {detail}
            </code>
          )}
          <span className={cn('shrink-0 text-[12px]', failed ? 'text-danger' : 'text-ink-3')}>{status}</span>
        </Heading>
        {control?.expanded && (
          <dl className="mt-1 space-y-1 border-l border-line pl-4 text-[12px] leading-relaxed text-ink-2">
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
        )}
      </>
    );
  }
  const Icon = isExecutionWait ? Clock : start ? Terminal : Wrench;
  const label = isExecutionWait
    ? m.chat_turn_waitExecution()
    : start
      ? m.chat_turn_startExecution()
      : m.chat_turn_call();
  // Only project public execution facts. Neither tool arguments nor diagnostics are safe to expand.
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
});

export function WorkRow({ row, control = row.disclosure }: { row: DisplayRow; control?: Disclosure }) {
  const { page, content } = row;
  const m = useMessages();
  if (page) {
    if (page.error) return <QueryErrorState compact error={page.error} onRetry={page.load} retrying={page.loading} />;
    if (page.loading)
      return (
        <output className="flex items-center gap-2 text-sm text-ink-3">
          {page.paused ? (
            m.error_offlineBanner()
          ) : (
            <>
              <Spinner size="sm" />
              {m.common_loading()}
            </>
          )}
        </output>
      );
    return (
      <Button type="button" variant="ghost" size="xs" onClick={page.load}>
        {m.chat_turn_moreWork()}
      </Button>
    );
  }
  switch (content.case) {
    case 'tool':
      return <ToolRow tool={content.value} control={control} />;
    case 'work': {
      const { progressCount, toolCount, reasoningCount } = content.value;
      return (
        <Heading control={control}>
          <span>{m.chat_turn_work()}</span>
          {toolCount > 0n && (
            <span>
              {m.chat_turn_call()} {toolCount.toString()}
            </span>
          )}
          {progressCount > 0n && <span>{progressCount.toString()}</span>}
          {reasoningCount > 0n && (
            <span>
              {m.chat_turn_reasoning()} {reasoningCount.toString()}
            </span>
          )}
        </Heading>
      );
    }
    case 'progress': {
      const text = (
        <span dir="auto" className="whitespace-pre-wrap [overflow-wrap:anywhere]">
          {content.value}
        </span>
      );
      return control ? <Heading control={control}>{text}</Heading> : <p className="text-[13px] text-ink-2">{text}</p>;
    }
    case 'reasoningText':
      return (
        <>
          <Heading control={control}>{m.chat_turn_reasoning()}</Heading>
          {control?.expanded && (
            <p
              dir="auto"
              className="border-l border-line pl-4 text-sm whitespace-pre-wrap text-ink-2 [overflow-wrap:anywhere]"
            >
              {content.value}
            </p>
          )}
        </>
      );
    default:
      return null;
  }
}
