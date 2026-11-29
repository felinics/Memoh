import {
  applySpecPatch,
  createStateStore,
  defineDirective,
  getByPath,
  parseSpecStreamLine,
  resolvePropValue,
  type ActionBinding,
  type DirectiveDefinition,
  type Spec,
  type SpecStreamLine,
  type StateModel,
  type StateStore,
} from '@json-render/core'
import { standardDirectives } from '@json-render/directives'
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

const FORBIDDEN_POINTER_SEGMENTS = new Set(['__proto__', 'prototype', 'constructor'])
const VALID_COMPONENT_TYPES = new Set<string>(generativeUiCatalog.componentNames)
const BUTTON_ALLOWED_ACTIONS = new Set(['sendPrompt', 'openUrl', 'copyText', 'setState'])
const EXTERNAL_SIDE_EFFECT_ACTIONS = new Set(['sendPrompt', 'openUrl', 'copyText'])
const NON_BUTTON_ALLOWED_ACTIONS = new Set(['setState'])
const MAX_SPEC_DEPTH = 24
const MAX_OBJECT_DEPTH = 16

const CURRENCY_ALIASES: Record<string, string> = {
  RMB: 'CNY',
  CNH: 'CNY',
  '¥': 'CNY',
  '￥': 'CNY',
  'CN¥': 'CNY',
  '元': 'CNY',
  '$': 'USD',
  'US$': 'USD',
  'HK$': 'HKD',
  'NT$': 'TWD',
  '€': 'EUR',
  '£': 'GBP',
  '₩': 'KRW',
  'JP¥': 'JPY',
}

function isPlainObject(value: unknown): value is Record<string, unknown> {
  if (!value || typeof value !== 'object' || Array.isArray(value)) return false
  const proto = Object.getPrototypeOf(value)
  return proto === Object.prototype || proto === null
}

function decodeJsonPointerSegment(segment: string): string {
  return segment.replaceAll('~1', '/').replaceAll('~0', '~')
}

export function hasForbiddenPointerSegment(path: string): boolean {
  return path.split('/').some((seg) => {
    if (FORBIDDEN_POINTER_SEGMENTS.has(seg)) return true
    const decoded = decodeJsonPointerSegment(seg)
    return FORBIDDEN_POINTER_SEGMENTS.has(decoded)
  })
}

export function normalizeJsonPointer(rawPath: string): string {
  const trimmed = rawPath.trim()
  if (!trimmed || trimmed === '/') return '/'
  return trimmed.startsWith('/') ? trimmed : `/${trimmed}`
}

export function sanitizePlainObject(input: Record<string, unknown>, depth = 0): Record<string, unknown> {
  if (depth > MAX_OBJECT_DEPTH) return {}
  const out: Record<string, unknown> = {}
  for (const key of Object.keys(input)) {
    if (FORBIDDEN_POINTER_SEGMENTS.has(key) || !Object.hasOwn(input, key)) continue
    out[key] = sanitizeUnknownValue(input[key], depth + 1)
  }
  return out
}

function sanitizeUnknownValue(value: unknown, depth = 0): unknown {
  if (value === null || value === undefined) return value
  if (typeof value !== 'object') return value
  if (depth > MAX_OBJECT_DEPTH) return Array.isArray(value) ? [] : {}
  if (Array.isArray(value)) {
    return value.map(item => sanitizeUnknownValue(item, depth + 1))
  }
  if (isPlainObject(value)) {
    return sanitizePlainObject(value, depth)
  }
  return value
}

function createEmptySpec(): Spec {
  return { root: '', elements: {}, state: {} }
}

function conflictsWithDirtyPath(pointer: string, dirtyPaths: ReadonlySet<string>): boolean {
  if (dirtyPaths.has(pointer)) return true
  for (const dirty of dirtyPaths) {
    if (pointer === '/' || pointer.startsWith(`${dirty}/`) || dirty.startsWith(`${pointer}/`)) {
      return true
    }
  }
  return false
}

