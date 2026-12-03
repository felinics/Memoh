import {
  applySpecPatch,
  createStateStore,
  defineDirective,
  getByPath,
  resolvePropValue,
  type ActionBinding,
  type DirectiveDefinition,
  type Spec,
  type SpecStreamLine,
  type StateModel,
  type StateStore,
} from '@json-render/core'
import { formatDirective, standardDirectives } from '@json-render/directives'
import { z } from 'zod'
import { generativeUiCatalog } from './catalog'

export interface SpecCompileSnapshot {
  spec: Spec | null
  patchCount: number
  hasRenderableRoot: boolean
}

export interface SafeStateStore extends StateStore {
  readonly dirtyPaths: ReadonlySet<string>
  seedFromCompiler: (pointer: string, value: unknown, op: 'add' | 'replace' | 'remove') => void
}

const FORBIDDEN_SEGMENTS = new Set(['__proto__', 'prototype', 'constructor'])
const VALID_COMPONENT_TYPES = new Set<string>(generativeUiCatalog.componentNames)
const BUTTON_ACTIONS = new Set(['sendPrompt', 'openUrl', 'copyText', 'setState'])
const SIDE_EFFECT_ACTIONS = new Set(['sendPrompt', 'openUrl', 'copyText'])
const NON_BUTTON_ACTIONS = new Set(['setState'])
const MAX_SPEC_DEPTH = 24
const CURRENCY_ALIASES: Record<string, string> = {
  RMB: 'CNY', CNH: 'CNY', '¥': 'CNY', '￥': 'CNY', 'CN¥': 'CNY', '元': 'CNY',
  '$': 'USD', 'US$': 'USD', 'HK$': 'HKD', 'NT$': 'TWD', '€': 'EUR', '£': 'GBP', '₩': 'KRW', 'JP¥': 'JPY',
}

function isPlainObject(v: unknown): v is Record<string, unknown> {
  if (!v || typeof v !== 'object' || Array.isArray(v)) return false
  const proto = Object.getPrototypeOf(v)
  return proto === Object.prototype || proto === null
}

export function hasForbiddenPointerSegment(path: string): boolean {
  return path.split('/').some(seg => FORBIDDEN_SEGMENTS.has(seg) || FORBIDDEN_SEGMENTS.has(seg.replaceAll('~1', '/').replaceAll('~0', '~')))
}

export function normalizeJsonPointer(rawPath: string): string {
  const trimmed = rawPath.trim()
  if (!trimmed || trimmed === '/') return '/'
  return trimmed.startsWith('/') ? trimmed : `/${trimmed}`
}

function conflictsWithDirtyPath(pointer: string, dirtyPaths: ReadonlySet<string>): boolean {
  if (dirtyPaths.has(pointer)) return true
  for (const dirty of dirtyPaths) {
    if (pointer === '/' || pointer.startsWith(`${dirty}/`) || dirty.startsWith(`${pointer}/`)) return true
  }
  return false
}

function seedStateEntries(obj: Record<string, unknown>, dirtyPaths: ReadonlySet<string>, out: Record<string, unknown>, prefix = ''): void {
  for (const [key, val] of Object.entries(obj)) {
    if (FORBIDDEN_SEGMENTS.has(key)) continue
    const pointer = `${prefix}/${key}`
    if (isPlainObject(val) && Object.keys(val).length > 0) seedStateEntries(val, dirtyPaths, out, pointer)
    else if (!conflictsWithDirtyPath(pointer, dirtyPaths)) out[pointer] = val
  }
}

