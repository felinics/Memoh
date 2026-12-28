import type { ChatTool } from '@memoh/api-sdk';
import { Button, CopyButton, Spinner, cn } from '@memoh/ui';
import {
  ChevronRight,
  Clock,
  CornerDownLeft,
  FileDiff,
  FileText,
  OctagonX,
  Plug,
  Terminal,
  Wrench,
} from 'lucide-react';
import { memo, useMemo, useState, type ReactNode } from 'react';
import { useLocale, useMessages, type PortalMessages } from '#shared/i18n';
import { isRecord } from '#shared/lib/browser';
import { formatDateTime, timestampToDate } from '#shared/lib/format';
import { QueryErrorState } from '#shared/ui/QueryErrorState';
import type { DisplayRow } from './chatBranches';
import {
  compactMetadataLine,
  executionStatusTone,
  extractToolDisplayTitle,
  formatExecutionStatus,
  formatPatchSummary,
  formatWorkGroupHeading,
  isExecutionWaitTool,
  nonBlankString,
  parseExecutionId,
  parseJsonSafe,
  parseOutputRange,
  parsePatchChanges,
  parsePatchText,
  singleLinePreview,
  type OutputRangeModel,
  type PatchChangeModel,
  type PatchDiffLine,
  type ToolTone,
} from './chatToolPresentation';

type Disclosure = DisplayRow['disclosure'];

const PATCH_PAGE_SIZE = 200;

function toneTextClass(tone: ToolTone): string {
  switch (tone) {
    case 'danger':
      return 'text-danger';
    case 'warning':
      return 'text-status-warning';
    case 'running':
      return 'text-accent';
    case 'muted':
      return 'text-ink-3';
    default:
      return 'text-ink';
  }
}

function toneSecondaryClass(tone: ToolTone): string {
  switch (tone) {
    case 'danger':
      return 'text-danger';
    case 'warning':
      return 'text-status-warning';
    case 'running':
      return 'text-accent';
    default:
      return 'text-ink-3';
  }
}

function DisclosureHeading({
  control,
  tone = 'neutral',
  trailing,
  className,
  children,
}: {
  control: Disclosure;
  tone?: ToolTone;
  trailing?: ReactNode;
  className?: string;
  children: ReactNode;
}) {
  const expanded = !!control?.expanded;
  return (
    <button
      type="button"
      aria-expanded={control?.expanded}
      disabled={!control}
      onClick={control?.toggle}
      className={cn(
        'flex w-full max-w-full cursor-pointer items-start gap-1.5 rounded-sm px-1.5 py-1 text-left text-[13.5px] leading-5 transition-colors hover:bg-hover-soft focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none disabled:cursor-default disabled:hover:bg-transparent',
        toneTextClass(tone),
        className,
      )}
    >
      <ChevronRight
        className={cn(
          'mt-0.5 size-3.5 shrink-0 transition-transform',
          expanded && 'rotate-90',
          toneSecondaryClass(tone),
        )}
        aria-hidden="true"
      />
      <span className="flex min-w-0 flex-1 flex-wrap items-baseline gap-x-2 gap-y-0.5">{children}</span>
      {trailing ? <span className="ml-2 shrink-0 text-[12px] text-ink-3 tabular-nums">{trailing}</span> : null}
    </button>
  );
}

function DetailContainer({ children }: { children: ReactNode }) {
  return (
    <div className="mt-1 ml-2.5 space-y-2 border-l border-line pl-3.5 text-[12.5px] leading-relaxed text-ink-2">
      {children}
    </div>
  );
}

function MetadataLine({ text }: { text: string }) {
  return (
    <p dir="ltr" className="font-mono text-[11.5px] text-ink-3 [overflow-wrap:anywhere]">
      {text}
    </p>
  );
}

function ErrorLine({ label, message }: { label?: string; message: string }) {
  return (
    <p role="alert" className="text-[12.5px] whitespace-pre-wrap text-danger [overflow-wrap:anywhere]">
      {label ? `${label}: ${message}` : message}
    </p>
  );
}

function CodeBlock({
  label,
  value,
  meta,
  emptyLabel,
  copyable = true,
}: {
  label?: string;
  value: string;
  meta?: string;
  emptyLabel?: string;
  copyable?: boolean;
}) {
  const isEmpty = value.length === 0;
  return (
    <div className="space-y-1">
      {(label || meta || (copyable && !isEmpty)) && (
        <div className="flex flex-wrap items-center justify-between gap-2 text-[11.5px] text-ink-3">
          <div className="flex flex-wrap items-baseline gap-x-2 gap-y-0.5">
            {label && <span className="font-medium text-ink-2">{label}</span>}
            {meta && <span className="font-mono text-[11px] text-ink-3">{meta}</span>}
          </div>
          {copyable && !isEmpty && <CopyButton value={value} className="h-6 px-1.5 text-[11px]" />}
        </div>
      )}
      <div className="rounded-sm border border-line bg-inset/60 px-2.5 py-1.5">
        {isEmpty && emptyLabel ? (
          <p className="font-mono text-[12px] text-ink-3">{emptyLabel}</p>
        ) : (
          <pre
            dir="ltr"
            className="scroll-thin max-h-72 overflow-auto font-mono text-[12px] leading-relaxed whitespace-pre-wrap text-ink [overflow-wrap:anywhere]"
          >
            {value}
          </pre>
        )}
      </div>
    </div>
  );
}