function collectSeedLeafPointers(
  obj: Record<string, unknown>,
  prefix = '',
  depth = 0,
): Array<{ pointer: string, value: unknown }> {
  const entries: Array<{ pointer: string, value: unknown }> = []
  for (const key of Object.keys(obj)) {
    if (FORBIDDEN_POINTER_SEGMENTS.has(key) || !Object.hasOwn(obj, key)) continue
    const pointer = `${prefix}/${key}`
    const val = obj[key]
    if (isPlainObject(val) && Object.keys(val).length > 0 && depth < 6) {
      entries.push(...collectSeedLeafPointers(val, pointer, depth + 1))
    }
    else {
      entries.push({ pointer, value: sanitizeUnknownValue(val) })
    }
  }
  return entries
}

export function createSafeStateStore(initial: StateModel = {}): SafeStateStore {
  const safeInitial = isPlainObject(initial) ? sanitizePlainObject(initial) : {}
  const inner = createStateStore(safeInitial)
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
      inner.set(pointer, sanitizeUnknownValue(value))
    },
    update(updates: Record<string, unknown>) {
      if (!isPlainObject(updates)) return
      const safeUpdates: Record<string, unknown> = {}
      for (const key of Object.keys(updates)) {
        if (FORBIDDEN_POINTER_SEGMENTS.has(key) || !Object.hasOwn(updates, key)) continue
        if (hasForbiddenPointerSegment(key)) continue
        const pointer = normalizeJsonPointer(key)
        if (pointer === '/') continue
        dirtyPaths.add(pointer)
        safeUpdates[pointer] = sanitizeUnknownValue(updates[key])
      }
      if (Object.keys(safeUpdates).length > 0) {
        inner.update(safeUpdates)
      }
    },
    seedFromCompiler(pointer: string, value: unknown, op: 'add' | 'replace' | 'remove') {
      if (typeof pointer !== 'string' || hasForbiddenPointerSegment(pointer)) return
      if (pointer === '/') {
        if ((op === 'add' || op === 'replace') && isPlainObject(value)) {
          const safeUpdates: Record<string, unknown> = {}
          for (const entry of collectSeedLeafPointers(value)) {
            if (conflictsWithDirtyPath(entry.pointer, dirtyPaths)) continue
            safeUpdates[entry.pointer] = entry.value
          }
          if (Object.keys(safeUpdates).length > 0) {
            inner.update(safeUpdates)
          }
        }
        return
      }
      const normalized = normalizeJsonPointer(pointer)
      if (normalized === '/' || conflictsWithDirtyPath(normalized, dirtyPaths)) return
      if (op === 'remove') {
        inner.set(normalized, undefined)
      }
      else {
        inner.set(normalized, sanitizeUnknownValue(value))
      }
    },
  }
}

function syncPatchToStateStore(patch: SpecStreamLine, store: StateStore | SafeStateStore): void {
  const isSafe = 'seedFromCompiler' in store && typeof store.seedFromCompiler === 'function'
  if (patch.path === '/state') {
    if ((patch.op === 'add' || patch.op === 'replace') && isPlainObject(patch.value)) {
      if (isSafe) {
        store.seedFromCompiler('/', patch.value, patch.op)
      }
      else {
        store.update(sanitizePlainObject(patch.value))
      }
    }
    return
  }
  if (!patch.path.startsWith('/state/')) return
  const subPath = patch.path.slice('/state'.length)
  if (!subPath || hasForbiddenPointerSegment(subPath)) return
  if (patch.op === 'add' || patch.op === 'replace' || patch.op === 'remove') {
    if (isSafe) {
      store.seedFromCompiler(subPath, patch.value, patch.op)
    }
    else if (patch.op === 'remove') {
      store.set(subPath, undefined)
    }
    else {
      store.set(subPath, sanitizeUnknownValue(patch.value))
    }
  }
}

function sanitizeActionBindingItem(
  rawBinding: unknown,
  allowedActions: ReadonlySet<string>,
): ActionBinding | null {
  if (!isPlainObject(rawBinding)) return null
  const action = rawBinding.action
  if (typeof action !== 'string' || !allowedActions.has(action)) return null
  const out: ActionBinding = { action }
  if (isPlainObject(rawBinding.params)) {
    out.params = sanitizePlainObject(rawBinding.params) as ActionBinding['params']
  }
  if (typeof rawBinding.preventDefault === 'boolean') {
    out.preventDefault = rawBinding.preventDefault
  }
  // Never copy `confirm`, `onSuccess`, or `onError`: side effects must stay
  // single-step user clicks and must never open unstyled confirmation overlays.
  return out
}

