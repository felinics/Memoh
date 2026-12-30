import type { ChatTool } from '@memoh/api-sdk';
import type { PortalMessages } from '#shared/i18n';
import { isRecord } from '#shared/lib/browser';

export type ToolTone = 'neutral' | 'running' | 'warning' | 'danger' | 'muted';

export interface OutputRangeModel {
  data?: string;
  offset?: number;
  nextOffset?: number;
  eof: boolean;
  hasMore?: boolean;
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

export type PatchDiffLineKind = 'file' | 'hunk' | 'context' | 'addition' | 'removal' | 'metadata' | 'failure';

export type PatchFileOperation = 'add' | 'delete' | 'update' | 'move';

export interface PatchDiffLine {
  kind: PatchDiffLineKind;
  text: string;
  fileIndex?: number;
  operation?: PatchFileOperation;
  filePath?: string;
  moveTo?: string;
  added?: number;
  removed?: number;
}

const EXECUTION_ID_RE = /^exec_[0-7][0-9abcdefghjkmnpqrstvwxyz]{25}$/;
const SIGNAL_RE = /^SIG[A-Z0-9]{1,16}$/;
const INLINE_MEDIA_TYPES = new Set(['image', 'audio', 'video', 'image_url', 'input_image', 'input_audio']);

export function asSingleLineCollapsedPreview(text: string): string {
  return text.replaceAll('\r\n', ' ').replaceAll('\n', ' ').replaceAll('\r', ' ').trim();
}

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

/** Reads both streams of a command result. */
export function parseExecutionOutput(
  report: Record<string, unknown> | null | undefined,
  requestedOffset: unknown,
): { stdout: OutputRangeModel | null; stderr: OutputRangeModel | null } {
  const nextOffset = finiteNumber(report?.next_offset);
  if (!report || nextOffset === undefined) {
    return { stdout: null, stderr: null };
  }
  // The streams share one cursor, so only the first block shows it.
  const stdout: OutputRangeModel = {
    data: typeof report.stdout === 'string' ? report.stdout : undefined,
    offset: finiteNumber(report.offset) ?? finiteNumber(requestedOffset) ?? 0,
    nextOffset,
    eof: report.eof === true,
    hasMore: report.has_more === true,
    lost: report.lost === true,
    unavailable: report.unavailable === true,
    encoding: nonBlankString(report.stdout_encoding),
  };
  const stderr: OutputRangeModel | null =
    typeof report.stderr === 'string' && report.stderr !== ''
      ? {
          data: report.stderr,
          eof: false,
          lost: false,
          unavailable: false,
          encoding: nonBlankString(report.stderr_encoding),
        }
      : null;
  return { stdout, stderr };
}

function finiteNumber(value: unknown): number | undefined {
  return typeof value === 'number' && Number.isFinite(value) ? value : undefined;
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
  let currentFileHeader: PatchDiffLine | null = null;
  let fileHunkIndex = -1;

  function flushPendingUpdate(moveTo?: string) {
    if (!pendingUpdatePath) return;
    fileHunkIndex += 1;
    const header: PatchDiffLine = {
      kind: 'file',
      text: moveTo ? `R ${pendingUpdatePath} -> ${moveTo}` : `M ${pendingUpdatePath}`,
      fileIndex: fileHunkIndex,
      operation: moveTo ? 'move' : 'update',
      filePath: pendingUpdatePath,
      moveTo,
      added: 0,
      removed: 0,
    };
    lines.push(header);
    currentFileHeader = header;
    pendingUpdatePath = null;
  }

  for (const line of rawLines) {
    if (line === '*** Begin Patch' || line === '*** End Patch') {
      flushPendingUpdate();
      currentKind = null;
      currentFileHeader = null;
      continue;
    }
    if (line.startsWith('*** Add File: ')) {
      flushPendingUpdate();
      const filePath = line.slice('*** Add File: '.length).trim();
      recordFile(filePath);
      fileHunkIndex += 1;
      const header: PatchDiffLine = {
        kind: 'file',
        text: `A ${filePath}`,
        fileIndex: fileHunkIndex,
        operation: 'add',
        filePath,
        added: 0,
        removed: 0,
      };
      lines.push(header);
      currentFileHeader = header;
      currentKind = 'add';
      continue;
    }
    if (line.startsWith('*** Delete File: ')) {
      flushPendingUpdate();
      const filePath = line.slice('*** Delete File: '.length).trim();
      recordFile(filePath);
      fileHunkIndex += 1;
      const header: PatchDiffLine = {
        kind: 'file',
        text: `D ${filePath}`,
        fileIndex: fileHunkIndex,
        operation: 'delete',
        filePath,
        added: 0,
        removed: 0,
      };
      lines.push(header);
      currentFileHeader = header;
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
      lines.push({ kind: 'hunk', text: '@@ (end of file)' });
      continue;
    }
    flushPendingUpdate();
    if (line.startsWith('@@')) {
      lines.push({ kind: 'hunk', text: line });
      continue;
    }
    if (line.startsWith('+')) {
      added += 1;
      if (currentFileHeader) currentFileHeader.added = (currentFileHeader.added ?? 0) + 1;
      lines.push({ kind: 'addition', text: `+ ${line.slice(1)}` });
      continue;
    }
    if (line.startsWith('-')) {
      removed += 1;
      if (currentFileHeader) currentFileHeader.removed = (currentFileHeader.removed ?? 0) + 1;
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
  running = false,
): string {
  if (parsedPatch && parsedPatch.files.length === 1) {
    const file = fileBaseName(parsedPatch.files[0]);
    if (failed) return m.chat_turn_toolApplyPatchFailedSingle({ file });
    if (running) return m.chat_turn_toolApplyPatchEditingSingle({ file });
    return m.chat_turn_toolApplyPatchSingle({ file });
  }
  const count = parsedPatch && parsedPatch.files.length > 0 ? parsedPatch.files.length : changes.length;
  if (count > 0) {
    if (failed) return m.chat_turn_toolApplyPatchFailedCount({ count: String(count) });
    if (running) return m.chat_turn_toolApplyPatchEditingCount({ count: String(count) });
    return m.chat_turn_toolApplyPatchCount({ count: String(count) });
  }
  if (failed) return m.chat_turn_toolApplyPatchFailed();
  if (running) return m.chat_turn_toolApplyPatchEditing();
  return m.chat_turn_toolApplyPatch();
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
  if (report?.phase === 'finished') {
    if (typeof report.exit_code === 'number' && Number.isInteger(report.exit_code) && report.exit_code !== 0) {
      return 'danger';
    }
    if (typeof report.signal === 'string' && report.signal.trim().length > 0) {
      return 'danger';
    }
  }
  if (report?.timed_out === true) return 'warning';
  if (report?.phase === 'registered' || report?.phase === 'start_unconfirmed' || report?.phase === 'outcome_unknown') {
    return 'warning';
  }
  if (report?.phase === 'running') return 'running';
  return 'neutral';
}

function isInlineMediaRecord(obj: Record<string, unknown>): boolean {
  const type = typeof obj.type === 'string' ? obj.type.toLowerCase() : '';
  const mime =
    typeof obj.mimeType === 'string'
      ? obj.mimeType.toLowerCase()
      : typeof obj.mime_type === 'string'
        ? obj.mime_type.toLowerCase()
        : '';
  const hasBinaryPayload = typeof obj.data === 'string' || typeof obj.blob === 'string';
  const imageUrl =
    typeof obj.image_url === 'string' ? obj.image_url : typeof obj.imageUrl === 'string' ? obj.imageUrl : '';
  return (
    INLINE_MEDIA_TYPES.has(type) ||
    ((mime.startsWith('image/') || mime.startsWith('audio/') || mime.startsWith('video/')) && hasBinaryPayload) ||
    imageUrl.toLowerCase().startsWith('data:')
  );
}

function binaryReferenceLabel(obj: Record<string, unknown>): string {
  const type = typeof obj.type === 'string' ? obj.type.toLowerCase() : '';
  const mime =
    typeof obj.mimeType === 'string'
      ? obj.mimeType.toLowerCase()
      : typeof obj.mime_type === 'string'
        ? obj.mime_type.toLowerCase()
        : '';
  const imageUrl =
    typeof obj.image_url === 'string' ? obj.image_url : typeof obj.imageUrl === 'string' ? obj.imageUrl : '';
  const isImage =
    type === 'image' ||
    type === 'image_url' ||
    type === 'input_image' ||
    mime.startsWith('image/') ||
    imageUrl.toLowerCase().startsWith('data:');
  const kind = isImage ? 'image' : 'media';
  const payload =
    (typeof obj.data === 'string' && obj.data) || (typeof obj.blob === 'string' && obj.blob) || imageUrl || undefined;
  return payload ? `[inline ${kind}, ${payload.length} characters]` : `[${kind}]`;
}

/**
 * Redacts inline data URIs and binary media blobs when formatting JSON details,
 * matching Kodex's expandedJsonDetail() safety rules.
 */
export function sanitizeJsonValue(value: unknown): unknown {
  if (typeof value === 'string') {
    return value.toLowerCase().startsWith('data:') ? `[inline data, ${value.length} characters]` : value;
  }
  if (Array.isArray(value)) {
    return value.map((item) => sanitizeJsonValue(item));
  }
  if (isRecord(value)) {
    if (isInlineMediaRecord(value)) return binaryReferenceLabel(value);
    const out: Record<string, unknown> = {};
    for (const [k, v] of Object.entries(value)) {
      out[k] = sanitizeJsonValue(v);
    }
    return out;
  }
  return value;
}

export function formatJsonDetail(raw: string, parsed: unknown): string {
  if (parsed == null) {
    return raw.toLowerCase().startsWith('data:') ? `[inline data, ${raw.length} characters]` : raw;
  }
  const sanitized = sanitizeJsonValue(parsed);
  if (typeof sanitized === 'string') return sanitized;
  return JSON.stringify(sanitized, null, 2) ?? raw;
}

export function formatWorkGroupHeading(
  toolCount: bigint,
  progressCount: bigint,
  reasoningCount: bigint,
  m: PortalMessages,
  eventCount: bigint = 0n,
): { primary: string; secondary: string[] } {
  const actionTotal = toolCount + reasoningCount + eventCount;
  const secondary: string[] = [];
  if (actionTotal > 0n) {
    const primary =
      actionTotal === 1n ? m.chat_work_actionSingle() : m.chat_work_actions({ count: actionTotal.toString() });
    if (progressCount > 0n) {
      secondary.push(
        progressCount === 1n ? m.chat_work_commitSingle() : m.chat_work_commits({ count: progressCount.toString() }),
      );
    }
    if (eventCount > 0n) {
      secondary.push(`${m.chat_event_workCount()} ${eventCount.toString()}`);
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