export function createSafeStateStore(initial: StateModel = {}): SafeStateStore {
  const inner = createStateStore(initial)
  const dirtyPaths = new Set<string>()
  return {
    ...inner,
    dirtyPaths,
    get(path: string) {
      if (typeof path !== 'string' || hasForbiddenPointerSegment(path)) return undefined
      return inner.get(normalizeJsonPointer(path))
    },
    set(path: string, value: unknown) {
      if (typeof path !== 'string' || hasForbiddenPointerSegment(path)) return
      const pointer = normalizeJsonPointer(path)
      if (pointer === '/') return
      dirtyPaths.add(pointer)
      inner.set(pointer, value)
    },
    update(updates: Record<string, unknown>) {
      if (!isPlainObject(updates)) return
      const safe: Record<string, unknown> = {}
      for (const [key, val] of Object.entries(updates)) {
        if (FORBIDDEN_SEGMENTS.has(key) || hasForbiddenPointerSegment(key)) continue
        const pointer = normalizeJsonPointer(key)
        if (pointer === '/') continue
        dirtyPaths.add(pointer)
        safe[pointer] = val
      }
      if (Object.keys(safe).length > 0) inner.update(safe)
    },
    seedFromCompiler(pointer: string, value: unknown, op: 'add' | 'replace' | 'remove') {
      if (hasForbiddenPointerSegment(pointer)) return
      if (pointer === '/') {
        if ((op === 'add' || op === 'replace') && isPlainObject(value)) {
          const safe: Record<string, unknown> = {}
          seedStateEntries(value, dirtyPaths, safe)
          if (Object.keys(safe).length > 0) inner.update(safe)
        }
        return
      }
      const normalized = normalizeJsonPointer(pointer)
      if (normalized === '/' || conflictsWithDirtyPath(normalized, dirtyPaths)) return
      inner.set(normalized, op === 'remove' ? undefined : value)
    },
  }
}

function tryParseSafePatch(jsonText: string): SpecStreamLine | null {
  let parsed: unknown
  try {
    parsed = JSON.parse(jsonText, (key, val) => (FORBIDDEN_SEGMENTS.has(key) ? undefined : val))
  }
  catch {
    return null
  }
  if (!isPlainObject(parsed)) return null
  const { op, path } = parsed
  if ((op !== 'add' && op !== 'replace' && op !== 'remove') || typeof path !== 'string' || !path.startsWith('/')) return null
  return hasForbiddenPointerSegment(path) ? null : (parsed as unknown as SpecStreamLine)
}

function parseCompletedSpecLine(line: string): SpecStreamLine | null {
  if (line.startsWith('//')) return null
  const direct = tryParseSafePatch(line)
  if (direct) return direct

  // Balance at most 1–3 missing trailing `]` / `}` on a newline-terminated line.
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
    else if (ch === '}' && stack.pop() !== '{') return null
    else if (ch === ']' && stack.pop() !== '[') return null
  }
  if (inString || stack.length === 0 || stack.length > 3) return null
  return tryParseSafePatch(line + stack.reverse().map(open => (open === '{' ? '}' : ']')).join(''))
}

function sanitizeBindingItem(raw: unknown, allowed: ReadonlySet<string>): ActionBinding | null {
  if (!isPlainObject(raw) || typeof raw.action !== 'string' || !allowed.has(raw.action)) return null
  return {
    action: raw.action,
    ...(isPlainObject(raw.params) ? { params: raw.params as ActionBinding['params'] } : {}),
    ...(typeof raw.preventDefault === 'boolean' ? { preventDefault: raw.preventDefault } : {}),
  }
}

function sanitizeElementEvents(type: string, rawOn: unknown): Record<string, ActionBinding | ActionBinding[]> | undefined {
  if (!isPlainObject(rawOn)) return undefined
  const isButton = type === 'Button'
  const allowed = isButton ? BUTTON_ACTIONS : NON_BUTTON_ACTIONS
  const cleanOn: Record<string, ActionBinding | ActionBinding[]> = {}
  for (const [eventName, rawEntry] of Object.entries(rawOn)) {
    if (isButton && eventName !== 'press') continue
    if (Array.isArray(rawEntry)) {
      let seenSideEffect = false
      const list: ActionBinding[] = []
      for (const item of rawEntry) {
        const clean = sanitizeBindingItem(item, allowed)
        if (!clean) continue
        if (SIDE_EFFECT_ACTIONS.has(clean.action)) {
          if (seenSideEffect) continue
          seenSideEffect = true
        }
        list.push(clean)
      }
      if (list.length > 0) cleanOn[eventName] = list
    }
    else {
      const single = sanitizeBindingItem(rawEntry, allowed)
      if (single) cleanOn[eventName] = single
    }
  }
  return Object.keys(cleanOn).length > 0 ? cleanOn : undefined
}

