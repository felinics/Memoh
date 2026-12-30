import { getMessages, type Messages } from '@/infra/i18n'

/** Wire/stored token for "no reasoning", mirroring Go `internal/reasoning/vocabulary.go`. */
export const REASONING_EFFORT_DISABLE = 'disable'

/** Legacy stored/OpenAI token for "no reasoning"; reconciled onto `disable` on read. */
export const REASONING_EFFORT_LEGACY_OFF = 'none'

/** Wire/stored token for toggle-only thinking models. */
export const REASONING_EFFORT_ENABLED = 'enabled'

/**
 * Structural shape accepting both raw SDK `ReasoningOptions` (snake_case)
 * and normalized camelCase reasoning metadata.
 */
export interface ReasoningOptionsLike {
  readonly supported?: boolean
  readonly can_disable?: boolean
  readonly canDisable?: boolean
  readonly default_effort?: string
  readonly defaultEffort?: string
  readonly default_off?: boolean
  readonly defaultOff?: boolean
  readonly efforts?: readonly string[]
}

export interface NormalizedReasoningOptions {
  readonly supported: boolean
  readonly canDisable: boolean
  readonly defaultEffort: string
  readonly defaultOff: boolean
  readonly efforts: readonly string[]
}

export function getModelDescription(config: unknown): string | undefined {
  if (!config || typeof config !== 'object') return undefined
  const description = (config as { description?: unknown }).description
  if (typeof description !== 'string') return undefined
  return description.trim() || undefined
}

export function matchesModelSearch(
  query: string,
  values: readonly (string | undefined)[],
): boolean {
  const keyword = query.trim().toLowerCase()
  if (!keyword) return true
  return values.some((value) => value?.toLowerCase().includes(keyword))
}

export function isReasoningEffortDisabled(effort: string | null | undefined): boolean {
  const normalized = (effort ?? '').trim().toLowerCase()
  return (
    normalized === REASONING_EFFORT_DISABLE
    || normalized === REASONING_EFFORT_LEGACY_OFF
    || normalized === 'off'
  )
}

export function normalizeReasoningEffortToken(effort: string | null | undefined): string {
  const trimmed = (effort ?? '').trim()
  if (!trimmed) return ''
  const lower = trimmed.toLowerCase()
  if (
    lower === REASONING_EFFORT_DISABLE
    || lower === REASONING_EFFORT_LEGACY_OFF
    || lower === 'off'
  ) {
    return REASONING_EFFORT_DISABLE
  }
  if (lower === REASONING_EFFORT_ENABLED || lower === 'on') {
    return REASONING_EFFORT_ENABLED
  }
  if (
    lower === 'minimal'
    || lower === 'low'
    || lower === 'medium'
    || lower === 'high'
    || lower === 'xhigh'
    || lower === 'max'
  ) {
    return lower
  }
  return trimmed
}

export function normalizeReasoningOptions(
  raw: ReasoningOptionsLike | null | undefined,
): NormalizedReasoningOptions | null {
  if (raw?.supported !== true) return null
  const canDisable = raw.can_disable === true || raw.canDisable === true
  const defaultOff = raw.default_off === true || raw.defaultOff === true
  const defaultEffort = normalizeReasoningEffortToken(raw.default_effort ?? raw.defaultEffort)
  const efforts: string[] = []
  for (const effort of raw.efforts ?? []) {
    const normalized = normalizeReasoningEffortToken(effort)
    if (normalized && normalized !== REASONING_EFFORT_DISABLE && !efforts.includes(normalized)) {
      efforts.push(normalized)
    }
  }
  return {
    supported: true,
    canDisable,
    defaultEffort,
    defaultOff,
    efforts,
  }
}

export function formatReasoningEffortLabel(
  effort: string,
  m: Messages = getMessages(),
): string {
  switch (effort.trim().toLowerCase()) {
    case REASONING_EFFORT_DISABLE:
    case REASONING_EFFORT_LEGACY_OFF:
    case 'off':
      return m.chat_reasoningOff()
    case REASONING_EFFORT_ENABLED:
    case 'on':
      return m.chat_reasoningOn()
    case 'minimal':
      return m.chat_reasoningMinimal()
    case 'low':
      return m.chat_reasoningLow()
    case 'medium':
      return m.chat_reasoningMedium()
    case 'high':
      return m.chat_reasoningHigh()
    case 'xhigh':
    case 'x-high':
      return m.chat_reasoningXHigh()
    case 'max':
      return m.chat_reasoningMax()
    default:
      return effort
  }
}

/**
 * Turns server-resolved reasoning options into the picker's selectable list:
 * active tiers, with `'disable'` hoisted to the front when `can_disable` is true.
 */
export function selectableEfforts(options?: ReasoningOptionsLike | null): string[] {
  const normalized = normalizeReasoningOptions(options)
  if (!normalized) return []
  return normalized.canDisable
    ? [REASONING_EFFORT_DISABLE, ...normalized.efforts]
    : [...normalized.efforts]
}

/**
 * Default selection when nothing usable is stored for a model.
 * Mirrors Go `reasoning.Options.DefaultSelection`.
 */
export function defaultEffortSelection(options?: ReasoningOptionsLike | null): string {
  const normalized = normalizeReasoningOptions(options)
  if (!normalized) return ''
  if (normalized.defaultOff && normalized.canDisable) {
    return REASONING_EFFORT_DISABLE
  }
  if (normalized.defaultEffort) return normalized.defaultEffort
  return selectableEfforts(normalized)[0] ?? ''
}

/**
 * Reconciles a stored reasoning effort against the target model's capabilities.
 * Mirrors Go `reasoning.ReconcileStored` and 1.0 `reconcileStoredEffort`.
 */
export function reconcileStoredEffort(
  stored: string,
  options?: ReasoningOptionsLike | null,
): string {
  const normalized = normalizeReasoningOptions(options)
  if (!normalized) return ''

  const normalizedStored = normalizeReasoningEffortToken(stored)
  const tiers = normalized.efforts

  if (!normalized.canDisable && tiers.length === 0) {
    // Always-on models keep dormant preferences so switching back restores them.
    return normalizedStored
  }

  const fallback = normalized.defaultEffort || tiers[0] || ''
  const initial = defaultEffortSelection(normalized)

  if (normalizedStored === REASONING_EFFORT_DISABLE) {
    return normalized.canDisable ? REASONING_EFFORT_DISABLE : fallback
  }
  if (normalizedStored && tiers.includes(normalizedStored)) {
    return normalizedStored
  }
  return initial
}

/**
 * Effort shown as the current UI state for a model; dormant preferences on
 * always-on models stay preserved in state but render as empty here.
 */
export function displayedEffort(
  stored: string,
  options?: ReasoningOptionsLike | null,
): string {
  return selectableEfforts(options).length > 0 ? reconcileStoredEffort(stored, options) : ''
}