function sanitizeElementEvents(
  componentType: string,
  rawOn: unknown,
): Record<string, ActionBinding | ActionBinding[]> | undefined {
  if (!isPlainObject(rawOn)) return undefined
  const isButton = componentType === 'Button'
  const allowedActions = isButton ? BUTTON_ALLOWED_ACTIONS : NON_BUTTON_ALLOWED_ACTIONS
  const cleanOn: Record<string, ActionBinding | ActionBinding[]> = {}

  for (const eventName of Object.keys(rawOn)) {
    if (FORBIDDEN_POINTER_SEGMENTS.has(eventName) || !Object.hasOwn(rawOn, eventName)) continue
    if (isButton && eventName !== 'press') continue
    const rawEntry = rawOn[eventName]
    if (Array.isArray(rawEntry)) {
      let seenSideEffect = false
      const sanitizedList: ActionBinding[] = []
      for (const item of rawEntry) {
        const cleanItem = sanitizeActionBindingItem(item, allowedActions)
        if (!cleanItem) continue
        if (EXTERNAL_SIDE_EFFECT_ACTIONS.has(cleanItem.action)) {
          if (seenSideEffect) continue
          seenSideEffect = true
        }
        sanitizedList.push(cleanItem)
      }
      if (sanitizedList.length > 0) {
        cleanOn[eventName] = sanitizedList
      }
    }
    else {
      const single = sanitizeActionBindingItem(rawEntry, allowedActions)
      if (single) {
        cleanOn[eventName] = single
      }
    }
  }

  return Object.keys(cleanOn).length > 0 ? cleanOn : undefined
}

function sanitizeElementsMap(rawElements: unknown): Spec['elements'] {
  if (!isPlainObject(rawElements)) return {}
  const sanitized: Spec['elements'] = {}

  for (const key of Object.keys(rawElements)) {
    if (FORBIDDEN_POINTER_SEGMENTS.has(key) || !Object.hasOwn(rawElements, key)) continue
    const rawEl = rawElements[key]
    if (!isPlainObject(rawEl)) continue
    const type = rawEl.type
    if (typeof type !== 'string' || FORBIDDEN_POINTER_SEGMENTS.has(type) || !VALID_COMPONENT_TYPES.has(type)) {
      continue
    }

    const props = isPlainObject(rawEl.props) ? sanitizePlainObject(rawEl.props) : {}
    const children = Array.isArray(rawEl.children)
      ? rawEl.children.filter((c): c is string => typeof c === 'string' && !FORBIDDEN_POINTER_SEGMENTS.has(c))
      : []

    let slots: Record<string, string[]> | undefined
    if (isPlainObject(rawEl.slots)) {
      const cleanSlots: Record<string, string[]> = {}
      for (const slotName of Object.keys(rawEl.slots)) {
        if (FORBIDDEN_POINTER_SEGMENTS.has(slotName) || !Object.hasOwn(rawEl.slots, slotName)) continue
        const rawSlotKeys = rawEl.slots[slotName]
        if (Array.isArray(rawSlotKeys)) {
          cleanSlots[slotName] = rawSlotKeys.filter(
            (c): c is string => typeof c === 'string' && !FORBIDDEN_POINTER_SEGMENTS.has(c),
          )
        }
      }
      if (Object.keys(cleanSlots).length > 0) {
        slots = cleanSlots
      }
    }

    const cleanOn = sanitizeElementEvents(type, rawEl.on)
    const cleanEl: Spec['elements'][string] & Record<string, unknown> = {
      type,
      props,
      children,
      ...(slots ? { slots } : {}),
      ...(cleanOn ? { on: cleanOn } : {}),
    }

    if (rawEl.visible !== undefined) {
      cleanEl.visible = sanitizeUnknownValue(rawEl.visible) as Spec['elements'][string]['visible']
    }
    if (isPlainObject(rawEl.repeat)) {
      cleanEl.repeat = sanitizePlainObject(rawEl.repeat) as unknown as Spec['elements'][string]['repeat']
    }
    // `rawEl.watch` is intentionally dropped so state changes never auto-trigger actions.

    sanitized[key] = cleanEl
  }

  return sanitized
}