function stripRedundantStatePrefix(rawPath: string, stateObj?: Record<string, unknown>): string {
  const trimmed = rawPath.trim()
  const hasTopState = Boolean(stateObj && Object.hasOwn(stateObj, 'state'))
  if (!hasTopState) {
    if (trimmed.startsWith('/state/') && trimmed.length > '/state/'.length) return trimmed.slice('/state'.length)
    if (trimmed.startsWith('state/') && trimmed.length > 'state/'.length) return `/${trimmed.slice('state/'.length)}`
    if (trimmed.startsWith('state.') && trimmed.length > 'state.'.length) return trimmed.slice('state.'.length)
    return rawPath
  }
  const innerState = stateObj?.state
  const hasNestedState = Boolean(isPlainObject(innerState) && Object.hasOwn(innerState, 'state'))
  if (!hasNestedState && trimmed.startsWith('/state/state/') && trimmed.length > '/state/state/'.length) {
    return trimmed.slice('/state'.length)
  }
  return rawPath
}

function normalizeStateRefsInValue(val: unknown, stateObj: Record<string, unknown> | undefined, skip: boolean, depth = 0): unknown {
  if (skip || depth >= MAX_SPEC_DEPTH || !val || typeof val !== 'object') return val
  if (Array.isArray(val)) return val.map(item => normalizeStateRefsInValue(item, stateObj, skip, depth + 1))
  if (!isPlainObject(val)) return val
  const hasTopState = Boolean(stateObj && Object.hasOwn(stateObj, 'state'))
  const out: Record<string, unknown> = {}
  for (const [k, v] of Object.entries(val)) {
    if (FORBIDDEN_SEGMENTS.has(k)) continue
    if ((k === '$state' || k === '$bindState' || k === 'statePath') && typeof v === 'string') {
      out[k] = stripRedundantStatePrefix(v, stateObj)
    }
    else if (k === '$template' && typeof v === 'string' && !hasTopState) {
      out[k] = v.replace(/\$\{\s*(?:\/state\/|state\/)([^}]+?)\s*\}/g, (_m, rest: string) => `\${/${rest.trim()}}`)
    }
    else {
      out[k] = normalizeStateRefsInValue(v, stateObj, skip, depth + 1)
    }
  }
  return out
}