function JsonBlock({ label, raw, value }: { label?: string; raw: string; value: unknown }) {
  const formatted = value == null ? raw : (JSON.stringify(value, null, 2) ?? raw);
  return <CodeBlock label={label} value={formatted} />;
}

function OutputRangeBlock({ output, m }: { output: OutputRangeModel; m: PortalMessages }) {
  const flags: string[] = [];
  if (output.offset !== undefined && output.nextOffset !== undefined) {
    flags.push(m.chat_turn_toolOutputOffset({ offset: String(output.offset), nextOffset: String(output.nextOffset) }));
  }
  if (output.eof) flags.push(m.chat_turn_toolOutputEof());
  if (output.truncated) flags.push(m.chat_turn_toolOutputTruncated());
  if (output.lost) flags.push(m.chat_turn_toolOutputLost());
  if (output.unavailable) flags.push(m.chat_turn_toolOutputUnavailable());
  if (output.encoding === 'base64') flags.push(m.chat_turn_toolOutputBase64());
  return (
    <CodeBlock
      label={m.chat_turn_toolOutput()}
      meta={flags.join(' · ') || undefined}
      value={output.data}
      emptyLabel={m.chat_turn_toolOutputEmpty()}
    />
  );
}

function formatPatchOperation(op: string, m: PortalMessages): string {
  switch (op) {
    case 'add':
      return m.chat_turn_patchOpAdd();
    case 'update':
      return m.chat_turn_patchOpUpdate();
    case 'move':
      return m.chat_turn_patchOpMove();
    case 'delete':
      return m.chat_turn_patchOpDelete();
    default:
      return op;
  }
}

function formatPatchStatus(status: string, m: PortalMessages): string {
  switch (status) {
    case 'applied':
      return m.chat_turn_patchStatusApplied();
    case 'rejected':
      return m.chat_turn_patchStatusRejected();
    case 'conflict':
      return m.chat_turn_patchStatusConflict();
    case 'unknown':
      return m.chat_turn_patchStatusUnknown();
    case 'unattempted':
      return m.chat_turn_patchStatusUnattempted();
    default:
      return status;
  }
}

function PatchChangesList({ changes, m }: { changes: readonly PatchChangeModel[]; m: PortalMessages }) {
  if (changes.length === 0) return null;
  return (
    <ul className="space-y-1 text-[12px]">
      {changes.map((change, index) => {
        const bad = change.status === 'rejected' || change.status === 'conflict' || change.status === 'unknown';
        return (
          <li key={index} className="flex flex-wrap items-center gap-x-2 gap-y-0.5">
            <span className="font-medium text-ink">{formatPatchOperation(change.operation, m)}</span>
            <span className={cn('text-[11.5px]', bad ? 'text-danger' : 'text-ink-3')}>
              {formatPatchStatus(change.status, m)}
            </span>
            {(change.added > 0 || change.removed > 0) && (
              <span className="font-mono text-[11.5px] tabular-nums">
                {change.added > 0 && <span className="text-status-ok">+{change.added}</span>}
                {change.added > 0 && change.removed > 0 && ' '}
                {change.removed > 0 && <span className="text-danger">-{change.removed}</span>}
              </span>
            )}
          </li>
        );
      })}
    </ul>
  );
}

function PatchDiffViewer({ lines, m }: { lines: readonly PatchDiffLine[]; m: PortalMessages }) {
  const [visible, setVisible] = useState(PATCH_PAGE_SIZE);
  const shown = lines.slice(0, visible);
  const remaining = Math.max(0, lines.length - visible);
  return (
    <div className="space-y-1.5">
      <div
        dir="ltr"
        className="scroll-thin max-h-80 overflow-auto rounded-sm border border-line bg-inset/60 py-1 font-mono text-[12px] leading-relaxed"
      >
        {shown.map((line, idx) => (
          <div
            key={idx}
            className={cn(
              'px-2.5 whitespace-pre-wrap [overflow-wrap:anywhere]',
              line.kind === 'file' && 'pt-1 font-semibold text-ink',
              line.kind === 'addition' && 'bg-status-ok/10 text-status-ok',
              line.kind === 'removal' && 'bg-danger/10 text-danger',
              line.kind === 'context' && 'text-ink-3',
              line.kind === 'metadata' && 'text-ink-3',
              line.kind === 'failure' && 'text-danger',
            )}
          >
            {line.text}
          </div>
        ))}
      </div>
      {remaining > 0 && (
        <Button
          type="button"
          variant="ghost"
          size="xs"
          onClick={() => setVisible((prev) => Math.min(prev + PATCH_PAGE_SIZE, lines.length))}
        >
          {m.chat_turn_patchShowMore({
            count: String(Math.min(PATCH_PAGE_SIZE, remaining)),
            remaining: String(remaining),
          })}
        </Button>
      )}
    </div>
  );
}