function stripCyclesAndClampDepth(elements: Spec['elements'], preferredRoot: string): Spec['elements'] {
  const result: Spec['elements'] = {}
  const visiting = new Set<string>()

  const visit = (key: string, depth: number): void => {
    if (!Object.hasOwn(elements, key)) return
    const current = elements[key]!
    if (depth >= MAX_SPEC_DEPTH) {
      const rawSlots = (current as { slots?: Record<string, string[]> }).slots
      result[key] = {
        ...current,
        children: [],
        ...(rawSlots ? { slots: Object.fromEntries(Object.keys(rawSlots).map(s => [s, []])) } : {}),
      }
      return
    }

    visiting.add(key)

    const safeChildren: string[] = []
    for (const childKey of current.children ?? []) {
      if (!Object.hasOwn(elements, childKey) || visiting.has(childKey)) continue
      safeChildren.push(childKey)
      if (!Object.hasOwn(result, childKey)) {
        visit(childKey, depth + 1)
      }
    }

    let safeSlots: Record<string, string[]> | undefined
    const rawSlots = (current as { slots?: Record<string, string[]> }).slots
    if (rawSlots && isPlainObject(rawSlots)) {
      safeSlots = {}
      for (const slotName of Object.keys(rawSlots)) {
        const slotChildren: string[] = []
        for (const childKey of rawSlots[slotName] ?? []) {
          if (!Object.hasOwn(elements, childKey) || visiting.has(childKey)) continue
          slotChildren.push(childKey)
          if (!Object.hasOwn(result, childKey)) {
            visit(childKey, depth + 1)
          }
        }
        safeSlots[slotName] = slotChildren
      }
    }

    visiting.delete(key)

    result[key] = {
      ...current,
      children: safeChildren,
      ...(safeSlots ? { slots: safeSlots } : {}),
    }
  }

  if (preferredRoot && Object.hasOwn(elements, preferredRoot)) {
    visit(preferredRoot, 0)
  }
  for (const key of Object.keys(elements)) {
    if (!Object.hasOwn(result, key)) {
      visit(key, 0)
    }
  }

  return result
}

function inferSingleRootKey(elements: Spec['elements']): string {
  const keys = Object.keys(elements)
  if (keys.length === 0) return ''
  const referenced = new Set<string>()
  const hasSelfCycle = new Set<string>()

  for (const key of keys) {
    const el = elements[key]
    for (const childKey of el?.children ?? []) {
      referenced.add(childKey)
      if (childKey === key) hasSelfCycle.add(key)
    }
    const slots = (el as { slots?: Record<string, unknown> } | undefined)?.slots
    if (slots && isPlainObject(slots)) {
      for (const slotKeys of Object.values(slots)) {
        if (Array.isArray(slotKeys)) {
          for (const childKey of slotKeys) {
            if (typeof childKey === 'string') {
              referenced.add(childKey)
              if (childKey === key) hasSelfCycle.add(key)
            }
          }
        }
      }
    }
  }

  const roots = keys.filter(k => !referenced.has(k) && !hasSelfCycle.has(k))
  return roots.length === 1 ? roots[0]! : ''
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
    }
    else if (ch === ']') {
      if (stack.pop() !== '[') return null
    }
  }
  if (inString || stack.length === 0 || stack.length > 3) return null
  const suffix = stack.reverse().map(open => (open === '{' ? '}' : ']')).join('')
  return parseSpecStreamLine(line + suffix)
}

