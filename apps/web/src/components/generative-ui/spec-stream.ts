import {
  applySpecPatch,
  getByPath,
  parseSpecStreamLine,
  type Spec,
  type SpecStreamLine,
  type StateModel,
  type StateStore,
} from '@json-render/core'

export interface SpecCompileSnapshot {
  spec: Spec | null
  patchCount: number
  hasRenderableRoot: boolean
}

function createEmptySpec(): Spec {
  return { root: '', elements: {}, state: {} }
}

function inferSingleRootKey(elements: Spec['elements']): string {
  const keys = Object.keys(elements)
  if (keys.length === 0) return ''
  const referenced = new Set<string>()
  for (const el of Object.values(elements)) {
    for (const childKey of el?.children ?? []) referenced.add(childKey)
    const slots = (el as { slots?: Record<string, unknown> } | undefined)?.slots
    if (slots && typeof slots === 'object') {
      for (const slotKeys of Object.values(slots)) {
        if (Array.isArray(slotKeys)) {
          for (const childKey of slotKeys) {
            if (typeof childKey === 'string') referenced.add(childKey)
          }
        }
      }
    }
  }
  const roots = keys.filter(k => !referenced.has(k))
  return roots.length === 1 ? roots[0]! : ''
}

function syncPatchToStateStore(patch: SpecStreamLine, store: StateStore): void {
  if (patch.path === '/state') {
    if ((patch.op === 'add' || patch.op === 'replace') && patch.value && typeof patch.value === 'object' && !Array.isArray(patch.value)) {
      store.update(patch.value as Record<string, unknown>)
    }
    return
  }
  if (!patch.path.startsWith('/state/')) return
  const subPath = patch.path.slice('/state'.length)
  if (!subPath) return
  if (patch.op === 'add' || patch.op === 'replace') {
    store.set(subPath, patch.value)
  } else if (patch.op === 'remove') {
    store.set(subPath, undefined)
  }
}

function parseCompletedSpecLine(line: string): SpecStreamLine | null {
  const direct = parseSpecStreamLine(line)
  if (direct) return direct

  // Only balance 1–3 missing trailing `]` / `}` on an already newline-terminated
  // line; never guess unclosed strings, missing commas, or mid-line syntax errors.
  const stack: Array<'{' | '['> = []
  let inString = false
  let escaped = false
  for (let i = 0; i < line.length; i++) {
    const ch = line[i]
    if (inString) {
      if (escaped) escaped = false
      else if (ch === '\\') escaped = true
      else if (ch === '"') inString = false
      continue
    }
    if (ch === '"') inString = true
    else if (ch === '{' || ch === '[') stack.push(ch)
    else if (ch === '}') {
      if (stack.pop() !== '{') return null
    } else if (ch === ']') {
      if (stack.pop() !== '[') return null
    }
  }
  if (inString || stack.length === 0 || stack.length > 3) return null
  const suffix = stack.reverse().map(open => (open === '{' ? '}' : ']')).join('')
  return parseSpecStreamLine(line + suffix)
}

/**
 * Incrementally compiles a growing RFC 6902 JSONL `spec` block using
 * `@json-render/core`'s native patch parser while forwarding newly arrived
 * `/state` defaults into the controlled `StateStore` without wiping user edits.
 */
export class IncrementalSpecCompiler {
  private processedSource = ''
  private processedLineCount = 0
  private workingSpec: Spec = createEmptySpec()
  private appliedPatches = 0
  private store: StateStore

  constructor(store: StateStore) {
    this.store = store
  }

  update(rawCode: string, streaming: boolean): SpecCompileSnapshot {
    if (!rawCode.startsWith(this.processedSource)) {
      this.processedSource = ''
      this.processedLineCount = 0
      this.workingSpec = createEmptySpec()
      this.appliedPatches = 0
    }

    const lines = rawCode.split('\n')
    const completeCount = streaming ? Math.max(0, lines.length - 1) : lines.length

    for (let i = this.processedLineCount; i < completeCount; i++) {
      const line = (lines[i] ?? '').trim()
      if (!line) continue
      const patch = parseCompletedSpecLine(line)
      if (!patch) continue
      applySpecPatch(this.workingSpec, structuredClone(patch))
      syncPatchToStateStore(patch, this.store)
      this.appliedPatches++
    }

    this.processedLineCount = completeCount
    this.processedSource = streaming ? lines.slice(0, completeCount).join('\n') : rawCode

    const rootKey = this.workingSpec.root || (!streaming ? inferSingleRootKey(this.workingSpec.elements) : '')
    const hasRenderableRoot = Boolean(rootKey && this.workingSpec.elements[rootKey])
    if (!hasRenderableRoot && this.appliedPatches === 0) {
      return { spec: null, patchCount: 0, hasRenderableRoot: false }
    }

    return {
      spec: {
        root: rootKey,
        elements: { ...this.workingSpec.elements },
        ...(this.workingSpec.state ? { state: { ...this.workingSpec.state } } : {}),
      },
      patchCount: this.appliedPatches,
      hasRenderableRoot,
    }
  }
}

export interface SendPromptActionParams {
  prompt: string
  includeState?: boolean
  statePaths?: string[]
}

function formatStateValue(value: unknown): string {
  if (value === null || value === undefined) return ''
  if (typeof value === 'string') return value
  if (typeof value === 'number' || typeof value === 'boolean') return String(value)
  return JSON.stringify(value)
}

function normalizePointerPath(rawPath: string): string {
  const trimmed = rawPath.trim()
  if (!trimmed) return '/'
  return trimmed.startsWith('/') ? trimmed : `/${trimmed}`
}

function collectLeafStateEntries(
  obj: Record<string, unknown>,
  prefix = '',
  depth = 0,
): Array<{ pointer: string, label: string, formatted: string }> {
  const entries: Array<{ pointer: string, label: string, formatted: string }> = []
  for (const [key, val] of Object.entries(obj)) {
    const pointer = `${prefix}/${key}`
    const label = pointer.replace(/^\//, '').replace(/\//g, '.')
    if (val !== null && typeof val === 'object' && !Array.isArray(val) && depth < 2) {
      entries.push(...collectLeafStateEntries(val as Record<string, unknown>, pointer, depth + 1))
      continue
    }
    const formatted = formatStateValue(val)
    if (formatted) entries.push({ pointer, label, formatted })
  }
  return entries
}

export function composeActionPrompt(
  params: SendPromptActionParams,
  state: StateModel,
): string {
  const referencedPaths = new Set<string>()
  const interpolated = params.prompt.replace(/\{\{\s*([^}]+?)\s*\}\}/g, (_match, rawPath: string) => {
    const pointer = normalizePointerPath(rawPath)
    referencedPaths.add(pointer)
    return formatStateValue(getByPath(state, pointer))
  }).trim()

  const lines: string[] = []
  if (Array.isArray(params.statePaths) && params.statePaths.length > 0) {
    for (const rawPath of params.statePaths) {
      const pointer = normalizePointerPath(rawPath)
      if (referencedPaths.has(pointer)) continue
      const formatted = formatStateValue(getByPath(state, pointer))
      if (!formatted) continue
      lines.push(`- ${pointer.replace(/^\//, '').replace(/\//g, '.')}: ${formatted}`)
    }
  } else if (params.includeState) {
    for (const entry of collectLeafStateEntries(state)) {
      if (referencedPaths.has(entry.pointer)) continue
      lines.push(`- ${entry.label}: ${entry.formatted}`)
    }
  }

  if (lines.length === 0) return interpolated
  if (!interpolated) return lines.join('\n')
  return `${interpolated}\n${lines.join('\n')}`
}
