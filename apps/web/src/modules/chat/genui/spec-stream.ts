import {
  applySpecPatch,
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
import { createStoreAdapter, immutableSetByPath } from '@json-render/core/store-utils'
import { createStore } from 'zustand/vanilla'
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
  syncCompiledState: (state: StateModel) => void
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

// Only early 1.5 references used a dotted path. Native JSON pointers can
// contain literal dots, for example the state key `/v1.0`.
function legacyPointer(rawPath: string): string {
  return '/' + rawPath.trim().split(/[/.]/).filter(Boolean).join('/')
}

export function createSafeStateStore(initial: StateModel = {}): SafeStateStore {
  const snapshots = createStore<StateModel>(() => initial)
  const inner = createStoreAdapter({
    getSnapshot: snapshots.getState,
    setSnapshot: next => snapshots.setState(next, true),
    subscribe: snapshots.subscribe,
  })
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
    syncCompiledState(state) {
      // The compiler mutates its own tree. Copy the final result once per
      // batch so array edits run once and removed keys cannot leak into prompts.
      let next = structuredClone(state)
      for (const path of dirtyPaths) {
        next = immutableSetByPath(next, path, inner.get(path))
      }
      snapshots.setState(next, true)
    },
  }
}

function parseSafeObject(jsonText: string): Record<string, unknown> | null {
  let parsed: unknown
  try {
    parsed = JSON.parse(jsonText, (key, val) => (FORBIDDEN_SEGMENTS.has(key) ? undefined : val))
  }
  catch {
    return null
  }
  return isPlainObject(parsed) ? parsed : null
}

function parseCompletedSpecLine(line: string): SpecStreamLine | null {
  if (line.startsWith('//')) return null
  const parsed = parseCompletedObject(line)
  if (!parsed) return null
  const { op, path } = parsed
  if ((op !== 'add' && op !== 'replace' && op !== 'remove') || typeof path !== 'string' || !path.startsWith('/')) return null
  return hasForbiddenPointerSegment(path) ? null : (parsed as unknown as SpecStreamLine)
}

function parseCompletedObject(line: string): Record<string, unknown> | null {
  const direct = parseSafeObject(line)
  if (direct) return direct

  // Balance at most 1–3 missing trailing `]` / `}` on a complete line or a finished legacy document.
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
  return parseSafeObject(line.replace(/,\s*$/, '') + stack.reverse().map(open => (open === '{' ? '}' : ']')).join(''))
}

function sanitizeBindingItem(raw: unknown, allowed: ReadonlySet<string>): ActionBinding | null {
  if (!isPlainObject(raw) || typeof raw.action !== 'string' || !allowed.has(raw.action)) return null
  const params = isPlainObject(raw.params) ? { ...raw.params } : undefined
  if (raw.action === 'setState' && params && !params.statePath && typeof params.path === 'string') {
    params.statePath = legacyPointer(params.path)
  }
  return {
    action: raw.action,
    ...(params ? { params: params as ActionBinding['params'] } : {}),
    ...(typeof raw.preventDefault === 'boolean' ? { preventDefault: raw.preventDefault } : {}),
  }
}

function sanitizeElementEvents(type: string, rawOn: unknown): Record<string, ActionBinding | ActionBinding[]> | undefined {
  if (!isPlainObject(rawOn)) return undefined
  const isButton = type === 'Button'
  const allowed = isButton ? BUTTON_ACTIONS : NON_BUTTON_ACTIONS
  const cleanOn: Record<string, ActionBinding | ActionBinding[]> = {}
  for (const [eventName, rawEntry] of Object.entries(rawOn)) {
    if (isButton && eventName !== 'press' && (eventName !== 'click' || rawOn.press)) continue
    const event = isButton ? 'press' : eventName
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
      if (list.length > 0) cleanOn[event] = list
    }
    else {
      const single = sanitizeBindingItem(rawEntry, allowed)
      if (single) cleanOn[event] = single
    }
  }
  return Object.keys(cleanOn).length > 0 ? cleanOn : undefined
}

