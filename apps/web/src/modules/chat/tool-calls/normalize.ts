import type { ToolCallBlock } from '@memohai/core/chat-engine'

export type ToolDetailSkeleton = 'code-diff' | 'list' | 'inspector' | 'media'

export type CanonicalToolKind =
  | 'edit'
  | 'write'
  | 'apply_patch'
  | 'exec'
  | 'output'
  | 'memory'
  | 'contacts'
  | 'schedule'
  | 'web-search'
  | 'spawn'
  | 'browser'
  | 'computer'
  | 'remote-session'
  | 'web-fetch'
  | 'send'
  | 'generic'
  | 'image'

export interface ErrorCorrelation {
  code?: string
  requestId?: string
  traceId?: string
}

export interface DiffCounts {
  added: number
  removed: number
}

export interface ApplyPatchFileDiff {
  path: string
  changeType: 'added' | 'modified' | 'deleted'
  diff: string
  counts?: DiffCounts
}

export interface ToolCodeDiffDetail {
  skeleton: 'code-diff'
  toolKind: 'edit' | 'write' | 'apply_patch' | 'exec' | 'output'
  path?: string
  command?: string
  language?: string
  diff?: string
  content?: string
  stdout?: string
  stderr?: string
  exitCode?: number | null
  leftRunning?: boolean
  runningInBackground?: boolean
  processId?: string
  truncated?: boolean
  contentBytes?: number
  summary?: string
  addedFiles?: string[]
  modifiedFiles?: string[]
  deletedFiles?: string[]
  expandedFiles?: ApplyPatchFileDiff[]
  diffCounts?: DiffCounts
}

export interface ToolListEntry {
  id: string
  title: string
  subtitle?: string
  url?: string
  badge?: string
  status?: 'completed' | 'failed' | 'running' | 'queued'
  sessionId?: string
  agentId?: string
  taskId?: string
  preview?: string
  error?: string
}

export interface ToolListDetail {
  skeleton: 'list'
  toolKind: 'memory' | 'contacts' | 'schedule' | 'web-search' | 'spawn'
  entries: ToolListEntry[]
  emptyText?: string
}

export interface ToolInspectorKv {
  key: string
  value: string
}

export interface ToolInspectorDetail {
  skeleton: 'inspector'
  toolKind: CanonicalToolKind
  isError: boolean
  title?: string
  excerpt?: string
  provider?: string
  format?: string
  status?: string
  refCount?: number
  kv: ToolInspectorKv[]
  preview?: string
  subItems?: string[]
  errorText?: string
  errorCorrelation?: ErrorCorrelation
}

export interface ToolMediaItem {
  kind: 'image' | 'video' | 'audio'
  src?: string
  mimeType?: string
  path?: string
  prompt?: string
}

export interface ToolMediaDetail {
  skeleton: 'media'
  toolKind: 'image'
  prompt?: string
  path?: string
  items: ToolMediaItem[]
}

export type NormalizedToolDetail =
  | ToolCodeDiffDetail
  | ToolListDetail
  | ToolInspectorDetail
  | ToolMediaDetail

function asRecord(value: unknown): Record<string, unknown> | null {
  if (!value || typeof value !== 'object' || Array.isArray(value)) return null
  return value as Record<string, unknown>
}

function asString(value: unknown): string | undefined {
  if (typeof value === 'string') return value
  if (typeof value === 'number' || typeof value === 'boolean') return String(value)
  return undefined
}

function safeJsonPretty(value: unknown): string | undefined {
  if (!value || typeof value !== 'object') return undefined
  if (!Array.isArray(value) && Object.keys(value as Record<string, unknown>).length === 0) {
    return undefined
  }
  try {
    return JSON.stringify(value, null, 2)
  } catch {
    return undefined
  }
}

function asTextLines(value: unknown): string | undefined {
  if (typeof value === 'string') return value || undefined
  if (Array.isArray(value)) {
    const joined = value.map((item) => asString(item) ?? '').filter(Boolean).join('\n')
    return joined || undefined
  }
  return undefined
}