function isAllowedSpecPatch(patch: unknown): patch is SpecStreamLine {
  if (!isPlainObject(patch)) return false
  const op = patch.op
  if (op !== 'add' && op !== 'replace' && op !== 'remove') return false
  const path = patch.path
  if (typeof path !== 'string' || !path.startsWith('/')) return false
  if (hasForbiddenPointerSegment(path)) return false
  return true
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
  private sanitizedElements: Spec['elements'] = {}
  private appliedPatches = 0
  private lastSnapshot: SpecCompileSnapshot | null = null
  private lastResolvedRoot = ''
  private store: StateStore | SafeStateStore

  constructor(store: StateStore | SafeStateStore) {
    this.store = store
  }

  update(rawCode: string, streaming: boolean): SpecCompileSnapshot {
    let didReset = false
    if (!rawCode.startsWith(this.processedSource)) {
      didReset = true
      this.processedSource = ''
      this.processedLineCount = 0
      this.workingSpec = createEmptySpec()
      this.sanitizedElements = {}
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
      const parsed = parseCompletedSpecLine(line)
      if (!isAllowedSpecPatch(parsed)) continue
      const safePatch = {
        ...parsed,
        ...('value' in parsed ? { value: sanitizeUnknownValue(parsed.value) } : {}),
      } as SpecStreamLine
      try {
        applySpecPatch(this.workingSpec, structuredClone(safePatch))
      }
      catch {
        continue
      }
      if (typeof this.workingSpec.root !== 'string' || FORBIDDEN_POINTER_SEGMENTS.has(this.workingSpec.root)) {
        this.workingSpec.root = ''
      }
      if (!isPlainObject(this.workingSpec.elements)) {
        this.workingSpec.elements = {}
      }
      if (this.workingSpec.state !== undefined && !isPlainObject(this.workingSpec.state)) {
        this.workingSpec.state = {}
      }
      syncPatchToStateStore(safePatch, this.store)
      this.appliedPatches++
      newlyApplied++
    }

    this.processedLineCount = completeCount
    this.processedSource = streaming ? lines.slice(0, completeCount).join('\n') : rawCode

    if (didReset || newlyApplied > 0) {
      this.sanitizedElements = sanitizeElementsMap(this.workingSpec.elements)
    }

    const explicitRoot = typeof this.workingSpec.root === 'string' && !FORBIDDEN_POINTER_SEGMENTS.has(this.workingSpec.root)
      ? this.workingSpec.root
      : ''
    const rootKey = explicitRoot || (!streaming ? inferSingleRootKey(this.sanitizedElements) : '')
    const hasRenderableRoot = Boolean(rootKey && Object.hasOwn(this.sanitizedElements, rootKey))

    if (!didReset && newlyApplied === 0 && this.lastSnapshot !== null && rootKey === this.lastResolvedRoot) {
      return this.lastSnapshot
    }

    this.lastResolvedRoot = rootKey

    if (!hasRenderableRoot && this.appliedPatches === 0) {
      const emptySnap: SpecCompileSnapshot = { spec: null, patchCount: 0, hasRenderableRoot: false }
      this.lastSnapshot = emptySnap
      return emptySnap
    }

    const dagElements = stripCyclesAndClampDepth(this.sanitizedElements, rootKey)
    const safeState = isPlainObject(this.workingSpec.state)
      ? sanitizePlainObject(this.workingSpec.state)
      : undefined

    const snapshot: SpecCompileSnapshot = {
      spec: {
        root: rootKey,
        elements: dagElements,
        ...(safeState ? { state: safeState } : {}),
      },
      patchCount: this.appliedPatches,
      hasRenderableRoot,
    }
    this.lastSnapshot = snapshot
    return snapshot
  }
}

function normalizeSafeLocale(rawLocale?: string): string | undefined {
  if (typeof rawLocale !== 'string') return undefined
  const normalized = rawLocale.trim().replaceAll('_', '-')
  if (!normalized) return undefined
  try {
    const canonical = Intl.getCanonicalLocales(normalized)
    return canonical[0]
  }
  catch {
    return undefined
  }
}

function normalizeIsoCurrency(rawCurrency?: string): { iso: string | null, displayPrefix: string } {
  if (typeof rawCurrency !== 'string') return { iso: 'USD', displayPrefix: '$' }
  const trimmed = rawCurrency.trim()
  if (!trimmed) return { iso: 'USD', displayPrefix: '$' }
  const upper = trimmed.toUpperCase()
  const mapped = Object.hasOwn(CURRENCY_ALIASES, trimmed)
    ? CURRENCY_ALIASES[trimmed]!
    : Object.hasOwn(CURRENCY_ALIASES, upper)
      ? CURRENCY_ALIASES[upper]!
      : null
  if (mapped) return { iso: mapped, displayPrefix: trimmed }
  if (/^[A-Z]{3}$/.test(upper)) return { iso: upper, displayPrefix: `${upper} ` }
  return { iso: null, displayPrefix: trimmed }
}