// Early 1.5 history also used path references and $state for writable fields.
function normalizeProps(type: string, raw: unknown): Record<string, unknown> {
  if (!isPlainObject(raw)) return {}
  const props = { ...raw }
  if (type === 'Tabs' && !props.items && props.options) props.items = props.options
  if (type === 'Accordion' && !props.type && props.multiple) props.type = 'multiple'
  for (const [key, value] of Object.entries(props)) {
    if (!isPlainObject(value)) continue
    const legacy = typeof value.path === 'string' && Object.keys(value).length === 1
    const path = legacy ? value.path : value.$state
    if (typeof path !== 'string') continue
    const pointer = legacy || !path.startsWith('/') ? legacyPointer(path) : path
    if (pointer === '/' || hasForbiddenPointerSegment(pointer)) {
      delete props[key]
      continue
    }
    if (key === 'value' && ['Slider', 'Input', 'Select', 'Tabs', 'Segmented'].includes(type)) {
      props[key] = { $bindState: pointer }
    } else {
      props[key] = { $state: pointer }
    }
  }
  return props
}

function normalizeAndStripCycles(rawElements: unknown, preferredRoot?: string): Spec['elements'] {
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
    // Early 1.5 also accepted a default slot for the body of layout elements.
    let children = filterKeys(rawEl.children)
    if (slots?.default && ['Card', 'Stack', 'Grid', 'Tabs'].includes(rawEl.type)) {
      if (!children.length) children = slots.default
      delete slots.default
    }
    const on = sanitizeElementEvents(rawEl.type, rawEl.on)
    const props = normalizeProps(rawEl.type, rawEl.props)
    if (rawEl.type === 'Tabs' || rawEl.type === 'Accordion' || rawEl.type === 'Segmented') {
      props.viewKey = `${rawEl.type}:${key}`
    }
    base[key] = {
      type: rawEl.type,
      props,
      children,
      ...(slots ? { slots } : {}),
      ...(on ? { on } : {}),
      ...(rawEl.visible !== undefined ? { visible: rawEl.visible as Spec['elements'][string]['visible'] } : {}),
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
    let stateChanged = didReset
    let newlyApplied = 0
    for (let i = this.processedLineCount; i < completeCount; i++) {
      const line = (lines[i] ?? '').trim()
      if (!line) continue
      const patch = parseCompletedSpecLine(line)
      if (!patch) continue
      try {
        applySpecPatch(this.workingSpec, patch)
      }
      catch {
        continue
      }
      if (typeof this.workingSpec.root !== 'string' || FORBIDDEN_SEGMENTS.has(this.workingSpec.root)) this.workingSpec.root = ''
      if (!isPlainObject(this.workingSpec.elements)) this.workingSpec.elements = {}
      if (this.workingSpec.state !== undefined && !isPlainObject(this.workingSpec.state)) this.workingSpec.state = {}

      if (patch.path === '/state' || patch.path.startsWith('/state/')) stateChanged = true
      this.appliedPatches++
      newlyApplied++
    }

    // In addition to 1.0 JSONL, 1.5 accepted a single JSON document.
    // Run both formats through the same component and event allowlists.
    if (!streaming && this.appliedPatches === 0) {
      const doc = parseCompletedObject(rawCode)
      if (doc && typeof doc.root === 'string' && isPlainObject(doc.elements)) {
        const state = isPlainObject(doc.state) ? doc.state : {}
        this.workingSpec = { root: doc.root.trim(), elements: doc.elements as Spec['elements'], state }
        stateChanged = true
        this.appliedPatches++
        newlyApplied++
      }
    }
    if (stateChanged) this.store.syncCompiledState(this.workingSpec.state ?? {})
    this.processedLineCount = completeCount
    this.processedSource = streaming ? lines.slice(0, completeCount).join('\n') : rawCode
    if (didReset || newlyApplied > 0) this.normalizedElements = normalizeAndStripCycles(this.workingSpec.elements)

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
      const absStr = new Intl.NumberFormat(locale, opts as Intl.NumberFormatOptions).format(Math.abs(num))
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
  const trimmed = rawPath.trim()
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