function extractSendBody(inputRec: Record<string, unknown> | null): string | undefined {
  if (!inputRec) return undefined
  const direct = asString(inputRec.text)?.trim()
  if (direct) return direct
  const msg = asRecord(inputRec.message)
  if (msg) {
    const msgText = asString(msg.text)?.trim()
    if (msgText) return msgText
    if (Array.isArray(msg.parts)) {
      const joined = msg.parts
        .map((part) => asString(asRecord(part)?.text)?.trim() ?? '')
        .filter(Boolean)
        .join('\n')
      if (joined) return joined
    }
  }
  return asString(inputRec.message)?.trim() || undefined
}

function extractSubItems(
  inputRec: Record<string, unknown> | null,
  resultRec: Record<string, unknown> | null,
): string[] | undefined {
  const out: string[] = []
  if (Array.isArray(resultRec?.targets)) {
    for (const item of resultRec.targets) {
      if (typeof item === 'string' && item.trim()) {
        out.push(item.trim())
        continue
      }
      const rec = asRecord(item)
      if (!rec) continue
      const title = asString(rec.title)?.trim()
      const url = asString(rec.url)?.trim()
      if (title && url) out.push(`${title} — ${url}`)
      else if (title || url) out.push((title || url)!)
    }
  }
  if (out.length > 0) return out

  if (Array.isArray(inputRec?.attachments)) {
    for (const item of inputRec.attachments) {
      if (typeof item === 'string' && item.trim()) {
        out.push(item.trim())
        continue
      }
      const rec = asRecord(item)
      if (!rec) continue
      const label = asString(rec.path)?.trim() || asString(rec.url)?.trim() || asString(rec.name)?.trim()
      if (label) out.push(label)
    }
  }
  return out.length > 0 ? out : undefined
}

function asNumber(value: unknown): number | undefined {
  if (typeof value === 'number' && Number.isFinite(value)) return value
  if (typeof value === 'string' && value.trim() !== '') {
    const parsed = Number(value)
    if (Number.isFinite(parsed)) return parsed
  }
  return undefined
}

function unwrapResult(raw: unknown): {
  record: Record<string, unknown> | null
  text: string
  images: { data: string; mimeType: string }[]
} {
  if (typeof raw === 'string') {
    const trimmed = raw.trim()
    if (trimmed.startsWith('{') || trimmed.startsWith('[')) {
      try {
        const parsed = JSON.parse(trimmed) as unknown
        const rec = asRecord(parsed)
        if (rec) return { record: rec, text: raw, images: [] }
      } catch {
        // Keep plain string.
      }
    }
    return { record: null, text: raw, images: [] }
  }

  const root = asRecord(raw)
  if (!root) return { record: null, text: '', images: [] }

  const structured = asRecord(root.structuredContent)
  const contentBlocks = Array.isArray(root.content) ? root.content : []
  const textParts: string[] = []
  const images: { data: string; mimeType: string }[] = []

  for (const part of contentBlocks) {
    const rec = asRecord(part)
    if (!rec) continue
    if (rec.type === 'text' && typeof rec.text === 'string') {
      textParts.push(rec.text)
    } else if (rec.type === 'image' && typeof rec.data === 'string') {
      images.push({
        data: rec.data,
        mimeType: asString(rec.mimeType) || 'image/png',
      })
    }
  }

  const joinedText = textParts.join('\n')
  if (structured) {
    return { record: structured, text: joinedText, images }
  }

  if (joinedText && (joinedText.trim().startsWith('{') || joinedText.trim().startsWith('['))) {
    try {
      const parsed = JSON.parse(joinedText) as unknown
      const rec = asRecord(parsed)
      if (rec) return { record: rec, text: joinedText, images }
    } catch {
      // Keep root record.
    }
  }

  return { record: root, text: joinedText, images }
}