function normalizeAndStripCycles(
  rawElements: unknown,
  preferredRoot?: string,
  stateObj?: Record<string, unknown>,
  skipStateRefNorm = true,
): Spec['elements'] {
  if (!isPlainObject(rawElements)) return {}
  const base: Spec['elements'] = {}
  const filterKeys = (arr: unknown): string[] =>
    Array.isArray(arr) ? arr.filter((c): c is string => typeof c === 'string' && !FORBIDDEN_SEGMENTS.has(c)) : []

  for (const [key, rawEl] of Object.entries(rawElements)) {
    if (FORBIDDEN_SEGMENTS.has(key) || !isPlainObject(rawEl)) continue
    if (typeof rawEl.type !== 'string' || !VALID_COMPONENT_TYPES.has(rawEl.type)) continue
    let slots: Record<string, string[]> | undefined
    if (isPlainObject(rawEl.slots)) {
      const cleanSlots: Record<string, string[]> = {}
      for (const [slotName, slotArr] of Object.entries(rawEl.slots)) {
        if (!FORBIDDEN_SEGMENTS.has(slotName) && Array.isArray(slotArr)) cleanSlots[slotName] = filterKeys(slotArr)
      }
      if (Object.keys(cleanSlots).length > 0) slots = cleanSlots
    }
    const rawOn = sanitizeElementEvents(rawEl.type, rawEl.on)
    const on = rawOn ? (normalizeStateRefsInValue(rawOn, stateObj, skipStateRefNorm) as Record<string, ActionBinding | ActionBinding[]>) : undefined
    const props = isPlainObject(rawEl.props)
      ? (normalizeStateRefsInValue(rawEl.props, stateObj, skipStateRefNorm) as Record<string, unknown>)
      : {}
    const visible = rawEl.visible !== undefined
      ? (normalizeStateRefsInValue(rawEl.visible, stateObj, skipStateRefNorm) as Spec['elements'][string]['visible'])
      : undefined
    base[key] = {
      type: rawEl.type,
      props,
      children: filterKeys(rawEl.children),
      ...(slots ? { slots } : {}),
      ...(on ? { on } : {}),
      ...(visible !== undefined ? { visible } : {}),
    }
  }
  if (preferredRoot === undefined) return base

  const result: Spec['elements'] = {}
  const visiting = new Set<string>()
  const visit = (key: string, depth: number): void => {
    const current = base[key]
    if (!current) return
    const rawSlots = (current as { slots?: Record<string, string[]> }).slots
    if (depth >= MAX_SPEC_DEPTH) {
      result[key] = { ...current, children: [], ...(rawSlots ? { slots: Object.fromEntries(Object.keys(rawSlots).map(s => [s, []])) } : {}) }
      return
    }
    visiting.add(key)
    const walkRefs = (refs: string[]) => refs.filter((childKey) => {
      if (!Object.hasOwn(base, childKey) || visiting.has(childKey)) return false
      if (!Object.hasOwn(result, childKey)) visit(childKey, depth + 1)
      return true
    })
    const safeChildren = walkRefs(current.children ?? [])
    const safeSlots = rawSlots ? Object.fromEntries(Object.entries(rawSlots).map(([s, refs]) => [s, walkRefs(refs)])) : undefined
    visiting.delete(key)
    result[key] = { ...current, children: safeChildren, ...(safeSlots ? { slots: safeSlots } : {}) }
  }
  if (preferredRoot && Object.hasOwn(base, preferredRoot)) visit(preferredRoot, 0)
  for (const key of Object.keys(base)) {
    if (!Object.hasOwn(result, key)) visit(key, 0)
  }
  return result
}

function inferSingleRootKey(elements: Spec['elements']): string {
  const keys = Object.keys(elements)
  if (keys.length === 0) return ''
  const referenced = new Set<string>()
  for (const el of Object.values(elements)) {
    for (const childKey of el.children ?? []) referenced.add(childKey)
    const slots = (el as { slots?: Record<string, string[]> }).slots
    if (slots) for (const slotKeys of Object.values(slots)) for (const childKey of slotKeys) referenced.add(childKey)
  }
  const roots = keys.filter(k => !referenced.has(k))
  return roots.length === 1 ? roots[0]! : ''
}

export class IncrementalSpecCompiler {
  private processedSource = ''
  private processedLineCount = 0
  private workingSpec: Spec = { root: '', elements: {}, state: {} }
  private normalizedElements: Spec['elements'] = {}
  private appliedPatches = 0
  private lastSnapshot: SpecCompileSnapshot | null = null
  private lastResolvedRoot = ''
  private store: SafeStateStore

  constructor(store: SafeStateStore) {
    this.store = store
  }

