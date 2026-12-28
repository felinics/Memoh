import type { ChatTool } from '@memoh/api-sdk';
import type { PortalMessages } from '#shared/i18n';
import { isRecord } from '#shared/lib/browser';

export type ToolTone = 'neutral' | 'running' | 'warning' | 'danger' | 'muted';

export interface OutputRangeModel {
  data: string;
  offset?: number;
  nextOffset?: number;
  eof: boolean;
  truncated: boolean;
  lost: boolean;
  unavailable: boolean;
  encoding?: string;
}

export interface PatchChangeModel {
  operation: string;
  status: string;
  moved: boolean;
  added: number;
  removed: number;
}

export type PatchDiffLineKind = 'file' | 'context' | 'addition' | 'removal' | 'metadata' | 'failure';

export interface PatchDiffLine {
  kind: PatchDiffLineKind;
  text: string;
}

const EXECUTION_ID_RE = /^exec_[0-7][0-9abcdefghjkmnpqrstvwxyz]{25}$/;
const SIGNAL_RE = /^SIG[A-Z0-9]{1,16}$/;

export function parseJsonSafe(raw: string): unknown {
  if (!raw) return null;
  try {
    return JSON.parse(raw);
  } catch {
    return null;
  }
}

export function parseExecutionId(value: unknown): string | undefined {
  return typeof value === 'string' && EXECUTION_ID_RE.test(value) && value !== 'exec_00000000000000000000000000'
    ? value
    : undefined;
}

export function singleLinePreview(text: string, maxLength = 120): string {
  const line = text
    .split(/\r?\n/)
    .map((part) => part.trim())
    .find((part) => part.length > 0);
  if (!line) return '';
  if (line.length <= maxLength) return line;
  return `${line.slice(0, maxLength - 1).trimEnd()}…`;
}

export function nonBlankString(value: unknown): string | undefined {
  if (typeof value !== 'string') return undefined;
  const trimmed = value.trim();
  return trimmed.length > 0 ? trimmed : undefined;
}

/**
 * Reads a tool call's optional display title from tool fields or arguments,
 * supporting both current arguments (name/title) and upcoming backend title fields.
 */
export function extractToolDisplayTitle(tool: ChatTool, args: Record<string, unknown> | null): string | undefined {
  const toolRecord = tool as unknown as Record<string, unknown>;
  return nonBlankString(toolRecord.title) ?? nonBlankString(args?.title) ?? nonBlankString(args?.name) ?? undefined;
}

export function formatExecutionStatus(report: Record<string, unknown>, m: PortalMessages): string {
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
        facts.push(SIGNAL_RE.test(signal) ? m.workspace_signal({ signal }) : m.workspace_signaled());
      }
      return facts.join(' ') || m.workspace_finished();
    }
    default:
      return m.workspace_outcome_unknown();
  }
}

export function parseOutputRange(value: unknown): OutputRangeModel | null {
  if (!isRecord(value)) return null;
  const data = typeof value.data === 'string' ? value.data : '';
  const offset = typeof value.offset === 'number' && Number.isFinite(value.offset) ? value.offset : undefined;
  const nextOffset =
    typeof value.next_offset === 'number' && Number.isFinite(value.next_offset) ? value.next_offset : undefined;
  return {
    data,
    offset,
    nextOffset,
    eof: value.eof === true,
    truncated: value.truncated === true,
    lost: value.lost === true,
    unavailable: value.unavailable === true,
    encoding: nonBlankString(value.encoding),
  };
}

export function parsePatchChanges(value: unknown): PatchChangeModel[] {
  if (!Array.isArray(value)) return [];
  const out: PatchChangeModel[] = [];
  for (const item of value) {
    if (!isRecord(item)) continue;
    const operation = typeof item.operation === 'string' ? item.operation : '';
    const status = typeof item.status === 'string' ? item.status : '';
    if (!operation && !status) continue;
    out.push({
      operation,
      status,
      moved: item.moved === true,
      added: typeof item.added === 'number' && Number.isFinite(item.added) ? item.added : 0,
      removed: typeof item.removed === 'number' && Number.isFinite(item.removed) ? item.removed : 0,
    });
  }
  return out;
}

export interface ParsedPatchView {
  files: string[];
  lines: PatchDiffLine[];
  added: number;
  removed: number;
}