function extractErrorCorrelation(block: ToolCallBlock, resultRec: Record<string, unknown> | null): ErrorCorrelation | undefined {
  const b = block as unknown as Record<string, unknown>
  const code = asString(resultRec?.code) ?? asString(resultRec?.error_code) ?? asString(b.error_code)
  const requestId = asString(resultRec?.request_id) ?? asString(resultRec?.requestId) ?? asString(b.request_id)
  const traceId = asString(resultRec?.trace_id) ?? asString(resultRec?.traceId) ?? asString(b.trace_id)
  if (!code && !requestId && !traceId) return undefined
  return { code, requestId, traceId }
}

function isBlockError(block: ToolCallBlock, resultRec: Record<string, unknown> | null): boolean {
  const b = block as unknown as Record<string, unknown>
  if (b.isError === true || b.is_error === true || b.status === 'error' || b.status === 'failed') {
    return true
  }
  if (resultRec?.isError === true || resultRec?.is_error === true) return true
  if (typeof resultRec?.error === 'string' && resultRec.error.trim().length > 0 && !resultRec?.stdout) {
    return true
  }
  return false
}

export function classifyToolKind(toolName: string): CanonicalToolKind {
  const name = (typeof toolName === 'string' ? toolName : '').trim().toLowerCase()
  if (name === 'edit' || name === 'edit_file' || name.endsWith('_edit')) return 'edit'
  if (name === 'write' || name === 'write_file' || name === 'create_file') return 'write'
  if (name === 'apply_patch' || name === 'patch') return 'apply_patch'
  if (name === 'exec' || name === 'bash' || name === 'shell' || name === 'run_command' || name === 'terminal') return 'exec'
  if (name === 'read' || name === 'read_file' || name === 'list' || name === 'list_dir' || name === 'ls' || name === 'glob' || name === 'grep' || name === 'output') return 'output'
  if (name === 'search_memory') return 'memory'
  if (name.includes('contact')) return 'contacts'
  if (name === 'list_schedule' || name === 'list_schedules') return 'schedule'
  if (name === 'web_search' || name === 'web-search' || name === 'search_web') return 'web-search'
  if (name === 'spawn' || name === 'spawn_agent' || name === 'send_message' || name === 'list_agents' || name === 'subagent') return 'spawn'
  if (name.startsWith('browser') || name.includes('playwright')) return 'browser'
  if (name.startsWith('computer') || name.includes('screenshot') || name.includes('desktop')) return 'computer'
  if (name.includes('remote_session') || name.includes('remote-session')) return 'remote-session'
  if (name === 'web_fetch' || name === 'web-fetch' || name === 'fetch_url') return 'web-fetch'
  if (name === 'send' || name === 'reply_message') return 'send'
  if (name === 'generate_image' || (name.includes('image') && !name.includes('video') && !name.includes('audio'))) return 'image'
  return 'generic'
}

function buildSynthesizedUnifiedDiff(oldText: string, newText: string): string {
  const oldLines = oldText.split('\n').map((l) => `-${l}`)
  const newLines = newText.split('\n').map((l) => `+${l}`)
  return [...oldLines, ...newLines].join('\n')
}

export function countUnifiedDiffLines(diff: string | undefined): DiffCounts | undefined {
  if (!diff) return undefined
  let added = 0
  let removed = 0
  for (const line of diff.split('\n')) {
    if (line.startsWith('+++') || line.startsWith('---')) continue
    if (line.startsWith('+')) added += 1
    else if (line.startsWith('-')) removed += 1
  }
  return { added, removed }
}

function asStringArray(value: unknown): string[] {
  if (!Array.isArray(value)) return []
  return value.map((item) => asString(item)?.trim() ?? '').filter(Boolean)
}