  update(rawCode: string, streaming: boolean): SpecCompileSnapshot {
    let didReset = false
    if (!rawCode.startsWith(this.processedSource)) {
      didReset = true
      this.processedSource = ''
      this.processedLineCount = 0
      this.workingSpec = { root: '', elements: {}, state: {} }
      this.normalizedElements = {}
      this.appliedPatches = 0
      this.lastSnapshot = null
      this.lastResolvedRoot = ''
    }

    const lines = rawCode.split('\n')
    const completeCount = streaming ? Math.max(0, lines.length - 1) : lines.length
    let newlyApplied = 0
    for (let i = this.processedLineCount; i < completeCount; i++) {
      const line = (lines[i] ?? '').trim()
      if (!line) continue
      const patch = parseCompletedSpecLine(line)
      if (!patch) continue
      try {
        applySpecPatch(this.workingSpec, structuredClone(patch))
      }
      catch {
        continue
      }
      if (typeof this.workingSpec.root !== 'string' || FORBIDDEN_SEGMENTS.has(this.workingSpec.root)) this.workingSpec.root = ''
      if (!isPlainObject(this.workingSpec.elements)) this.workingSpec.elements = {}
      if (this.workingSpec.state !== undefined && !isPlainObject(this.workingSpec.state)) this.workingSpec.state = {}

      if (patch.path === '/state') this.store.seedFromCompiler('/', patch.value, patch.op as 'add' | 'replace' | 'remove')
      else if (patch.path.startsWith('/state/')) this.store.seedFromCompiler(patch.path.slice('/state'.length), patch.value, patch.op as 'add' | 'replace' | 'remove')
      this.appliedPatches++
      newlyApplied++
    }

    this.processedLineCount = completeCount
    this.processedSource = streaming ? lines.slice(0, completeCount).join('\n') : rawCode
    if (didReset || newlyApplied > 0) {
      const stateObj = isPlainObject(this.workingSpec.state) ? this.workingSpec.state : undefined
      this.normalizedElements = normalizeAndStripCycles(this.workingSpec.elements, undefined, stateObj, false)
    }

    const rootKey = this.workingSpec.root || (!streaming ? inferSingleRootKey(this.normalizedElements) : '')
    const hasRenderableRoot = Boolean(rootKey && Object.hasOwn(this.normalizedElements, rootKey))
    if (!didReset && newlyApplied === 0 && this.lastSnapshot !== null && rootKey === this.lastResolvedRoot) return this.lastSnapshot
    this.lastResolvedRoot = rootKey

    if (!hasRenderableRoot && this.appliedPatches === 0) {
      this.lastSnapshot = { spec: null, patchCount: 0, hasRenderableRoot: false }
      return this.lastSnapshot
    }
    this.lastSnapshot = {
      spec: {
        root: rootKey,
        elements: normalizeAndStripCycles(this.normalizedElements, rootKey),
        ...(isPlainObject(this.workingSpec.state) ? { state: { ...this.workingSpec.state } } : {}),
      },
      patchCount: this.appliedPatches,
      hasRenderableRoot,
    }
    return this.lastSnapshot
  }
}

function normalizeSafeLocale(raw: unknown): string | undefined {
  if (typeof raw !== 'string') return undefined
  const tag = raw.trim().replaceAll('_', '-')
  if (!tag) return undefined
  try {
    return Intl.getCanonicalLocales(tag)[0]
  }
  catch {
    return undefined
  }
}