function formatEnvEntries(env: unknown): string | null {
  if (!isRecord(env)) return null;
  const lines = Object.entries(env)
    .filter((entry): entry is [string, string] => typeof entry[1] === 'string')
    .map(([key, value]) => `${key}=${value}`);
  return lines.length > 0 ? lines.join('\n') : null;
}

function formatTimestampString(raw: unknown, locale: string): string | null {
  if (typeof raw !== 'string' || !raw.trim()) return null;
  const parsed = new Date(raw);
  if (Number.isNaN(parsed.getTime())) return raw;
  return new Intl.DateTimeFormat(locale, {
    dateStyle: 'medium',
    timeStyle: 'medium',
  }).format(parsed);
}

const ToolRow = memo(function ToolRow({ tool, control }: { tool: ChatTool; control: Disclosure }) {
  const m = useMessages();
  const { locale } = useLocale();
  const hasResult = !!tool.resultJson;
  const parsed = useMemo(() => parseJsonSafe(tool.argumentsJson), [tool.argumentsJson]);
  const result = useMemo(() => (hasResult ? parseJsonSafe(tool.resultJson) : null), [hasResult, tool.resultJson]);
  const args = isRecord(parsed) ? parsed : null;
  const report = isRecord(result) ? result : null;
  const cancelled = tool.isError && result === 'Tool execution cancelled.';
  const customTitle = extractToolDisplayTitle(tool, args);
  const expanded = !!control?.expanded;
  const patchText = tool.name === 'apply_patch' && typeof args?.patch === 'string' ? args.patch : '';
  const parsedPatch = useMemo(() => (patchText ? parsePatchText(patchText) : null), [patchText]);
  const patchChanges = useMemo(
    () => (tool.name === 'apply_patch' ? parsePatchChanges(report?.changes) : []),
    [tool.name, report?.changes],
  );

  // 1. spawn_script
  if (tool.name === 'spawn_script') {
    const execId = parseExecutionId(report?.execution_id) ?? parseExecutionId(args?.execution_id);
    const script = typeof args?.script === 'string' ? args.script : typeof args?.cmd === 'string' ? args.cmd : '';
    const envBlock = formatEnvEntries(args?.env);
    const failed = !cancelled && (tool.isError || !!nonBlankString(report?.error));
    let status: string | undefined;
    if (cancelled) status = m.chat_turn_cancelled();
    else if (report && (report.phase || report.execution_id)) status = formatExecutionStatus(report, m);
    else if (failed) status = m.chat_turn_toolError();
    else if (hasResult) status = m.workspace_outcome_unknown();
    else status = m.chat_turn_toolRunning();

    const tone = executionStatusTone(hasResult, cancelled, failed, report);
    const outputRange = parseOutputRange(report?.stdout);
    const legacyOutput = !outputRange && typeof report?.output === 'string' ? report.output : undefined;
    const errorText =
      nonBlankString(report?.error) ?? (tool.isError && typeof result === 'string' && !cancelled ? result : undefined);

    const metaLine = compactMetadataLine('spawn_script', [
      ['execution_id', execId],
      ['yield_time_ms', typeof args?.yield_time_ms === 'number' ? String(args.yield_time_ms) : undefined],
      ['phase', nonBlankString(report?.phase)],
      [
        'exit_code',
        report?.phase === 'finished' && typeof report?.exit_code === 'number' ? String(report.exit_code) : undefined,
      ],
      ['signal', report?.phase === 'finished' ? nonBlankString(report?.signal) : undefined],
      ['timed_out', report?.timed_out === true ? 'true' : undefined],
      ['kill_requested', report?.kill_requested === true ? 'true' : undefined],
    ]);

    return (
      <div>
        <DisclosureHeading control={control} tone={tone}>
          <Terminal className="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />
          <span
            dir="auto"
            className={cn(
              'min-w-0 font-medium',
              expanded ? 'whitespace-pre-wrap [overflow-wrap:anywhere]' : 'truncate',
            )}
          >
            {customTitle ?? m.chat_turn_startExecution()}
          </span>
          {execId && <code className="shrink-0 font-mono text-[11.5px] text-ink-3">{execId}</code>}
          {status && <span className={cn('shrink-0 text-[12px]', toneSecondaryClass(tone))}>{status}</span>}
          {report?.timed_out === true && (
            <span className="shrink-0 text-[12px] text-status-warning">{m.chat_turn_waitExpired()}</span>
          )}
          {report?.kill_requested === true && (
            <span className="shrink-0 text-[12px] text-ink-3">{m.workspace_stop_requested()}</span>
          )}
        </DisclosureHeading>
        {expanded && (
          <DetailContainer>
            <MetadataLine text={metaLine} />
            {script ? (
              <CodeBlock label={m.chat_turn_toolScript()} value={script} />
            ) : tool.argumentsJson ? (
              <JsonBlock label={m.chat_turn_arguments()} raw={tool.argumentsJson} value={parsed} />
            ) : null}
            {envBlock && <CodeBlock label={m.chat_turn_toolEnv()} value={envBlock} />}
            {outputRange && <OutputRangeBlock output={outputRange} m={m} />}
            {legacyOutput !== undefined && (
              <CodeBlock
                label={m.chat_turn_toolOutput()}
                value={legacyOutput}
                emptyLabel={m.chat_turn_toolOutputEmpty()}
              />
            )}
            {errorText && <ErrorLine label={m.chat_turn_toolErrorDetail()} message={errorText} />}
            {hasResult && !outputRange && legacyOutput === undefined && !report && !cancelled && (
              <JsonBlock label={m.chat_turn_result()} raw={tool.resultJson} value={result} />
            )}
          </DetailContainer>
        )}
      </div>
    );
  }

  // 2. apply_patch
  if (tool.name === 'apply_patch') {
    const changes = patchChanges;
    const failed = !cancelled && (tool.isError || !!nonBlankString(report?.error));
    const summary = customTitle ?? formatPatchSummary(parsedPatch, changes, failed, m);
    const totalAdded =
      changes.length > 0 ? changes.reduce((sum, item) => sum + item.added, 0) : (parsedPatch?.added ?? 0);
    const totalRemoved =
      changes.length > 0 ? changes.reduce((sum, item) => sum + item.removed, 0) : (parsedPatch?.removed ?? 0);
    const tone: ToolTone = cancelled ? 'muted' : failed ? 'danger' : !hasResult ? 'running' : 'neutral';
    const status = cancelled
      ? m.chat_turn_cancelled()
      : failed
        ? m.chat_turn_toolFailed()
        : !hasResult
          ? m.chat_turn_toolRunning()
          : undefined;
    const errorText = nonBlankString(report?.error);

    return (
      <div>
        <DisclosureHeading control={control} tone={tone}>
          <FileDiff className="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />
          <span
            dir="auto"
            className={cn(
              'min-w-0 font-medium',
              expanded ? 'whitespace-pre-wrap [overflow-wrap:anywhere]' : 'truncate',
            )}
          >
            {summary}
          </span>
          {(totalAdded > 0 || totalRemoved > 0) && (
            <span className="shrink-0 font-mono text-[11.5px] tabular-nums">
              {totalAdded > 0 && <span className="text-status-ok">+{totalAdded}</span>}
              {totalAdded > 0 && totalRemoved > 0 && ' '}
              {totalRemoved > 0 && <span className="text-danger">-{totalRemoved}</span>}
            </span>
          )}
          {status && <span className={cn('shrink-0 text-[12px]', toneSecondaryClass(tone))}>{status}</span>}
        </DisclosureHeading>
        {expanded && (
          <DetailContainer>
            <MetadataLine text={compactMetadataLine('apply_patch', [['status', nonBlankString(report?.status)]])} />
            {errorText && <ErrorLine label={m.chat_turn_toolErrorDetail()} message={errorText} />}
            <PatchChangesList changes={changes} m={m} />
            {parsedPatch && parsedPatch.lines.length > 0 ? (
              <PatchDiffViewer lines={parsedPatch.lines} m={m} />
            ) : !patchText && !hasResult ? (
              <p className="text-[12px] text-ink-3">{m.chat_turn_patchSummaryOnly()}</p>
            ) : !patchText && changes.length === 0 ? (
              <p className="text-[12px] text-ink-3">{m.chat_turn_patchEmpty()}</p>
            ) : null}
          </DetailContainer>
        )}
      </div>
    );
  }

  // 3. await_event (execution wait vs event/timer wait)
  if (tool.name === 'await_event') {
    const execWait = isExecutionWaitTool(tool.name, args, report);
    if (execWait) {
      const execId = parseExecutionId(report?.execution_id) ?? parseExecutionId(args?.execution_id);
      const failed = !cancelled && (tool.isError || !!nonBlankString(report?.error));
      let status: string | undefined;
      if (cancelled) status = m.chat_turn_cancelled();
      else if (report && (report.phase || report.execution_id)) status = formatExecutionStatus(report, m);
      else if (failed) status = m.chat_turn_toolError();
      else if (hasResult) status = m.workspace_outcome_unknown();
      else status = m.chat_turn_toolRunning();

      const tone = executionStatusTone(hasResult, cancelled, failed, report);
      const outputRange = parseOutputRange(report?.stdout);
      const errorText = nonBlankString(report?.error);
      const metaLine = compactMetadataLine('await_event', [
        ['execution_id', execId],
        ['offset', typeof args?.offset === 'number' ? String(args.offset) : undefined],
        ['yield_time_ms', typeof args?.yield_time_ms === 'number' ? String(args.yield_time_ms) : undefined],
        ['phase', nonBlankString(report?.phase)],
        [
          'exit_code',
          report?.phase === 'finished' && typeof report?.exit_code === 'number' ? String(report.exit_code) : undefined,
        ],
        ['signal', report?.phase === 'finished' ? nonBlankString(report?.signal) : undefined],
        ['timed_out', report?.timed_out === true ? 'true' : undefined],
        ['kill_requested', report?.kill_requested === true ? 'true' : undefined],
      ]);

      return (
        <div>
          <DisclosureHeading control={control} tone={tone}>
            <Clock className="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />
            <span className="shrink-0 font-medium">{customTitle ?? m.chat_turn_waitExecution()}</span>
            {execId && <code className="shrink-0 font-mono text-[11.5px] text-ink-3">{execId}</code>}
            {status && <span className={cn('shrink-0 text-[12px]', toneSecondaryClass(tone))}>{status}</span>}
            {report?.timed_out === true && (
              <span className="shrink-0 text-[12px] text-status-warning">{m.chat_turn_waitExpired()}</span>
            )}
            {report?.kill_requested === true && (
              <span className="shrink-0 text-[12px] text-ink-3">{m.workspace_stop_requested()}</span>
            )}
          </DisclosureHeading>
          {expanded && (
            <DetailContainer>
              <MetadataLine text={metaLine} />
              {outputRange && <OutputRangeBlock output={outputRange} m={m} />}
              {errorText && <ErrorLine label={m.chat_turn_toolErrorDetail()} message={errorText} />}
            </DetailContainer>
          )}
        </div>
      );
    }

    // Event / timer wait
    const deadline = !hasResult ? timestampToDate(tool.timeoutAt) : null;
    let detail = nonBlankString(args?.message);
    const rawIds = args?.events ?? args?.event_ids;
    const eventIds: string[] = [];
    if (Array.isArray(rawIds)) {
      for (const id of rawIds) {
        if (typeof id === 'string' && id.trim()) eventIds.push(id.trim());
      }
    }
    if (!detail && eventIds.length > 0) detail = eventIds.join(', ');
    const failed = hasResult && tool.isError && !cancelled;
    let status = !hasResult ? m.chat_turn_waiting() : m.chat_turn_call();
    let tone: ToolTone = !hasResult ? 'running' : 'neutral';
    if (cancelled) {
      status = m.chat_turn_cancelled();
      tone = 'muted';
    } else if (failed) {
      status = m.chat_turn_toolError();
      tone = 'danger';
    } else if (hasResult) {
      status = m.chat_turn_result();
      if (report) {
        if (report.simulated === true) status = m.chat_turn_simulated();
        else if (report.type === 'Work.Event.AwaitTimedOut' || report.status === 'timed_out') {
          status = m.chat_turn_waitExpired();
          tone = 'warning';
        } else if (
          (report.interrupted === true && report.reason === 'incoming_message') ||
          (report.status === 'interrupted' && report.reason === 'user_input')
        ) {
          status = m.chat_turn_waitInterrupted();
          tone = 'muted';
        } else if (report.status === 'interrupted' && report.reason === 'sibling_event_triggered') {
          status = m.chat_turn_waitSiblingTriggered();
          tone = 'muted';
        } else if (report.status === 'event_occurred') {
          status = m.chat_turn_waitOccurred();
          tone = 'neutral';
        }
      }
    }

    const timeoutSec = typeof args?.timeout === 'number' && Number.isFinite(args.timeout) ? args.timeout : undefined;
    const eventId = nonBlankString(report?.event_id);
    const occurredAt = formatTimestampString(report?.occurred_at, locale);
    const settledAt = formatTimestampString(report?.timestamp, locale);
    const waitError = nonBlankString(report?.error);

    return (
      <div>
        <DisclosureHeading control={control} tone={tone}>
          <Clock className="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />
          <span className="shrink-0 font-medium">{customTitle ?? m.chat_turn_wait()}</span>
          {detail && (
            <code
              className={cn(
                'min-w-0 font-mono text-[12px] text-ink-3',
                expanded ? 'whitespace-pre-wrap [overflow-wrap:anywhere]' : 'truncate',
              )}
              title={detail}
            >
              {detail}
            </code>
          )}
          <span className={cn('shrink-0 text-[12px]', toneSecondaryClass(tone))}>{status}</span>
        </DisclosureHeading>
        {expanded && (
          <DetailContainer>
            <MetadataLine
              text={compactMetadataLine('await_event', [
                [
                  'timeout',
                  timeoutSec !== undefined ? m.chat_turn_waitSeconds({ seconds: String(timeoutSec) }) : undefined,
                ],
              ])}
            />
            <dl className="space-y-1.5 text-[12px]">
              {eventIds.length > 0 && (
                <>
                  <dt className="text-ink-3">{m.chat_turn_waitEvents()}</dt>
                  <dd className="font-mono whitespace-pre-wrap text-ink [overflow-wrap:anywhere]">
                    {eventIds.join('\n')}
                  </dd>
                </>
              )}
              {deadline && (
                <>
                  <dt className="text-ink-3">{m.chat_turn_waitDeadline()}</dt>
                  <dd>
                    <time dateTime={deadline.toISOString()} title={deadline.toISOString()}>
                      {formatDateTime(tool.timeoutAt, locale)}
                    </time>
                  </dd>
                </>
              )}
              {eventId && (
                <>
                  <dt className="text-ink-3">{m.chat_turn_waitEventId()}</dt>
                  <dd className="font-mono text-ink [overflow-wrap:anywhere]">{eventId}</dd>
                </>
              )}
              {occurredAt && (
                <>
                  <dt className="text-ink-3">{m.chat_turn_waitOccurredAt()}</dt>
                  <dd>{occurredAt}</dd>
                </>
              )}
              {settledAt && (
                <>
                  <dt className="text-ink-3">{m.chat_turn_waitTimestamp()}</dt>
                  <dd>{settledAt}</dd>
                </>
              )}
            </dl>
            {waitError && <ErrorLine label={m.chat_turn_toolErrorDetail()} message={waitError} />}
            {tool.argumentsJson && (
              <JsonBlock label={m.chat_turn_arguments()} raw={tool.argumentsJson} value={parsed} />
            )}
            {hasResult && <JsonBlock label={status} raw={tool.resultJson} value={result} />}
          </DetailContainer>
        )}
      </div>
    );
  }

  // 4. read_output
  if (tool.name === 'read_output') {
    const execId = parseExecutionId(report?.execution_id) ?? parseExecutionId(args?.execution_id);
    const failed = !cancelled && (tool.isError || !!nonBlankString(report?.error));
    const status = cancelled
      ? m.chat_turn_cancelled()
      : report && (report.phase || report.execution_id)
        ? formatExecutionStatus(report, m)
        : failed
          ? m.chat_turn_toolError()
          : !hasResult
            ? m.chat_turn_toolRunning()
            : undefined;
    const tone = executionStatusTone(hasResult, cancelled, failed, report);
    const outputRange = parseOutputRange(report?.stdout);
    const errorText = nonBlankString(report?.error);
    const metaLine = compactMetadataLine('read_output', [
      ['execution_id', execId],
      ['offset', typeof args?.offset === 'number' ? String(args.offset) : undefined],
      ['phase', nonBlankString(report?.phase)],
      [
        'exit_code',
        report?.phase === 'finished' && typeof report?.exit_code === 'number' ? String(report.exit_code) : undefined,
      ],
      ['signal', report?.phase === 'finished' ? nonBlankString(report?.signal) : undefined],
    ]);

    return (
      <div>
        <DisclosureHeading control={control} tone={tone}>
          <FileText className="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />
          <span className="shrink-0 font-medium">{customTitle ?? m.chat_turn_toolReadOutput()}</span>
          {execId && <code className="shrink-0 font-mono text-[11.5px] text-ink-3">{execId}</code>}
          {status && <span className={cn('shrink-0 text-[12px]', toneSecondaryClass(tone))}>{status}</span>}
        </DisclosureHeading>
        {expanded && (
          <DetailContainer>
            <MetadataLine text={metaLine} />
            {outputRange && <OutputRangeBlock output={outputRange} m={m} />}
            {errorText && <ErrorLine label={m.chat_turn_toolErrorDetail()} message={errorText} />}
          </DetailContainer>
        )}
      </div>
    );
  }

  // 5. write_stdin
  if (tool.name === 'write_stdin') {
    const execId = parseExecutionId(report?.execution_id) ?? parseExecutionId(args?.execution_id);
    const outcome = nonBlankString(report?.outcome);
    const failed =
      !cancelled && (tool.isError || !!nonBlankString(report?.error) || (outcome !== undefined && outcome !== 'ok'));
    let status: string | undefined;
    if (cancelled) status = m.chat_turn_cancelled();
    else if (outcome === 'ok') status = m.chat_turn_toolInputSent();
    else if (outcome === 'unknown') status = m.chat_turn_toolInputUnknown();
    else if (outcome === 'rejected') status = m.chat_turn_toolInputRejected();
    else if (failed) status = m.chat_turn_toolError();
    else if (!hasResult) status = m.chat_turn_toolRunning();
    const tone: ToolTone = cancelled
      ? 'muted'
      : outcome === 'unknown'
        ? 'warning'
        : failed
          ? 'danger'
          : !hasResult
            ? 'running'
            : 'neutral';
    const data = typeof args?.data === 'string' ? args.data : undefined;
    const errorText = nonBlankString(report?.error);

    return (
      <div>
        <DisclosureHeading control={control} tone={tone}>
          <CornerDownLeft className="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />
          <span className="shrink-0 font-medium">{customTitle ?? m.chat_turn_toolWriteStdin()}</span>
          {execId && <code className="shrink-0 font-mono text-[11.5px] text-ink-3">{execId}</code>}
          {status && <span className={cn('shrink-0 text-[12px]', toneSecondaryClass(tone))}>{status}</span>}
        </DisclosureHeading>
        {expanded && (
          <DetailContainer>
            <MetadataLine
              text={compactMetadataLine('write_stdin', [
                ['execution_id', execId],
                ['outcome', outcome],
              ])}
            />
            {data !== undefined && <CodeBlock label={m.chat_turn_toolInput()} value={data} />}
            {errorText && <ErrorLine label={m.chat_turn_toolErrorDetail()} message={errorText} />}
          </DetailContainer>
        )}
      </div>
    );
  }

  // 6. stop_execution
  if (tool.name === 'stop_execution') {
    const execId = parseExecutionId(report?.execution_id) ?? parseExecutionId(args?.execution_id);
    const failed = !cancelled && (tool.isError || !!nonBlankString(report?.error));
    const status = cancelled
      ? m.chat_turn_cancelled()
      : report && (report.phase || report.execution_id)
        ? formatExecutionStatus(report, m)
        : failed
          ? m.chat_turn_toolError()
          : !hasResult
            ? m.chat_turn_toolRunning()
            : m.workspace_stop_requested();
    const tone = executionStatusTone(hasResult, cancelled, failed, report);
    const errorText = nonBlankString(report?.error);

    return (
      <div>
        <DisclosureHeading control={control} tone={tone}>
          <OctagonX className="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />
          <span className="shrink-0 font-medium">{customTitle ?? m.chat_turn_toolStopExecution()}</span>
          {execId && <code className="shrink-0 font-mono text-[11.5px] text-ink-3">{execId}</code>}
          {status && <span className={cn('shrink-0 text-[12px]', toneSecondaryClass(tone))}>{status}</span>}
        </DisclosureHeading>
        {expanded && (
          <DetailContainer>
            <MetadataLine
              text={compactMetadataLine('stop_execution', [
                ['execution_id', execId],
                ['phase', nonBlankString(report?.phase)],
                [
                  'exit_code',
                  report?.phase === 'finished' && typeof report?.exit_code === 'number'
                    ? String(report.exit_code)
                    : undefined,
                ],
                ['signal', report?.phase === 'finished' ? nonBlankString(report?.signal) : undefined],
              ])}
            />
            {errorText && <ErrorLine label={m.chat_turn_toolErrorDetail()} message={errorText} />}
          </DetailContainer>
        )}
      </div>
    );
  }

  // 7. workspace_connect
  if (tool.name === 'workspace_connect') {
    const failed = !cancelled && (tool.isError || !!nonBlankString(report?.error));
    const teamId = nonBlankString(report?.tenant_id);
    const command = nonBlankString(report?.command);
    const serverHint = nonBlankString(report?.server_hint);
    const nextStep = nonBlankString(report?.next_step);
    const errorText = nonBlankString(report?.error);
    const tone: ToolTone = cancelled ? 'muted' : failed ? 'danger' : !hasResult ? 'running' : 'neutral';
    const status = cancelled
      ? m.chat_turn_cancelled()
      : failed
        ? m.chat_turn_toolError()
        : !hasResult
          ? m.chat_turn_toolRunning()
          : undefined;

    return (
      <div>
        <DisclosureHeading control={control} tone={tone}>
          <Plug className="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />
          <span className="min-w-0 truncate font-medium">{customTitle ?? m.chat_turn_toolWorkspaceConnect()}</span>
          {teamId && <code className="shrink-0 font-mono text-[11.5px] text-ink-3">{teamId}</code>}
          {status && <span className={cn('shrink-0 text-[12px]', toneSecondaryClass(tone))}>{status}</span>}
        </DisclosureHeading>
        {expanded && (
          <DetailContainer>
            <MetadataLine text={compactMetadataLine('workspace_connect', [['tenant_id', teamId]])} />
            {command && <CodeBlock label={m.chat_turn_connectCommand()} value={command} />}
            {serverHint && <p className="text-[12px] text-ink-2 [overflow-wrap:anywhere]">{serverHint}</p>}
            {nextStep && (
              <div className="space-y-0.5">
                <p className="text-[11.5px] font-medium text-ink-3">{m.chat_turn_connectNextStep()}</p>
                <p className="text-[12px] text-ink-2 [overflow-wrap:anywhere]">{nextStep}</p>
              </div>
            )}
            {errorText && <ErrorLine label={m.chat_turn_toolErrorDetail()} message={errorText} />}
          </DetailContainer>
        )}
      </div>
    );
  }

  // 8. Generic / custom / unknown tool fallback
  const failed = !cancelled && tool.isError;
  const tone: ToolTone = cancelled ? 'muted' : failed ? 'danger' : !hasResult ? 'running' : 'neutral';
  const status = cancelled
    ? m.chat_turn_cancelled()
    : failed
      ? m.chat_turn_toolError()
      : !hasResult
        ? m.chat_turn_toolRunning()
        : undefined;
  const title = customTitle ?? (tool.name || m.chat_turn_call());

  return (
    <div>
      <DisclosureHeading control={control} tone={tone}>
        <Wrench className="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />
        <span
          dir="auto"
          className={cn('min-w-0 font-medium', expanded ? 'whitespace-pre-wrap [overflow-wrap:anywhere]' : 'truncate')}
        >
          {title}
        </span>
        {status && <span className={cn('shrink-0 text-[12px]', toneSecondaryClass(tone))}>{status}</span>}
      </DisclosureHeading>
      {expanded && (
        <DetailContainer>
          {tool.name && <MetadataLine text={`${m.chat_turn_toolName()}: ${tool.name}`} />}
          {tool.argumentsJson && <JsonBlock label={m.chat_turn_arguments()} raw={tool.argumentsJson} value={parsed} />}
          {hasResult && (
            <JsonBlock
              label={failed ? m.chat_turn_toolError() : m.chat_turn_result()}
              raw={tool.resultJson}
              value={result}
            />
          )}
        </DetailContainer>
      )}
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
        <output className="flex items-center gap-2 px-1.5 py-1 text-[13px] text-ink-3">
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
      const heading = formatWorkGroupHeading(toolCount, progressCount, reasoningCount, m);
      return (
        <DisclosureHeading control={control} tone="muted" className="text-[13px]">
          <span className="sr-only">{m.chat_turn_work()}: </span>
          <span className="font-medium text-ink-2">{heading.primary}</span>
          {heading.secondary.map((part) => (
            <span key={part} className="text-[12px] text-ink-3 tabular-nums">
              · {part}
            </span>
          ))}
        </DisclosureHeading>
      );
    }
    case 'progress': {
      const expanded = !!control?.expanded;
      const preview = expanded ? content.value : singleLinePreview(content.value, 160) || content.value;
      const countLabel =
        control?.count != null && control.count > 0n
          ? control.count === 1n
            ? m.chat_work_actionSingle()
            : m.chat_work_actions({ count: control.count.toString() })
          : undefined;
      if (!control) {
        return (
          <div className="flex items-start gap-2 px-1.5 py-1 text-[13.5px] leading-5 text-ink">
            <span aria-hidden="true" className="mt-2 size-1.5 shrink-0 rounded-full bg-line-strong" />
            <p dir="auto" className="min-w-0 flex-1 font-medium whitespace-pre-wrap [overflow-wrap:anywhere]">
              {content.value}
            </p>
          </div>
        );
      }
      return (
        <DisclosureHeading control={control} trailing={countLabel}>
          <span
            dir="auto"
            className={cn(
              'min-w-0 font-medium text-ink',
              expanded ? 'whitespace-pre-wrap [overflow-wrap:anywhere]' : 'truncate',
            )}
          >
            {preview}
          </span>
        </DisclosureHeading>
      );
    }
    case 'reasoningText': {
      const expanded = !!control?.expanded;
      const excerpt = singleLinePreview(content.value, 120);
      const label = m.chat_turn_reasoning();
      return (
        <div>
          <DisclosureHeading control={control} tone="muted" className="text-[13px]">
            <span className="shrink-0 font-medium text-ink-2">{label}</span>
            {!expanded && excerpt && (
              <span dir="auto" className="min-w-0 truncate text-[12.5px] text-ink-3">
                {excerpt}
              </span>
            )}
          </DisclosureHeading>
          {expanded && (
            <DetailContainer>
              <p
                dir="auto"
                className="text-[13.5px] leading-relaxed whitespace-pre-wrap text-ink-2 [overflow-wrap:anywhere]"
              >
                {content.value}
              </p>
            </DetailContainer>
          )}
        </div>
      );
    }
    default:
      return null;
  }
}