function parseApplyPatchFiles(
  resultRec: Record<string, unknown> | null,
  inputRec: Record<string, unknown> | null,
): {
  addedFiles: string[]
  modifiedFiles: string[]
  deletedFiles: string[]
  expandedFiles: ApplyPatchFileDiff[]
} {
  const addedFiles = asStringArray(resultRec?.added)
  const modifiedFiles = asStringArray(resultRec?.modified)
  const deletedFiles = asStringArray(resultRec?.deleted)
  const expandedFiles: ApplyPatchFileDiff[] = []

  const rawFiles = Array.isArray(resultRec?.files)
    ? resultRec.files
    : Array.isArray(resultRec?.changes)
      ? resultRec.changes
      : Array.isArray(inputRec?.changes)
        ? inputRec.changes
        : []

  for (const entry of rawFiles) {
    const rec = asRecord(entry)
    if (!rec) continue
    const path = asString(rec.path) ?? asString(rec.file) ?? ''
    if (!path) continue
    const kindObj = asRecord(rec.kind)
    const rawType = (asString(kindObj?.type) ?? asString(rec.kind) ?? asString(rec.type) ?? asString(rec.operation) ?? asString(rec.action) ?? 'modified').toLowerCase()
    const changeType: ApplyPatchFileDiff['changeType'] =
      rawType.includes('add') || rawType.includes('create')
        ? 'added'
        : rawType.includes('del') || rawType.includes('remove')
          ? 'deleted'
          : 'modified'
    const diff = asString(rec.diff) ?? asString(rec.patch) ?? ''
    expandedFiles.push({
      path,
      changeType,
      diff,
      counts: countUnifiedDiffLines(diff),
    })
  }

  // Fallback: parse `*** Add/Update/Delete File:` sections from raw patch string.
  if (expandedFiles.length === 0 && typeof inputRec?.patch === 'string') {
    const patch = inputRec.patch
    const regex = /\*\*\*\s+(Add|Update|Delete)\s+File:\s+([^\n]+)/g
    const matches = [...patch.matchAll(regex)]
    for (let i = 0; i < matches.length; i += 1) {
      const match = matches[i]!
      const start = match.index ?? 0
      const end = i + 1 < matches.length ? (matches[i + 1]!.index ?? patch.length) : patch.length
      const verb = match[1]!.toLowerCase()
      const path = match[2]!.trim()
      const section = patch.slice(start, end).trim()
      const changeType: ApplyPatchFileDiff['changeType'] =
        verb === 'add' ? 'added' : verb === 'delete' ? 'deleted' : 'modified'
      expandedFiles.push({
        path,
        changeType,
        diff: section,
        counts: countUnifiedDiffLines(section),
      })
    }
  }

  return { addedFiles, modifiedFiles, deletedFiles, expandedFiles }
}

function stitchBackgroundExecOutput(
  resultRec: Record<string, unknown> | null,
  resultText: string,
  block: ToolCallBlock,
): string {
  const baseStdout = asString(resultRec?.stdout) ?? asString(resultRec?.output) ?? resultText
  const progress = typeof (block as unknown as Record<string, unknown>).progress === 'string'
    ? ((block as unknown as Record<string, unknown>).progress as string)
    : ''
  const tail = block.backgroundTask?.outputTail ?? ''
  const chunk = block.backgroundTask?.chunk ?? ''
  const parts: string[] = []
  if (baseStdout) parts.push(baseStdout)
  if (progress && !(parts[parts.length - 1] ?? '').endsWith(progress)) parts.push(progress)
  if (tail && !(parts[parts.length - 1] ?? '').endsWith(tail)) parts.push(tail)
  if (chunk && !(parts[parts.length - 1] ?? '').endsWith(chunk)) parts.push(chunk)
  return parts.join('')
}