const safeFormatDirective = defineDirective({
  name: '$format',
  description: formatDirective.description,
  schema: z.object({
    $format: z.enum(['date', 'currency', 'number', 'percent']),
    value: z.unknown(),
    locale: z.unknown().optional(),
    currency: z.unknown().optional(),
    notation: z.string().optional(),
    style: z.string().optional(),
    options: z.record(z.string(), z.unknown()).optional(),
    now: z.number().optional(),
  }),
  resolve(raw, ctx) {
    const value = resolvePropValue(raw.value, ctx)
    const locale = normalizeSafeLocale(raw.locale !== undefined ? resolvePropValue(raw.locale, ctx) : undefined)
    const rawCurr = raw.currency !== undefined ? resolvePropValue(raw.currency, ctx) : undefined
    const currTrim = typeof rawCurr === 'string' ? rawCurr.trim() : ''
    const currUpper = currTrim.toUpperCase()
    const iso = (Object.hasOwn(CURRENCY_ALIASES, currTrim) ? CURRENCY_ALIASES[currTrim] : undefined)
      ?? (Object.hasOwn(CURRENCY_ALIASES, currUpper) ? CURRENCY_ALIASES[currUpper] : undefined)
      ?? (/^[A-Z]{3}$/.test(currUpper) ? currUpper : (currTrim ? undefined : 'USD'))

    const opts = isPlainObject(raw.options) ? { ...raw.options } : {}
    if (typeof opts.minimumFractionDigits === 'number') opts.minimumFractionDigits = Math.max(0, Math.min(20, Math.trunc(opts.minimumFractionDigits)))
    if (typeof opts.maximumFractionDigits === 'number') {
      const clampedMax = Math.max(0, Math.min(20, Math.trunc(opts.maximumFractionDigits)))
      opts.maximumFractionDigits = typeof opts.minimumFractionDigits === 'number' ? Math.max(opts.minimumFractionDigits, clampedMax) : clampedMax
    }

    if (raw.$format === 'date') {
      if (value == null || value === '') return ''
      const d = value instanceof Date ? value : (typeof value === 'string' || typeof value === 'number') ? new Date(value) : new Date(Number.NaN)
      if (Number.isNaN(d.getTime())) return String(value)
      try {
        return formatDirective.resolve({ ...raw, value: d, locale, currency: undefined, options: opts }, ctx)
      }
      catch {
        return d.toISOString()
      }
    }

    const num = typeof value === 'number' ? value : Number(value)
    if (!Number.isFinite(num)) return value == null ? (raw.$format === 'percent' ? '0%' : '0') : String(value)
    try {
      if (raw.$format === 'currency' && !iso) throw new RangeError('non-ISO currency symbol')
      return formatDirective.resolve({ ...raw, value: num, locale, currency: iso, options: opts }, ctx)
    }
    catch {
      const fallbackOpts: Intl.NumberFormatOptions = {
        ...(typeof opts.minimumFractionDigits === 'number' && Number.isFinite(opts.minimumFractionDigits)
          ? { minimumFractionDigits: opts.minimumFractionDigits }
          : {}),
        ...(typeof opts.maximumFractionDigits === 'number' && Number.isFinite(opts.maximumFractionDigits)
          ? { maximumFractionDigits: opts.maximumFractionDigits }
          : {}),
      }
      const absStr = new Intl.NumberFormat(locale, fallbackOpts).format(Math.abs(num))
      return raw.$format === 'currency' ? `${num < 0 && !Object.is(num, -0) ? '-' : ''}${currTrim || '$'}${absStr}` : String(num)
    }
  },
})

function toComparableNumber(v: unknown): number | null {
  if (typeof v === 'number') return Number.isFinite(v) ? v : null
  if (typeof v === 'string' && v.trim() !== '') {
    const parsed = Number(v)
    return Number.isFinite(parsed) ? parsed : null
  }
  return null
}

const cmpDirective = defineDirective({
  name: '$cmp',
  description: 'Compares two resolved expressions (`a` and `b`) and returns `$then`/`$else` (or a boolean when omitted).',
  schema: z.object({
    $cmp: z.enum(['lt', 'lte', 'gt', 'gte', 'eq', 'neq']),
    a: z.unknown(),
    b: z.unknown(),
    $then: z.unknown().optional(),
    $else: z.unknown().optional(),
  }),
  resolve(raw, ctx) {
    const lhs = resolvePropValue(raw.a, ctx)
    const rhs = resolvePropValue(raw.b, ctx)
    const numA = toComparableNumber(lhs)
    const numB = toComparableNumber(rhs)
    const bothNum = numA !== null && numB !== null
    let matched = false
    switch (raw.$cmp) {
      case 'lt': matched = bothNum && numA < numB; break
      case 'lte': matched = bothNum && numA <= numB; break
      case 'gt': matched = bothNum && numA > numB; break
      case 'gte': matched = bothNum && numA >= numB; break
      case 'eq': matched = bothNum ? numA === numB : Object.is(lhs, rhs); break
      case 'neq': matched = bothNum ? numA !== numB : !Object.is(lhs, rhs); break
    }
    const hasBranch = raw.$then !== undefined || raw.$else !== undefined
    return hasBranch ? resolvePropValue(matched ? raw.$then : raw.$else, ctx) : matched
  },
})

export const generativeUiDirectives: DirectiveDefinition[] = [
  ...standardDirectives.map(
    d => (d.name === '$format' ? (safeFormatDirective as unknown as DirectiveDefinition) : (d as unknown as DirectiveDefinition)),
  ),
  cmpDirective as unknown as DirectiveDefinition,
]

