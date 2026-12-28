import { ChatWorkEventKind, type ChatTool, type ChatWorkEvent } from '@memoh/api-sdk';
import { Button, CopyButton, Spinner, cn } from '@memoh/ui';
import { Markdown } from '@memoh/ui/markdown';
import {
  Activity,
  ChevronRight,
  Clock,
  CornerDownLeft,
  FileDiff,
  FileText,
  Image as ImageIcon,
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
  asSingleLineCollapsedPreview,
  compactMetadataLine,
  executionStatusTone,
  extractToolDisplayTitle,
  formatExecutionStatus,
  formatJsonDetail,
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

function toneBadgeClass(tone: ToolTone): string {
  switch (tone) {
    case 'danger':
      return 'bg-danger/10 text-danger';
    case 'warning':
      return 'bg-status-warning/12 text-status-warning';
    case 'running':
      return 'bg-accent/10 text-accent';
    case 'muted':
      return 'bg-hover text-ink-3';
    default:
      return 'bg-hover-soft text-ink-3';
  }
}

function StatusPill({ tone, children }: { tone: ToolTone; children: ReactNode }) {
  return (
    <span
      className={cn(
        'inline-flex shrink-0 items-center rounded-xs px-1.5 py-0.5 text-[11.5px] leading-4 font-medium',
        toneBadgeClass(tone),
      )}
    >
      {children}
    </span>
  );
}

export function DisclosureHeading({
  control,
  tone = 'neutral',
  variant = 'tool',
  trailing,
  showRunningSpinner = false,
  className,
  children,
}: {
  control: Disclosure;
  tone?: ToolTone;
  variant?: 'group' | 'progress' | 'tool' | 'reasoning';
  trailing?: ReactNode;
  showRunningSpinner?: boolean;
  className?: string;
  children: ReactNode;
}) {
  const expanded = !!control?.expanded;
  const loading = !!control?.loading;
  const isToolMark = variant === 'tool';
  return (
    <button
      type="button"
      aria-expanded={control?.expanded}
      disabled={!control}
      onClick={control?.toggle}
      className={cn(
        'flex min-h-8 w-full max-w-full cursor-pointer items-start rounded-md px-2 py-1 text-left text-[14px] leading-[21px] transition-colors hover:bg-hover-soft focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none disabled:cursor-default disabled:hover:bg-transparent',
        isToolMark ? 'gap-2' : 'gap-1',
        toneTextClass(tone),
        className,
      )}
    >
      <span
        className={cn(
          'inline-flex shrink-0 items-center',
          isToolMark ? 'h-6 w-5 justify-start' : 'h-[21px] w-3.5 justify-center',
          toneSecondaryClass(tone),
        )}
        aria-hidden="true"
      >
        {loading ? (
          <Spinner size="sm" className="size-3" />
        ) : (
          <ChevronRight
            className={cn('transition-transform', isToolMark ? 'size-4' : 'size-3', expanded && 'rotate-90')}
          />
        )}
      </span>
      <span className="flex min-w-0 flex-1 flex-wrap items-center gap-x-2 gap-y-0.5">{children}</span>
      {showRunningSpinner && (
        <span className="ml-1 inline-flex h-[21px] shrink-0 items-center text-accent" aria-hidden="true">
          <Spinner size="sm" className="size-3" />
        </span>
      )}
      {trailing ? (
        <span className="ml-2 inline-flex h-[21px] shrink-0 items-center text-[12px] leading-[17px] text-ink-3 tabular-nums">
          {trailing}
        </span>
      ) : null}
    </button>
  );
}

function DetailContainer({ variant = 'tool', children }: { variant?: 'tool' | 'reasoning'; children: ReactNode }) {
  return (
    <div
      data-testid={variant === 'reasoning' ? 'history-reasoning-guide' : 'history-tool-detail-guide'}
      className={cn(
        'mt-0.5 space-y-1.5 border-l border-line-strong/55 pr-2 pt-0.5 pb-1 text-[13px] leading-[19px] text-ink-2 select-text',
        variant === 'reasoning' ? 'ml-[13.5px] pl-3' : 'ml-[15px] pl-3',
      )}
    >
      {children}
    </div>
  );
}

function CollapsibleDetailSection({
  label,
  defaultExpanded = false,
  children,
}: {
  label: string;
  defaultExpanded?: boolean;
  children: ReactNode;
}) {
  const [open, setOpen] = useState(defaultExpanded);
  return (
    <div className="w-full">
      <button
        type="button"
        aria-expanded={open}
        onClick={() => setOpen((prev) => !prev)}
        className="flex min-h-7 w-full cursor-pointer items-center gap-2 rounded-md px-1.5 py-0.5 text-left text-[13.5px] leading-5 text-ink transition-colors hover:bg-hover-soft focus-visible:ring-2 focus-visible:ring-accent focus-visible:outline-none"
      >
        <ChevronRight
          className={cn('size-3.5 shrink-0 text-ink-3 transition-transform', open && 'rotate-90')}
          aria-hidden="true"
        />
        <span className="min-w-0 flex-1 font-medium">{label}</span>
      </button>
      {open && <div className="mt-1 pl-5">{children}</div>}
    </div>
  );
}

function MetadataLine({ text }: { text: string }) {
  return (
    <p dir="ltr" className="text-[12px] leading-[17px] text-ink-3 [overflow-wrap:anywhere]">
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
        <div className="flex flex-wrap items-center justify-between gap-2 text-[12px] leading-[17px] text-ink-3">
          <div className="flex flex-wrap items-baseline gap-x-2 gap-y-0.5">
            {label && <span className="text-ink-3">{label}</span>}
            {meta && <span className="font-mono text-[11px] text-ink-3">{meta}</span>}
          </div>
          {copyable && !isEmpty && <CopyButton value={value} className="h-6 px-1.5 text-[11px]" />}
        </div>
      )}
      <div className="rounded-sm border border-line-strong/60 bg-inset/70 px-2.5 py-1.5">
        {isEmpty && emptyLabel ? (
          <p className="font-mono text-[12px] text-ink-3">{emptyLabel}</p>
        ) : (
          <pre
            dir="ltr"
            className="scroll-thin max-h-80 overflow-auto font-mono text-[12.5px] leading-[19px] whitespace-pre-wrap text-ink [overflow-wrap:anywhere]"
          >
            {value}
          </pre>
        )}
      </div>
    </div>
  );
}