function toKvPairs(record: Record<string, unknown> | null, preferredKeys?: readonly string[]): ToolInspectorKv[] {
  if (!record) return []
  const keys = preferredKeys
    ? preferredKeys.filter((k) => record[k] !== undefined && record[k] !== null && record[k] !== '')
    : Object.keys(record).slice(0, 12)
  const kv: ToolInspectorKv[] = []
  for (const key of keys) {
    const raw = record[key]
    if (raw === undefined || raw === null) continue
    const value = typeof raw === 'string'
      ? raw
      : typeof raw === 'number' || typeof raw === 'boolean'
        ? String(raw)
        : JSON.stringify(raw)
    kv.push({ key, value })
  }
  return kv
}

function buildErrorInspector(
  toolKind: CanonicalToolKind,
  block: ToolCallBlock,
  inputRec: Record<string, unknown> | null,
  resultRec: Record<string, unknown> | null,
  resultText: string,
): ToolInspectorDetail {
  const errorText = asString(resultRec?.error)
    ?? asString(resultRec?.message)
    ?? asString((block as unknown as Record<string, unknown>).error)
    ?? resultText
    ?? 'Tool execution failed.'

  return {
    skeleton: 'inspector',
    toolKind,
    isError: true,
    status: asString(resultRec?.status) ?? 'error',
    kv: toKvPairs(inputRec),
    preview: asString(resultRec?.stderr) ?? asString(resultRec?.output),
    errorText,
    errorCorrelation: extractErrorCorrelation(block, resultRec),
  }
}