function sanitizeIntlOptions(rawOptions?: Record<string, unknown>): Record<string, unknown> {
  if (!isPlainObject(rawOptions)) return {}
  const clean = sanitizePlainObject(rawOptions)
  const minFrac = typeof clean.minimumFractionDigits === 'number' && Number.isFinite(clean.minimumFractionDigits)
    ? Math.max(0, Math.min(20, Math.trunc(clean.minimumFractionDigits)))
    : undefined
  const maxFrac = typeof clean.maximumFractionDigits === 'number' && Number.isFinite(clean.maximumFractionDigits)
    ? Math.max(0, Math.min(20, Math.trunc(clean.maximumFractionDigits)))
    : undefined
  if (minFrac !== undefined) clean.minimumFractionDigits = minFrac
  else delete clean.minimumFractionDigits
  if (maxFrac !== undefined) {
    clean.maximumFractionDigits = minFrac !== undefined ? Math.max(minFrac, maxFrac) : maxFrac
  }
  else {
    delete clean.maximumFractionDigits
  }
  return clean
}

const safeFormatDirective = defineDirective({
  name: '$format',
  description: 'Locale-aware value formatting (date, currency, number, percent) with safe fallbacks.',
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
    const resolvedLocale = raw.locale !== undefined ? resolvePropValue(raw.locale, ctx) : undefined
    const resolvedCurrency = raw.currency !== undefined ? resolvePropValue(raw.currency, ctx) : undefined
    const locale = normalizeSafeLocale(typeof resolvedLocale === 'string' ? resolvedLocale : undefined)
    const currencyArg = typeof resolvedCurrency === 'string' ? resolvedCurrency : undefined
    const extra = sanitizeIntlOptions(raw.options)

    try {
      switch (raw.$format) {
        case 'date': {
          if (value === null || value === undefined || value === '') return ''
          const date = value instanceof Date
            ? value
            : (typeof value === 'string' || typeof value === 'number')
                ? new Date(value)
                : new Date(Number.NaN)
          if (Number.isNaN(date.getTime())) {
            return String(value)
          }
          if (raw.style === 'relative') {
            const now = typeof raw.now === 'number' && Number.isFinite(raw.now) ? raw.now : Date.now()
            const diff = now - date.getTime()
            if (diff === 0) return 'just now'
            const absDiff = Math.abs(diff)
            const suffix = diff > 0 ? 'ago' : 'from now'
            const seconds = Math.floor(absDiff / 1e3)
            const minutes = Math.floor(seconds / 60)
            const hours = Math.floor(minutes / 60)
            const days = Math.floor(hours / 24)
            if (days > 0) return `${days}d ${suffix}`
            if (hours > 0) return `${hours}h ${suffix}`
            if (minutes > 0) return `${minutes}m ${suffix}`
            return `${seconds}s ${suffix}`
          }
          return new Intl.DateTimeFormat(locale, extra as Intl.DateTimeFormatOptions).format(date)
        }
        case 'currency': {
          const num = typeof value === 'number' ? value : Number(value)
          if (!Number.isFinite(num)) return value == null ? '0' : String(value)
          const { iso, displayPrefix } = normalizeIsoCurrency(currencyArg)
          if (iso) {
            try {
              return new Intl.NumberFormat(locale, {
                style: 'currency',
                currency: iso,
                ...(extra as Intl.NumberFormatOptions),
              }).format(num)
            }
            catch {
              // Fall through to prefix formatting if unknown 3-letter currency code
            }
          }
          const absFormatted = new Intl.NumberFormat(locale, extra as Intl.NumberFormatOptions).format(Math.abs(num))
          const sign = num < 0 && !Object.is(num, -0) ? '-' : ''
          return `${sign}${displayPrefix}${absFormatted}`
        }
        case 'number': {
          const num = typeof value === 'number' ? value : Number(value)
          if (!Number.isFinite(num)) return value == null ? '0' : String(value)
          return new Intl.NumberFormat(locale, {
            ...(raw.notation ? { notation: raw.notation as Intl.NumberFormatOptions['notation'] } : {}),
            ...(extra as Intl.NumberFormatOptions),
          }).format(num)
        }
        case 'percent': {
          const num = typeof value === 'number' ? value : Number(value)
          if (!Number.isFinite(num)) return value == null ? '0%' : String(value)
          return new Intl.NumberFormat(locale, {
            style: 'percent',
            ...(extra as Intl.NumberFormatOptions),
          }).format(num)
        }
        default:
          return value == null ? '' : String(value)
      }
    }
    catch {
      const num = typeof value === 'number' ? value : Number(value)
      if (Number.isFinite(num)) return String(num)
      return value == null ? '' : String(value)
    }
  },
})