export function parsePatchText(patchText: string): ParsedPatchView {
  const files: string[] = [];
  const seenFiles = new Set<string>();
  const lines: PatchDiffLine[] = [];
  let added = 0;
  let removed = 0;

  function recordFile(filePath: string) {
    const trimmed = filePath.trim();
    if (trimmed && !seenFiles.has(trimmed)) {
      seenFiles.add(trimmed);
      files.push(trimmed);
    }
  }

  const rawLines = patchText.replaceAll('\r\n', '\n').split('\n');
  let currentKind: 'add' | 'delete' | 'update' | null = null;
  let pendingUpdatePath: string | null = null;

  function flushPendingUpdate(moveTo?: string) {
    if (!pendingUpdatePath) return;
    lines.push({
      kind: 'file',
      text: moveTo ? `R ${pendingUpdatePath} -> ${moveTo}` : `M ${pendingUpdatePath}`,
    });
    pendingUpdatePath = null;
  }

  for (const line of rawLines) {
    if (line === '*** Begin Patch' || line === '*** End Patch') {
      flushPendingUpdate();
      currentKind = null;
      continue;
    }
    if (line.startsWith('*** Add File: ')) {
      flushPendingUpdate();
      const filePath = line.slice('*** Add File: '.length).trim();
      recordFile(filePath);
      lines.push({ kind: 'file', text: `A ${filePath}` });
      currentKind = 'add';
      continue;
    }
    if (line.startsWith('*** Delete File: ')) {
      flushPendingUpdate();
      const filePath = line.slice('*** Delete File: '.length).trim();
      recordFile(filePath);
      lines.push({ kind: 'file', text: `D ${filePath}` });
      currentKind = 'delete';
      continue;
    }
    if (line.startsWith('*** Update File: ')) {
      flushPendingUpdate();
      const filePath = line.slice('*** Update File: '.length).trim();
      recordFile(filePath);
      pendingUpdatePath = filePath;
      currentKind = 'update';
      continue;
    }
    if (line.startsWith('*** Move to: ') && currentKind === 'update') {
      const dest = line.slice('*** Move to: '.length).trim();
      recordFile(dest);
      flushPendingUpdate(dest);
      continue;
    }
    if (line === '*** End of File') {
      flushPendingUpdate();
      lines.push({ kind: 'context', text: '@@ (end of file)' });
      continue;
    }
    flushPendingUpdate();
    if (line.startsWith('@@')) {
      lines.push({ kind: 'context', text: line });
      continue;
    }
    if (line.startsWith('+')) {
      added += 1;
      lines.push({ kind: 'addition', text: `+ ${line.slice(1)}` });
      continue;
    }
    if (line.startsWith('-')) {
      removed += 1;
      lines.push({ kind: 'removal', text: `- ${line.slice(1)}` });
      continue;
    }
    if (line.startsWith(' ')) {
      lines.push({ kind: 'context', text: `  ${line.slice(1)}` });
      continue;
    }
    if (currentKind !== null && line.length > 0) {
      lines.push({ kind: 'context', text: line });
    }
  }
  flushPendingUpdate();
  return { files, lines, added, removed };
}

export function fileBaseName(filePath: string): string {
  const normalized = filePath.replaceAll('\\', '/');
  const last = normalized.split('/').pop()?.trim();
  return last || filePath;
}

export function formatPatchSummary(
  parsedPatch: ParsedPatchView | null,
  changes: readonly PatchChangeModel[],
  failed: boolean,
  m: PortalMessages,
): string {
  if (parsedPatch && parsedPatch.files.length === 1) {
    const file = fileBaseName(parsedPatch.files[0]);
    return failed ? m.chat_turn_toolApplyPatchFailedSingle({ file }) : m.chat_turn_toolApplyPatchSingle({ file });
  }
  const count = parsedPatch && parsedPatch.files.length > 0 ? parsedPatch.files.length : changes.length;
  if (count > 0) {
    return failed
      ? m.chat_turn_toolApplyPatchFailedCount({ count: String(count) })
      : m.chat_turn_toolApplyPatchCount({ count: String(count) });
  }
  return failed ? m.chat_turn_toolApplyPatchFailed() : m.chat_turn_toolApplyPatch();
}

export function isExecutionWaitTool(
  toolName: string,
  args: Record<string, unknown> | null,
  report: Record<string, unknown> | null,
): boolean {
  if (toolName !== 'await_event') return false;
  const execId = parseExecutionId(report?.execution_id) ?? parseExecutionId(args?.execution_id);
  return (
    execId !== undefined ||
    report?.phase !== undefined ||
    report?.kill_requested !== undefined ||
    typeof report?.timed_out === 'boolean'
  );
}

export function compactMetadataLine(name: string, fields: readonly [string, string | undefined][]): string {
  const parts = [name];
  for (const [key, value] of fields) {
    if (value !== undefined && value !== '') parts.push(`${key}=${value}`);
  }
  return parts.join('; ');
}

export function executionStatusTone(
  hasResult: boolean,
  cancelled: boolean,
  failed: boolean,
  report: Record<string, unknown> | null,
): ToolTone {
  if (cancelled) return 'muted';
  if (failed) return 'danger';
  if (!hasResult) return 'running';
  if (report?.timed_out === true) return 'warning';
  if (report?.phase === 'registered' || report?.phase === 'start_unconfirmed' || report?.phase === 'outcome_unknown') {
    return 'warning';
  }
  if (report?.phase === 'running') return 'running';
  return 'neutral';
}

export function formatWorkGroupHeading(
  toolCount: bigint,
  progressCount: bigint,
  reasoningCount: bigint,
  m: PortalMessages,
): { primary: string; secondary: string[] } {
  const actionTotal = toolCount + reasoningCount;
  const secondary: string[] = [];
  if (actionTotal > 0n) {
    const primary =
      actionTotal === 1n ? m.chat_work_actionSingle() : m.chat_work_actions({ count: actionTotal.toString() });
    if (progressCount > 0n) {
      secondary.push(
        progressCount === 1n ? m.chat_work_commitSingle() : m.chat_work_commits({ count: progressCount.toString() }),
      );
    }
    return { primary, secondary };
  }
  if (progressCount > 0n) {
    const primary =
      progressCount === 1n ? m.chat_work_commitSingle() : m.chat_work_commits({ count: progressCount.toString() });
    return { primary, secondary };
  }
  return { primary: m.chat_turn_work(), secondary };
}