export function normalizeToolDetail(block: ToolCallBlock): NormalizedToolDetail {
  const toolKind = classifyToolKind(block.toolName)
  const inputRec = asRecord(block.input)
  const { record: resultRec, text: resultText, images } = unwrapResult(block.result)

  if (isBlockError(block, resultRec)) {
    return buildErrorInspector(toolKind, block, inputRec, resultRec, resultText)
  }

  // Skeleton A: code-diff (edit, write, apply_patch, exec, output)
  if (toolKind === 'edit') {
    const rawBlockDiff = asString((block as unknown as Record<string, unknown>).diff)
    const oldText = asString(inputRec?.old_text) ?? asString(inputRec?.old_string) ?? ''
    const newText = asString(inputRec?.new_text) ?? asString(inputRec?.new_string) ?? ''
    const diff = rawBlockDiff || (oldText || newText ? buildSynthesizedUnifiedDiff(oldText, newText) : undefined)
    return {
      skeleton: 'code-diff',
      toolKind: 'edit',
      path: asString(inputRec?.path) ?? asString(inputRec?.file_path),
      diff,
      summary: asString(resultRec?.summary) ?? resultText,
      diffCounts: countUnifiedDiffLines(diff),
    }
  }

  if (toolKind === 'write') {
    const rawBlockDiff = asString((block as unknown as Record<string, unknown>).diff)
    const content = asString(inputRec?.content) ?? ''
    return {
      skeleton: 'code-diff',
      toolKind: 'write',
      path: asString(inputRec?.path) ?? asString(inputRec?.file_path),
      diff: rawBlockDiff,
      content,
      truncated: inputRec?.content_truncated === true,
      contentBytes: asNumber(inputRec?.content_bytes),
      summary: asString(resultRec?.summary) ?? resultText,
      diffCounts: countUnifiedDiffLines(rawBlockDiff),
    }
  }

  if (toolKind === 'apply_patch') {
    const parsed = parseApplyPatchFiles(resultRec, inputRec)
    const multiFile = parsed.expandedFiles.length > 1
    const changesDiff = parsed.expandedFiles.map((f) => f.diff).filter(Boolean).join('\n') || undefined
    const rawBlockDiff = asString((block as unknown as Record<string, unknown>).diff)
      ?? asString(inputRec?.patch)
      ?? changesDiff
    return {
      skeleton: 'code-diff',
      toolKind: 'apply_patch',
      diff: rawBlockDiff,
      summary: asString(resultRec?.summary) ?? resultText,
      addedFiles: parsed.addedFiles,
      modifiedFiles: parsed.modifiedFiles,
      deletedFiles: parsed.deletedFiles,
      expandedFiles: multiFile ? parsed.expandedFiles : undefined,
      diffCounts: countUnifiedDiffLines(rawBlockDiff),
    }
  }

  if (toolKind === 'exec') {
    const status = asString(resultRec?.status) ?? block.backgroundTask?.status
    const leftRunning = status === 'running_in_background' || resultRec?.left_running === true
    const runningInBackground =
      leftRunning
      || resultRec?.running_in_background === true
      || Boolean(block.backgroundTask)
    const exitCode = asNumber(resultRec?.exit_code) ?? asNumber(resultRec?.exitCode) ?? block.backgroundTask?.exitCode ?? null
    const stdout = stitchBackgroundExecOutput(resultRec, resultText, block)
    return {
      skeleton: 'code-diff',
      toolKind: 'exec',
      command: asString(inputRec?.command) ?? block.backgroundTask?.command,
      stdout,
      stderr: asString(resultRec?.stderr),
      exitCode,
      runningInBackground,
      leftRunning: leftRunning && exitCode === null,
      processId: asString(resultRec?.process_id) ?? asString(resultRec?.processId) ?? block.backgroundTask?.taskId,
      summary: asString(resultRec?.summary),
    }
  }

  if (toolKind === 'output') {
    const path = asString(inputRec?.path) ?? asString(inputRec?.file_path)
    if (images.length > 0) {
      return {
        skeleton: 'media',
        toolKind: 'image',
        path,
        items: images.map((img) => ({
          kind: 'image',
          src: `data:${img.mimeType};base64,${img.data}`,
          mimeType: img.mimeType,
          path,
        })),
      }
    }
    const content = asString(resultRec?.content)
      ?? asString(resultRec?.output)
      ?? (resultText || safeJsonPretty(resultRec) || '')
    return {
      skeleton: 'code-diff',
      toolKind: 'output',
      path,
      content,
      truncated: resultRec?.content_truncated === true || resultRec?.truncated === true,
      contentBytes: asNumber(resultRec?.content_bytes),
    }
  }

  // Skeleton B: list (memory, contacts, schedule, web-search, spawn)
  if (toolKind === 'memory') {
    const rawResults = Array.isArray(resultRec?.results) ? resultRec.results : []
    if (rawResults.length === 0 && resultText) {
      return {
        skeleton: 'inspector',
        toolKind: 'memory',
        isError: false,
        kv: toKvPairs(inputRec),
        preview: resultText,
      }
    }
    const entries: ToolListEntry[] = rawResults.map((item, idx) => {
      const rec = asRecord(item)
      const score = asNumber(rec?.score)
      return {
        id: asString(rec?.id) ?? `mem-${idx}`,
        title: asString(rec?.memory) ?? asString(rec?.text) ?? '',
        badge: score !== undefined ? score.toFixed(2) : undefined,
      }
    })
    return { skeleton: 'list', toolKind: 'memory', entries }
  }

  if (toolKind === 'contacts') {
    const rawContacts = Array.isArray(resultRec?.contacts) ? resultRec.contacts : []
    if (rawContacts.length === 0 && resultText) {
      return {
        skeleton: 'inspector',
        toolKind: 'contacts',
        isError: false,
        kv: toKvPairs(inputRec),
        preview: resultText,
      }
    }
    const entries: ToolListEntry[] = rawContacts.map((item, idx) => {
      const rec = asRecord(item)
      return {
        id: asString(rec?.route_id) ?? `contact-${idx}`,
        title: asString(rec?.display_name) ?? asString(rec?.username) ?? asString(rec?.target) ?? '',
        subtitle: asString(rec?.target) ?? asString(rec?.username),
        badge: asString(rec?.platform),
      }
    })
    return { skeleton: 'list', toolKind: 'contacts', entries }
  }

  if (toolKind === 'schedule') {
    const rawItems = Array.isArray(resultRec?.items) ? resultRec.items : []
    if (rawItems.length === 0 && resultText) {
      return {
        skeleton: 'inspector',
        toolKind: 'schedule',
        isError: false,
        kv: toKvPairs(inputRec),
        preview: resultText,
      }
    }
    const entries: ToolListEntry[] = rawItems.map((item, idx) => {
      const rec = asRecord(item)
      return {
        id: asString(rec?.id) ?? `sched-${idx}`,
        title: asString(rec?.name) ?? asString(rec?.id) ?? '',
        subtitle: asString(rec?.prompt) ?? asString(rec?.command) ?? asString(rec?.description),
        badge: asString(rec?.pattern),
      }
    })
    return { skeleton: 'list', toolKind: 'schedule', entries }
  }

  if (toolKind === 'web-search') {
    const rawResults = Array.isArray(resultRec?.results) ? resultRec.results : []
    if (rawResults.length === 0) {
      // Degrade to Inspector skeleton when no structured results exist.
      return {
        skeleton: 'inspector',
        toolKind: 'web-search',
        isError: false,
        kv: toKvPairs(inputRec),
        preview: resultText || asString(resultRec?.text),
      }
    }
    const entries: ToolListEntry[] = rawResults.map((item, idx) => {
      const rec = asRecord(item)
      return {
        id: asString(rec?.url) ?? `sr-${idx}`,
        title: asString(rec?.title) ?? asString(rec?.url) ?? '',
        url: asString(rec?.url),
        subtitle: asString(rec?.description) ?? asString(rec?.snippet),
      }
    })
    return { skeleton: 'list', toolKind: 'web-search', entries }
  }

  if (toolKind === 'spawn') {
    const rawAgents = Array.isArray(resultRec?.agents) ? resultRec.agents : null
    if (rawAgents) {
      const entries: ToolListEntry[] = rawAgents.map((item, idx) => {
        const rec = asRecord(item)
        const statusRaw = (asString(rec?.status) ?? '').toLowerCase()
        const status: ToolListEntry['status'] =
          statusRaw === 'completed' || statusRaw === 'failed' || statusRaw === 'running' || statusRaw === 'queued'
            ? statusRaw
            : undefined
        return {
          id: asString(rec?.agent_id) ?? asString(rec?.session_id) ?? `agent-${idx}`,
          title: asString(rec?.name) ?? asString(rec?.agent_id) ?? '',
          subtitle: asString(rec?.text) ?? asString(rec?.description),
          status,
          agentId: asString(rec?.agent_id),
          sessionId: asString(rec?.session_id),
          taskId: asString(rec?.task_id),
          error: asString(rec?.error),
        }
      })
      return { skeleton: 'list', toolKind: 'spawn', entries }
    }

    const statusRaw = (asString(resultRec?.status) ?? '').toLowerCase()
    const status: ToolListEntry['status'] =
      statusRaw === 'completed' || statusRaw === 'failed' || statusRaw === 'running' || statusRaw === 'queued'
        ? statusRaw
        : undefined
    const singleEntry: ToolListEntry = {
      id: asString(resultRec?.task_id) ?? asString(resultRec?.session_id) ?? asString(resultRec?.agent_id) ?? 'spawn-0',
      title: asString(resultRec?.agent_id) ?? asString(inputRec?.agent_id) ?? block.toolName,
      status,
      agentId: asString(resultRec?.agent_id) ?? asString(inputRec?.agent_id),
      sessionId: asString(resultRec?.session_id),
      taskId: asString(resultRec?.task_id),
      preview: asString(resultRec?.text) ?? resultText,
      error: asString(resultRec?.error),
    }
    return { skeleton: 'list', toolKind: 'spawn', entries: [singleEntry] }
  }

  // Skeleton D: media (image, plus video/audio reserved)
  if (toolKind === 'image') {
    const path = asString(resultRec?.path)
    const prompt = asString(inputRec?.prompt)
    const mediaItems: ToolMediaItem[] = images.map((img) => ({
      kind: 'image',
      src: `data:${img.mimeType};base64,${img.data}`,
      mimeType: img.mimeType,
      path,
      prompt,
    }))
    if (mediaItems.length === 0 && path) {
      mediaItems.push({ kind: 'image', path, prompt })
    }
    return {
      skeleton: 'media',
      toolKind: 'image',
      prompt,
      path,
      items: mediaItems,
    }
  }

  // Skeleton C: inspector (browser, computer, remote-session, web-fetch, send, generic)
  const preferredKeysByKind: Partial<Record<CanonicalToolKind, readonly string[]>> = {
    browser: ['action', 'observe', 'url', 'ref', 'selector', 'key', 'text'],
    computer: ['action', 'observe', 'x', 'y', 'key', 'text', 'ref'],
    'remote-session': ['session_id', 'cdp_url', 'status'],
    'web-fetch': ['url', 'format', 'provider'],
    send: ['platform', 'target', 'reply_to'],
  }

  const normalizedName = (typeof block.toolName === 'string' ? block.toolName : '').trim().toLowerCase()
  const preferredKeysByToolName: Partial<Record<string, readonly string[]>> = {
    use_skill: ['skillName', 'skill_name', 'reason'],
    create_memory: ['memory', 'topic', 'layer', 'subject'],
    update_memory: ['id', 'memory'],
    delete_memory: ['id'],
    get_schedule: ['id'],
    create_schedule: ['name', 'pattern', 'command', 'description', 'notify_policy', 'enabled'],
    update_schedule: ['id', 'name', 'pattern', 'command', 'enabled', 'update_execution', 'notify_policy'],
    delete_schedule: ['id'],
    generate_video: ['prompt', 'duration_seconds', 'resolution', 'aspect_ratio', 'size'],
    transcribe_audio: ['path', 'url', 'language', 'prompt'],
  }
  const preferredKeys = preferredKeysByToolName[normalizedName] ?? preferredKeysByKind[toolKind]

  const kv = toKvPairs(inputRec, preferredKeys)
  if (toolKind === 'remote-session') {
    const resSessionId = asString(resultRec?.session_id) ?? asString(resultRec?.id)
    const resCdpUrl = asString(resultRec?.cdp_url) ?? asString(resultRec?.connect_over_cdp)
    if (resSessionId && !kv.some((item) => item.key === 'session_id')) {
      kv.push({ key: 'session_id', value: resSessionId })
    }
    if (resCdpUrl && !kv.some((item) => item.key === 'cdp_url')) {
      kv.push({ key: 'cdp_url', value: resCdpUrl })
    }
  }
  if ((toolKind === 'browser' || toolKind === 'computer') && asString(resultRec?.path)) {
    kv.push({ key: 'screenshot', value: asString(resultRec?.path)! })
  }

  const subItems = extractSubItems(inputRec, resultRec)
  const sendBody = toolKind === 'send' ? extractSendBody(inputRec) : undefined
  const textPreview =
    sendBody
    ?? asTextLines(resultRec?.snapshot)
    ?? asString(resultRec?.text)
    ?? asString(resultRec?.textContent)
    ?? asString(resultRec?.message)
    ?? asString(resultRec?.html)
    ?? asString(resultRec?.content)
    ?? (toolKind !== 'browser' && toolKind !== 'computer' ? asString(resultRec?.path) : undefined)
    ?? (resultText || undefined)
    ?? (toolKind === 'generic' ? safeJsonPretty(resultRec) : undefined)

  return {
    skeleton: 'inspector',
    toolKind,
    isError: false,
    title: asString(resultRec?.title),
    excerpt: asString(resultRec?.excerpt),
    provider: asString(resultRec?.providerName) ?? asString(resultRec?.provider),
    format: asString(resultRec?.format),
    status: asString(resultRec?.status),
    refCount: asNumber(resultRec?.ref_count),
    kv,
    preview: textPreview,
    subItems,
  }
}