function wrapSafeDirective(directive: DirectiveDefinition): DirectiveDefinition {
  if (directive.name === '$format') return safeFormatDirective as unknown as DirectiveDefinition
  return {
    ...directive,
    resolve(raw: unknown, ctx: Parameters<DirectiveDefinition['resolve']>[1]) {
      try {
        return directive.resolve(raw, ctx)
      }
      catch {
        return ''
      }
    },
  }
}

export const generativeUiDirectives: DirectiveDefinition[] = standardDirectives.map(
  d => wrapSafeDirective(d as unknown as DirectiveDefinition),
)

export interface SendPromptActionParams {
  prompt: string
  includeState?: boolean
  statePaths?: string[]
}

function formatStateValue(value: unknown): string {
  if (value === null || value === undefined) return ''
  if (typeof value === 'string') return value
  if (typeof value === 'number') return Number.isFinite(value) ? String(value) : ''
  if (typeof value === 'boolean') return String(value)
  try {
    return JSON.stringify(value)
  }
  catch {
    return ''
  }
}

function resolvePromptStatePointer(rawPath: string, state: Record<string, unknown>): string | null {
  const trimmed = rawPath.trim()
  if (!trimmed) return null
  if (trimmed.startsWith('/')) {
    if (hasForbiddenPointerSegment(trimmed)) return null
    const pointer = normalizeJsonPointer(trimmed)
    return pointer === '/' ? null : pointer
  }
  if (!FORBIDDEN_POINTER_SEGMENTS.has(trimmed) && Object.hasOwn(state, trimmed)) {
    return `/${trimmed}`
  }
  const dotted = `/${trimmed.replaceAll('.', '/')}`
  if (hasForbiddenPointerSegment(dotted)) return null
  return dotted === '/' ? null : dotted
}

function collectLeafStateEntries(
  obj: Record<string, unknown>,
  prefix = '',
  depth = 0,
): Array<{ pointer: string, label: string, formatted: string }> {
  if (!isPlainObject(obj)) return []
  const entries: Array<{ pointer: string, label: string, formatted: string }> = []
  for (const key of Object.keys(obj)) {
    if (FORBIDDEN_POINTER_SEGMENTS.has(key) || !Object.hasOwn(obj, key)) continue
    const val = obj[key]
    const pointer = `${prefix}/${key}`
    const label = pointer.replace(/^\//, '').replace(/\//g, '.')
    if (isPlainObject(val) && depth < 2) {
      entries.push(...collectLeafStateEntries(val, pointer, depth + 1))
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
  if (!params || typeof params.prompt !== 'string') return ''
  const safeState = isPlainObject(state) ? state : {}
  const referencedPaths = new Set<string>()
  const replaceToken = (_match: string, rawPath: string): string => {
    const pointer = resolvePromptStatePointer(rawPath, safeState)
    if (!pointer) return ''
    referencedPaths.add(pointer)
    return formatStateValue(getByPath(safeState, pointer))
  }

  // Support both `{{path}}` / `{{/path}}` and `${/path}` / `${path}` placeholders.
  const interpolated = params.prompt
    .replace(/\{\{\s*([^}]+?)\s*\}\}/g, replaceToken)
    .replace(/\$\{\s*([^}]+?)\s*\}/g, replaceToken)
    .trim()

  const lines: string[] = []
  if (Array.isArray(params.statePaths) && params.statePaths.length > 0) {
    for (const rawPath of params.statePaths) {
      if (typeof rawPath !== 'string') continue
      const pointer = resolvePromptStatePointer(rawPath, safeState)
      if (!pointer || referencedPaths.has(pointer)) continue
      const formatted = formatStateValue(getByPath(safeState, pointer))
      if (!formatted) continue
      lines.push(`- ${pointer.replace(/^\//, '').replace(/\//g, '.')}: ${formatted}`)
    }
  }
  else if (params.includeState) {
    for (const entry of collectLeafStateEntries(safeState)) {
      if (referencedPaths.has(entry.pointer)) continue
      lines.push(`- ${entry.label}: ${entry.formatted}`)
    }
  }

  if (lines.length === 0) return interpolated
  if (!interpolated) return lines.join('\n')
  return `${interpolated}\n${lines.join('\n')}`
}