function JsonBlock({ label, raw, value }: { label?: string; raw: string; value: unknown }) {
  const formatted = formatJsonDetail(raw, value);
  return <CodeBlock label={label} value={formatted} />;
}

function OutputRangeBlock({ output, label, m }: { output: OutputRangeModel; label?: string; m: PortalMessages }) {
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
      label={label ?? m.chat_turn_toolOutput()}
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

function PatchDiffViewer({
  lines,
  changes,
  rawPatch,
  m,
}: {
  lines: readonly PatchDiffLine[];
  changes: readonly PatchChangeModel[];
  rawPatch?: string;
  m: PortalMessages;
}) {
  const [visible, setVisible] = useState(PATCH_PAGE_SIZE);
  const shown = lines.slice(0, visible);
  const remaining = Math.max(0, lines.length - visible);
  return (
    <div className="space-y-1.5">
      {rawPatch && (
        <div className="flex justify-end">
          <CopyButton value={rawPatch} className="h-6 px-1.5 text-[11px]" />
        </div>
      )}
      <div
        dir="ltr"
        className="scroll-thin max-h-96 overflow-auto rounded-sm border border-line-strong/60 bg-inset/70 py-1 font-mono text-[13px] leading-[19px]"
      >
        {shown.map((line, idx) => {
          if (line.kind === 'file') {
            const change = line.fileIndex !== undefined ? changes[line.fileIndex] : undefined;
            const fileAdded = change?.added ?? line.added ?? 0;
            const fileRemoved = change?.removed ?? line.removed ?? 0;
            const badStatus =
              change && (change.status === 'rejected' || change.status === 'conflict' || change.status === 'unknown');
            const opBadge = line.operation ? formatPatchOperation(line.operation, m) : undefined;
            return (
              <div
                key={idx}
                className={cn(
                  'flex flex-wrap items-center justify-between gap-2 px-2 py-1 font-bold text-ink',
                  idx > 0 && 'mt-1 border-t border-line/70 pt-1.5',
                )}
              >
                <span className="min-w-0 [overflow-wrap:anywhere]">{line.text}</span>
                <span className="flex shrink-0 items-center gap-1.5 font-sans text-[11px] font-medium">
                  {opBadge && <span className="rounded-xs bg-selected px-1.5 py-0.5 text-ink-2">{opBadge}</span>}
                  {change?.status && (
                    <span
                      className={cn(
                        'rounded-xs px-1.5 py-0.5',
                        badStatus ? 'bg-danger/10 text-danger' : 'bg-hover text-ink-3',
                      )}
                    >
                      {formatPatchStatus(change.status, m)}
                    </span>
                  )}
                  {(fileAdded > 0 || fileRemoved > 0) && (
                    <span className="font-mono text-[11.5px] font-normal tabular-nums">
                      {fileAdded > 0 && <span className="text-status-ok">+{fileAdded}</span>}
                      {fileAdded > 0 && fileRemoved > 0 && ' '}
                      {fileRemoved > 0 && <span className="text-danger">-{fileRemoved}</span>}
                    </span>
                  )}
                </span>
              </div>
            );
          }
          return (
            <div
              key={idx}
              className={cn(
                'px-2 whitespace-pre-wrap [overflow-wrap:anywhere]',
                line.kind === 'hunk' && 'bg-hover-soft/70 py-0.5 text-[12px] text-ink-3',
                line.kind === 'addition' && 'bg-status-ok/8 text-status-ok',
                line.kind === 'removal' && 'bg-danger/8 text-danger',
                line.kind === 'context' && 'text-ink-3',
                line.kind === 'metadata' && 'font-sans text-[12px] text-ink-3',
                line.kind === 'failure' && 'font-sans text-danger',
              )}
            >
              {line.text}
            </div>
          );
        })}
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
    const scriptTitleFallback = !customTitle && script ? singleLinePreview(script, 80) : undefined;
    const displayTitle = customTitle ?? (scriptTitleFallback || m.chat_turn_startExecution());
    const workdir = nonBlankString(args?.workdir) ?? nonBlankString(args?.cwd);
    const shell = nonBlankString(args?.shell) ?? nonBlankString(args?.interpreter) ?? nonBlankString(report?.shell);
    const envBlock = formatEnvEntries(args?.env);
    const failed = !cancelled && (tool.isError || !!nonBlankString(report?.error));
    let status: string | undefined;
    if (cancelled) status = m.chat_turn_cancelled();
    else if (report && (report.phase || report.execution_id)) status = formatExecutionStatus(report, m);
    else if (failed) status = m.chat_turn_toolError();
    else if (hasResult) status = m.workspace_outcome_unknown();
    else status = m.chat_turn_toolRunning();

    const tone = executionStatusTone(hasResult, cancelled, failed, report);
    const isRunning = !cancelled && !failed && (!hasResult || report?.phase === 'running');
    const outputRange = parseOutputRange(report?.stdout);
    const stderrRange = parseOutputRange(report?.stderr);
    const legacyOutput = !outputRange && typeof report?.output === 'string' ? report.output : undefined;
    const errorText =
      nonBlankString(report?.error) ?? (tool.isError && typeof result === 'string' && !cancelled ? result : undefined);

    const metaLine = compactMetadataLine('spawn_script', [
      ['execution_id', execId],
      ['cwd', workdir],
      ['interpreter', shell],
      ['yield_time_ms', typeof args?.yield_time_ms === 'number' ? String(args.yield_time_ms) : undefined],
      ['timeout', typeof args?.timeout === 'number' ? `${args.timeout}s` : undefined],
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
        <DisclosureHeading control={control} tone={tone} showRunningSpinner={isRunning}>
          <Terminal className="size-3.5 shrink-0" aria-hidden="true" />
          <span
            dir="auto"
            className={cn(
              'min-w-0 font-semibold',
              expanded ? 'whitespace-pre-wrap [overflow-wrap:anywhere]' : 'truncate',
            )}
          >
            {displayTitle}
          </span>
          {execId && <code className="shrink-0 font-mono text-[11.5px] text-ink-3">{execId}</code>}
          {status && <StatusPill tone={tone}>{status}</StatusPill>}
          {report?.timed_out === true && <StatusPill tone="warning">{m.chat_turn_waitExpired()}</StatusPill>}
          {report?.kill_requested === true && <StatusPill tone="muted">{m.workspace_stop_requested()}</StatusPill>}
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
            {stderrRange && <OutputRangeBlock output={stderrRange} label={m.chat_turn_toolStderr()} m={m} />}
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
    const isRunning = !cancelled && !failed && !hasResult;
    const summary = customTitle ?? formatPatchSummary(parsedPatch, changes, failed, m, isRunning);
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
    const showFlatChanges = changes.length > 0 && (!parsedPatch || parsedPatch.lines.length === 0);

    return (
      <div>
        <DisclosureHeading control={control} tone={tone} showRunningSpinner={isRunning}>
          <FileDiff className="size-3.5 shrink-0" aria-hidden="true" />
          <span
            dir="auto"
            className={cn(
              'min-w-0 font-semibold',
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
          {status && <StatusPill tone={tone}>{status}</StatusPill>}
        </DisclosureHeading>
        {expanded && (
          <DetailContainer>
            <MetadataLine text={compactMetadataLine('apply_patch', [['status', nonBlankString(report?.status)]])} />
            {errorText && <ErrorLine label={m.chat_turn_toolErrorDetail()} message={errorText} />}
            {showFlatChanges && <PatchChangesList changes={changes} m={m} />}
            {parsedPatch && parsedPatch.lines.length > 0 ? (
              <PatchDiffViewer lines={parsedPatch.lines} changes={changes} rawPatch={patchText} m={m} />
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
      const isRunning = !cancelled && !failed && (!hasResult || report?.phase === 'running');
      const outputRange = parseOutputRange(report?.stdout);
      const stderrRange = parseOutputRange(report?.stderr);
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
          <DisclosureHeading control={control} tone={tone} showRunningSpinner={isRunning}>
            <Clock className="size-3.5 shrink-0" aria-hidden="true" />
            <span className="shrink-0 font-semibold">{customTitle ?? m.chat_turn_waitExecution()}</span>
            {execId && <code className="shrink-0 font-mono text-[11.5px] text-ink-3">{execId}</code>}
            {status && <StatusPill tone={tone}>{status}</StatusPill>}
            {report?.timed_out === true && <StatusPill tone="warning">{m.chat_turn_waitExpired()}</StatusPill>}
            {report?.kill_requested === true && <StatusPill tone="muted">{m.workspace_stop_requested()}</StatusPill>}
          </DisclosureHeading>
          {expanded && (
            <DetailContainer>
              <MetadataLine text={metaLine} />
              {outputRange && <OutputRangeBlock output={outputRange} m={m} />}
              {stderrRange && <OutputRangeBlock output={stderrRange} label={m.chat_turn_toolStderr()} m={m} />}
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
    const timeoutSec = typeof args?.timeout === 'number' && Number.isFinite(args.timeout) ? args.timeout : undefined;
    if (!detail && eventIds.length > 0) detail = eventIds.join(', ');
    if (!detail && eventIds.length === 0 && timeoutSec !== undefined) {
      detail = m.chat_turn_waitSeconds({ seconds: String(timeoutSec) });
    }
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
        } else if (report.status === 'delivery_failed' || nonBlankString(report.delivery_failed_reason)) {
          status = m.chat_turn_waitDeliveryFailed();
          tone = 'danger';
        } else if (report.status === 'retired' || nonBlankString(report.retired_reason)) {
          status = m.chat_turn_waitRetired();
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

    const eventId = nonBlankString(report?.event_id);
    const occurredAt = formatTimestampString(report?.occurred_at, locale);
    const settledAt = formatTimestampString(report?.timestamp, locale);
    const outcomeReason =
      nonBlankString(report?.delivery_failed_reason) ??
      nonBlankString(report?.retired_reason) ??
      nonBlankString(report?.reason);
    const waitError = nonBlankString(report?.error);
    const isRunning = !cancelled && !failed && !hasResult;

    return (
      <div>
        <DisclosureHeading control={control} tone={tone} showRunningSpinner={isRunning}>
          <Clock className="size-3.5 shrink-0" aria-hidden="true" />
          <span className="shrink-0 font-semibold">{customTitle ?? m.chat_turn_wait()}</span>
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
                  <dd className="flex flex-wrap gap-1.5">
                    {eventIds.map((id) => (
                      <code
                        key={id}
                        className="rounded-xs border border-line bg-inset/70 px-1.5 py-0.5 font-mono text-[11.5px] text-ink [overflow-wrap:anywhere]"
                      >
                        {id}
                      </code>
                    ))}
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
              {outcomeReason && (
                <>
                  <dt className="text-ink-3">{m.chat_turn_waitReason()}</dt>
                  <dd className={cn('[overflow-wrap:anywhere]', tone === 'danger' ? 'text-danger' : 'text-ink')}>
                    {outcomeReason}
                  </dd>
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
    const isRunning = !cancelled && !failed && !hasResult;
    const outputRange = parseOutputRange(report?.stdout);
    const stderrRange = parseOutputRange(report?.stderr);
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
        <DisclosureHeading control={control} tone={tone} showRunningSpinner={isRunning}>
          <FileText className="size-3.5 shrink-0" aria-hidden="true" />
          <span className="shrink-0 font-semibold">{customTitle ?? m.chat_turn_toolReadOutput()}</span>
          {execId && <code className="shrink-0 font-mono text-[11.5px] text-ink-3">{execId}</code>}
          {status && <StatusPill tone={tone}>{status}</StatusPill>}
        </DisclosureHeading>
        {expanded && (
          <DetailContainer>
            <MetadataLine text={metaLine} />
            {outputRange && <OutputRangeBlock output={outputRange} m={m} />}
            {stderrRange && <OutputRangeBlock output={stderrRange} label={m.chat_turn_toolStderr()} m={m} />}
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
    const eof = args?.eof === true;
    const isRunning = !cancelled && !failed && !hasResult;
    const errorText = nonBlankString(report?.error);

    return (
      <div>
        <DisclosureHeading control={control} tone={tone} showRunningSpinner={isRunning}>
          <CornerDownLeft className="size-3.5 shrink-0" aria-hidden="true" />
          <span className="shrink-0 font-semibold">{customTitle ?? m.chat_turn_toolWriteStdin()}</span>
          {execId && <code className="shrink-0 font-mono text-[11.5px] text-ink-3">{execId}</code>}
          {status && <StatusPill tone={tone}>{status}</StatusPill>}
        </DisclosureHeading>
        {expanded && (
          <DetailContainer>
            <MetadataLine
              text={compactMetadataLine('write_stdin', [
                ['execution_id', execId],
                ['eof', eof ? 'true' : undefined],
                ['outcome', outcome],
              ])}
            />
            {data !== undefined && (
              <CodeBlock
                label={m.chat_turn_toolInput()}
                meta={eof ? m.chat_turn_toolInputEof() : undefined}
                value={data}
                emptyLabel={m.chat_turn_toolInputEmpty()}
              />
            )}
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
    const isRunning = !cancelled && !failed && !hasResult;
    const errorText = nonBlankString(report?.error);

    return (
      <div>
        <DisclosureHeading control={control} tone={tone} showRunningSpinner={isRunning}>
          <OctagonX className="size-3.5 shrink-0" aria-hidden="true" />
          <span className="shrink-0 font-semibold">{customTitle ?? m.chat_turn_toolStopExecution()}</span>
          {execId && <code className="shrink-0 font-mono text-[11.5px] text-ink-3">{execId}</code>}
          {status && <StatusPill tone={tone}>{status}</StatusPill>}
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
    const isRunning = !cancelled && !failed && !hasResult;
    const status = cancelled
      ? m.chat_turn_cancelled()
      : failed
        ? m.chat_turn_toolError()
        : !hasResult
          ? m.chat_turn_toolRunning()
          : undefined;

    return (
      <div>
        <DisclosureHeading control={control} tone={tone} showRunningSpinner={isRunning}>
          <Plug className="size-3.5 shrink-0" aria-hidden="true" />
          <span
            className={cn(
              'min-w-0 font-semibold',
              expanded ? 'whitespace-pre-wrap [overflow-wrap:anywhere]' : 'truncate',
            )}
          >
            {customTitle ?? m.chat_turn_toolWorkspaceConnect()}
          </span>
          {teamId && <code className="shrink-0 font-mono text-[11.5px] text-ink-3">{teamId}</code>}
          {status && <StatusPill tone={tone}>{status}</StatusPill>}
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

  // 7b. read_media (aligned with Kodex StableReadMedia / PendingReadMedia)
  if (tool.name === 'read_media') {
    const failed = !cancelled && (tool.isError || !!nonBlankString(report?.error));
    const isRunning = !cancelled && !failed && !hasResult;
    const mediaPath = nonBlankString(args?.path);
    const detail = nonBlankString(args?.detail);
    const outputDetail = nonBlankString(report?.detail);
    const errorText =
      nonBlankString(report?.error) ?? (tool.isError && typeof result === 'string' && !cancelled ? result : undefined);
    const tone: ToolTone = cancelled ? 'muted' : failed ? 'danger' : !hasResult ? 'running' : 'neutral';
    const summary =
      customTitle ??
      (failed
        ? m.chat_turn_toolReadMediaFailed()
        : isRunning
          ? mediaPath
            ? m.chat_turn_toolReadMediaRunningPath({ path: singleLinePreview(mediaPath, 160) })
            : m.chat_turn_toolReadMediaRunning()
          : mediaPath
            ? m.chat_turn_toolReadMediaPath({ path: singleLinePreview(mediaPath, 160) })
            : m.chat_turn_toolReadMedia());
    const status = cancelled
      ? m.chat_turn_cancelled()
      : failed
        ? m.chat_turn_toolFailed()
        : isRunning
          ? m.chat_turn_toolRunning()
          : undefined;
    return (
      <div>
        <DisclosureHeading control={control} tone={tone} showRunningSpinner={isRunning}>
          <ImageIcon className="size-3.5 shrink-0" aria-hidden="true" />
          <span
            dir="auto"
            className={cn(
              'min-w-0 font-semibold',
              expanded ? 'whitespace-pre-wrap [overflow-wrap:anywhere]' : 'truncate',
            )}
          >
            {summary}
          </span>
          {status && <StatusPill tone={tone}>{status}</StatusPill>}
        </DisclosureHeading>
        {expanded && (
          <DetailContainer>
            <MetadataLine
              text={compactMetadataLine('read_media', [
                ['detail', detail && detail !== 'high' ? detail : undefined],
                ['output_detail', outputDetail && outputDetail !== (detail ?? 'high') ? outputDetail : undefined],
              ])}
            />
            {mediaPath && <MetadataLine text={`path: ${mediaPath}`} />}
            {errorText && <ErrorLine label={m.chat_turn_toolErrorDetail()} message={errorText} />}
          </DetailContainer>
        )}
      </div>
    );
  }

  // 8. Generic / custom / unknown tool fallback
  const failed = !cancelled && tool.isError;
  const isRunning = !cancelled && !failed && !hasResult;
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
      <DisclosureHeading control={control} tone={tone} showRunningSpinner={isRunning}>
        <Wrench className="size-3.5 shrink-0" aria-hidden="true" />
        <span
          dir="auto"
          className={cn(
            'min-w-0 font-semibold',
            expanded ? 'whitespace-pre-wrap [overflow-wrap:anywhere]' : 'truncate',
          )}
        >
          {title}
        </span>
        {status && <StatusPill tone={tone}>{status}</StatusPill>}
      </DisclosureHeading>
      {expanded && (
        <DetailContainer>
          {tool.name && <MetadataLine text={`${m.chat_turn_toolName()}: ${tool.name}`} />}
          {tool.argumentsJson && (
            <CollapsibleDetailSection label={m.chat_turn_arguments()} defaultExpanded>
              <JsonBlock raw={tool.argumentsJson} value={parsed} />
            </CollapsibleDetailSection>
          )}
          {hasResult && (
            <CollapsibleDetailSection label={failed ? m.chat_turn_toolError() : m.chat_turn_result()} defaultExpanded>
              <JsonBlock raw={tool.resultJson} value={result} />
            </CollapsibleDetailSection>
          )}
        </DetailContainer>
      )}
    </div>
  );
});

const WorkEventRow = memo(function WorkEventRow({ event, control }: { event: ChatWorkEvent; control: Disclosure }) {
  const m = useMessages();
  switch (event.kind) {
    case ChatWorkEventKind.EXECUTION_UPDATED: {
      const execId = event.executionId.trim();
      const status = event.status.trim();
      const hasExitCode = event.exitCode !== undefined;
      const failed = hasExitCode ? event.exitCode !== 0 : status === 'killed' || status === 'failed';
      let outcome = status || m.workspace_outcome_unknown();
      if (status === 'finished' && hasExitCode) {
        outcome = m.workspace_exit({ code: String(event.exitCode) });
      } else if (status === 'finished') {
        outcome = m.workspace_finished();
      } else if (status === 'running') {
        outcome = m.workspace_started();
      } else if (status === 'registered') {
        outcome = m.workspace_registered();
      } else if (status === 'start_unconfirmed') {
        outcome = m.workspace_unconfirmed();
      }
      const summary = m.chat_event_executionSummary({ id: execId || '—', outcome });
      const expanded = !!control?.expanded;
      return (
        <div data-testid="history-work-event">
          <DisclosureHeading control={control} tone={failed ? 'danger' : 'neutral'}>
            <Terminal className="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />
            <span
              className={cn(
                'min-w-0 font-medium',
                expanded ? 'whitespace-pre-wrap [overflow-wrap:anywhere]' : 'truncate',
              )}
            >
              {summary}
            </span>
          </DisclosureHeading>
          {expanded && (
            <DetailContainer>
              {execId && <MetadataLine text={`${m.chat_event_executionId()}: ${execId}`} />}
              <MetadataLine text={`${m.chat_event_executionStatus()}: ${outcome}`} />
              {hasExitCode && <MetadataLine text={`${m.chat_event_executionExitCode()}: ${String(event.exitCode)}`} />}
            </DetailContainer>
          )}
        </div>
      );
    }
    case ChatWorkEventKind.DYNAMIC_EVENT_OBSERVED:
      return (
        <div
          data-testid="history-work-event"
          className="flex items-start gap-2 py-1 text-[13px] text-ink-3 [overflow-wrap:anywhere]"
        >
          <Activity className="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />
          <span>{m.chat_event_dynamicObserved({ id: event.eventId.trim() })}</span>
        </div>
      );
    case ChatWorkEventKind.AWAIT_TIMED_OUT: {
      const ids = event.eventIds.map((id) => id.trim()).filter(Boolean);
      const base = ids.length ? m.chat_event_awaitTimedOutFor({ ids: ids.join(', ') }) : m.chat_event_awaitTimedOut();
      const note = event.message.trim();
      return (
        <div
          data-testid="history-work-event"
          className="flex items-start gap-2 py-1 text-[13px] text-ink-3 [overflow-wrap:anywhere]"
        >
          <Clock className="mt-0.5 size-3.5 shrink-0" aria-hidden="true" />
          <span>{note ? `${base}: ${note}` : base}</span>
        </div>
      );
    }
    default:
      return null;
  }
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
    case 'workEvent':
      return <WorkEventRow event={content.value} control={control} />;
    case 'work': {
      const { progressCount, toolCount, reasoningCount, eventCount } = content.value;
      const heading = formatWorkGroupHeading(toolCount, progressCount, reasoningCount, m, eventCount);
      return (
        <DisclosureHeading control={control} variant="group" tone="muted" className="text-[14px]">
          <span className="sr-only">{m.chat_turn_work()}: </span>
          <span className="font-normal text-ink-3">{heading.primary}</span>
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
      const preview = expanded ? content.value : asSingleLineCollapsedPreview(content.value) || content.value;
      const countLabel =
        control?.count != null && control.count > 0n
          ? control.count === 1n
            ? m.chat_work_actionSingle()
            : m.chat_work_actions({ count: control.count.toString() })
          : undefined;
      if (!control) {
        return (
          <div
            data-testid="history-progress-note-leaf"
            className="flex min-h-8 items-start gap-1 px-2 py-1 text-[14px] leading-[21px] text-ink select-text"
          >
            <span
              aria-hidden="true"
              data-testid="history-progress-note-leaf-marker"
              className="inline-flex h-[21px] w-3.5 shrink-0 items-center justify-center"
            >
              <span className="size-1.5 rounded-full bg-ink-3" />
            </span>
            <p dir="auto" className="min-w-0 flex-1 font-bold whitespace-pre-wrap [overflow-wrap:anywhere]">
              {content.value}
            </p>
          </div>
        );
      }
      return (
        <DisclosureHeading control={control} variant="progress" trailing={countLabel}>
          <span
            dir="auto"
            className={cn(
              'min-w-0 font-bold text-ink',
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
      const isStreamingReasoning = row.key.startsWith('reasoning:');
      const normalizedPreview = asSingleLineCollapsedPreview(content.value);
      const excerpt = normalizedPreview ? singleLinePreview(normalizedPreview, 120) : '';
      const label = m.chat_turn_reasoning();
      if (isStreamingReasoning && !control) {
        return (
          <div>
            <div
              data-testid="history-streaming-reasoning-heading"
              className="flex min-h-8 items-center gap-2 px-2 py-0.5 text-[14px] leading-[21px] font-medium text-ink-3"
            >
              <span aria-hidden="true" className="inline-flex w-5 shrink-0 items-center pl-1">
                <span className="size-1.5 rounded-full bg-ink-3" />
              </span>
              <span>{m.chat_turn_thinking()}</span>
            </div>
            <DetailContainer variant="reasoning">
              <Markdown content={content.value} isStreaming dense />
            </DetailContainer>
          </div>
        );
      }
      return (
        <div>
          <DisclosureHeading control={control} variant="reasoning" tone="muted" className="text-[14px]">
            <span
              dir="auto"
              className={cn(
                'min-w-0 font-medium text-ink-3',
                expanded ? 'whitespace-pre-wrap [overflow-wrap:anywhere]' : 'truncate',
              )}
            >
              {!expanded && excerpt ? `${label}: ${excerpt}` : label}
            </span>
          </DisclosureHeading>
          {expanded && (
            <DetailContainer variant="reasoning">
              <Markdown content={content.value} isStreaming={isStreamingReasoning} dense />
            </DetailContainer>
          )}
        </div>
      );
    }
    default:
      return null;
  }
}