export interface SendPromptActionParams {
  prompt: string
  includeState?: boolean
  statePaths?: string[]
}

function formatStateValue(v: unknown): string {
  if (v == null) return ''
  if (typeof v === 'string' || typeof v === 'boolean') return String(v)
  return typeof v === 'number' ? (Number.isFinite(v) ? String(v) : '') : JSON.stringify(v)
}

function resolvePromptStatePointer(rawPath: string, state: Record<string, unknown>): string | null {
  const rawTrimmed = rawPath.trim()
  if (!rawTrimmed) return null
  if (rawTrimmed.startsWith('/')) {
    if (hasForbiddenPointerSegment(rawTrimmed) || normalizeJsonPointer(rawTrimmed) === '/') return null
    const topSeg = rawTrimmed.slice(1).split('/')[0] ?? ''
    if (topSeg && Object.hasOwn(state, topSeg)) return normalizeJsonPointer(rawTrimmed)
  }
  else if (!FORBIDDEN_SEGMENTS.has(rawTrimmed) && Object.hasOwn(state, rawTrimmed)) {
    return `/${rawTrimmed}`
  }
  const trimmed = stripRedundantStatePrefix(rawTrimmed, state).trim()
  if (!trimmed) return null
  if (trimmed.startsWith('/')) return hasForbiddenPointerSegment(trimmed) || normalizeJsonPointer(trimmed) === '/' ? null : normalizeJsonPointer(trimmed)
  if (!FORBIDDEN_SEGMENTS.has(trimmed) && Object.hasOwn(state, trimmed)) return `/${trimmed}`
  const dotted = `/${trimmed.replaceAll('.', '/')}`
  return hasForbiddenPointerSegment(dotted) || dotted === '/' ? null : dotted
}

function collectLeafStateEntries(obj: Record<string, unknown>, prefix = '', depth = 0): Array<{ pointer: string, label: string, formatted: string }> {
  const entries: Array<{ pointer: string, label: string, formatted: string }> = []
  for (const [key, val] of Object.entries(obj)) {
    if (FORBIDDEN_SEGMENTS.has(key)) continue
    const pointer = `${prefix}/${key}`
    if (isPlainObject(val) && depth < 2) entries.push(...collectLeafStateEntries(val, pointer, depth + 1))
    else {
      const formatted = formatStateValue(val)
      if (formatted) entries.push({ pointer, label: pointer.slice(1).replaceAll('/', '.'), formatted })
    }
  }
  return entries
}

export function composeActionPrompt(params: SendPromptActionParams, state: StateModel): string {
  if (!params || typeof params.prompt !== 'string') return ''
  const safeState = isPlainObject(state) ? state : {}
  const referencedPaths = new Set<string>()
  const replaceToken = (_match: string, rawPath: string): string => {
    const pointer = resolvePromptStatePointer(rawPath, safeState)
    if (!pointer) return ''
    referencedPaths.add(pointer)
    return formatStateValue(getByPath(safeState, pointer))
  }
  const interpolated = params.prompt.replace(/\{\{\s*([^}]+?)\s*\}\}/g, replaceToken).replace(/\$\{\s*([^}]+?)\s*\}/g, replaceToken).trim()
  const lines: string[] = []
  if (Array.isArray(params.statePaths) && params.statePaths.length > 0) {
    for (const rawPath of params.statePaths) {
      if (typeof rawPath !== 'string') continue
      const pointer = resolvePromptStatePointer(rawPath, safeState)
      if (!pointer || referencedPaths.has(pointer)) continue
      const formatted = formatStateValue(getByPath(safeState, pointer))
      if (formatted) lines.push(`- ${pointer.slice(1).replaceAll('/', '.')}: ${formatted}`)
    }
  }
  else if (params.includeState) {
    for (const entry of collectLeafStateEntries(safeState)) {
      if (!referencedPaths.has(entry.pointer)) lines.push(`- ${entry.label}: ${entry.formatted}`)
    }
  }
  if (lines.length === 0) return interpolated
  return interpolated ? `${interpolated}\n${lines.join('\n')}` : lines.join('\n')
}
