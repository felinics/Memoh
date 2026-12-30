import { getMessages, type Messages } from '@/infra/i18n'
import { formatLocalIsoDate } from '@/shared/format'

export interface MemoryItemLike {
  readonly id: string
  readonly synthetic?: boolean
  readonly memory: string
  readonly created_at?: string
  readonly updated_at?: string
  readonly hash?: string
  readonly score?: number
  readonly metadata?: Readonly<Record<string, unknown>>
}

export interface RawMemoryItemLike {
  readonly id?: string
  readonly memory?: string
  readonly created_at?: string
  readonly updated_at?: string
  readonly hash?: string
  readonly score?: number
  readonly metadata?: Readonly<Record<string, unknown>>
}

export interface MemoryStatusLike {
  readonly can_manual_sync?: boolean
  readonly compact?: {
    readonly archive?: boolean
    readonly reason?: string
    readonly rebuild_index?: boolean
    readonly semantic?: boolean
  }
  readonly degraded?: boolean
  readonly pgvector?: {
    readonly ok?: boolean
  }
  readonly source_count?: number
}

export interface GraphNodeSelection {
  readonly id: string
  readonly caption: string
  readonly memoryIds: readonly string[]
  readonly matchTerms: readonly string[]
}

export type MemoryLayer =
  | 'all'
  | 'preference'
  | 'identity'
  | 'context'
  | 'experience'
  | 'activity'
  | 'persona'
  | 'note'

export type ConcreteMemoryLayer = Exclude<MemoryLayer, 'all'>

export const MEMORY_LAYERS: readonly MemoryLayer[] = [
  'all',
  'preference',
  'identity',
  'context',
  'experience',
  'activity',
  'persona',
  'note',
]

const CONCRETE_LAYER_SET: ReadonlySet<string> = new Set<ConcreteMemoryLayer>([
  'preference',
  'identity',
  'context',
  'experience',
  'activity',
  'persona',
  'note',
])

export function normalizeMemoryItems(
  items: readonly RawMemoryItemLike[] | undefined,
  options: { readonly requireId?: boolean } = {},
): MemoryItemLike[] {
  const requireId = options.requireId ?? true
  const result: MemoryItemLike[] = []
  for (let i = 0; i < (items?.length ?? 0); i += 1) {
    const item = items?.[i]
    if (!item || typeof item.memory !== 'string') continue
    const id = typeof item.id === 'string' && item.id.length > 0 ? item.id : ''
    if (requireId && !id) continue
    result.push({
      id: id || `search-${i}-${item.hash ?? item.memory.slice(0, 24)}`,
      synthetic: !id,
      memory: item.memory,
      created_at: item.created_at,
      updated_at: item.updated_at,
      hash: item.hash,
      score: item.score,
      metadata: item.metadata,
    })
  }
  return result
}

export function memoryLayerOf(item: { readonly metadata?: Readonly<Record<string, unknown>> }): ConcreteMemoryLayer {
  const raw = item.metadata?.layer
  if (typeof raw === 'string' && CONCRETE_LAYER_SET.has(raw)) {
    return raw as ConcreteMemoryLayer
  }
  return 'note'
}

export function memoryConfidence(item: { readonly metadata?: Readonly<Record<string, unknown>> }): number | null {
  const raw = item.metadata?.confidence
  if (typeof raw === 'number' && Number.isFinite(raw)) return raw
  if (typeof raw === 'string') {
    const parsed = Number.parseFloat(raw)
    return Number.isFinite(parsed) ? parsed : null
  }
  return null
}

export function memoryTags(item: { readonly metadata?: Readonly<Record<string, unknown>> }): string[] {
  const raw = item.metadata?.tags
  if (!Array.isArray(raw)) return []
  return raw.filter((tag): tag is string => typeof tag === 'string' && tag.trim().length > 0)
}

export function getMemoryLayerLabel(
  layer: MemoryLayer,
  m: Messages = getMessages(),
): string {
  switch (layer) {
    case 'all':
      return m.bots_memory_layer_all()
    case 'preference':
      return m.bots_memory_layer_preference()
    case 'identity':
      return m.bots_memory_layer_identity()
    case 'context':
      return m.bots_memory_layer_context()
    case 'experience':
      return m.bots_memory_layer_experience()
    case 'activity':
      return m.bots_memory_layer_activity()
    case 'persona':
      return m.bots_memory_layer_persona()
    case 'note':
      return m.bots_memory_layer_note()
  }
}

export function computeLayerCounts(
  memories: readonly MemoryItemLike[],
): Record<MemoryLayer, number> {
  const counts: Record<MemoryLayer, number> = {
    all: memories.length,
    preference: 0,
    identity: 0,
    context: 0,
    experience: 0,
    activity: 0,
    persona: 0,
    note: 0,
  }
  for (const item of memories) {
    counts[memoryLayerOf(item)] += 1
  }
  return counts
}

export function matchesSelectedGraphNode(
  item: MemoryItemLike,
  selection: GraphNodeSelection,
): boolean {
  if (selection.memoryIds.length > 0) {
    return selection.memoryIds.includes(item.id)
  }
  if (item.id === selection.id) return true
  if (selection.matchTerms.length === 0) return false
  const haystackParts = [
    item.memory,
    ...memoryTags(item),
    typeof item.metadata?.topic === 'string' ? item.metadata.topic : '',
    typeof item.metadata?.subject === 'string' ? item.metadata.subject : '',
  ]
  const haystack = haystackParts.join(' ').toLowerCase()
  return selection.matchTerms.some((term) => term.length > 0 && haystack.includes(term))
}

export interface MemoryDateGroup {
  /** Local ISO date string: yyyy-MM-dd */
  readonly date: string
  /** Human-readable relative label, e.g. "Today", "Yesterday", "Jun 14" */
  readonly label: string
  readonly items: readonly MemoryItemLike[]
}

export interface MemoryStats {
  readonly totalCount: number
  readonly lastUpdatedAt: string | null
}

function dateKeyFromIso(iso: string | undefined | null, fallbackDateKey: string): string {
  if (!iso) return fallbackDateKey
  const parsed = new Date(iso)
  if (Number.isNaN(parsed.getTime())) return fallbackDateKey
  return formatLocalIsoDate(parsed)
}

function capitalize(value: string): string {
  return value ? value.charAt(0).toUpperCase() + value.slice(1) : ''
}

function formatGroupLabel(
  dateKey: string,
  rtf: Intl.RelativeTimeFormat,
  locale: string,
  todayRef: Date,
): string {
  const todayStart = new Date(
    todayRef.getFullYear(),
    todayRef.getMonth(),
    todayRef.getDate(),
  ).getTime()
  const parsed = new Date(`${dateKey}T00:00:00`)
  const dayDiff = Math.round((parsed.getTime() - todayStart) / 86_400_000)

  if (dayDiff === 0) return capitalize(rtf.format(0, 'day'))
  if (dayDiff === -1) return capitalize(rtf.format(-1, 'day'))

  const sameYear = parsed.getFullYear() === todayRef.getFullYear()
  return parsed.toLocaleDateString(locale, {
    year: sameYear ? undefined : 'numeric',
    month: 'short',
    day: 'numeric',
  })
}

export function groupMemoriesByDate(
  memories: readonly MemoryItemLike[],
  locale: string,
  todayIso: string,
): MemoryDateGroup[] {
  if (memories.length === 0) return []

  const todayRef = new Date(`${todayIso}T00:00:00`)
  const bucketMap = new Map<string, MemoryItemLike[]>()

  for (const item of memories) {
    const dateKey = dateKeyFromIso(item.created_at, todayIso)
    const bucket = bucketMap.get(dateKey)
    if (bucket) {
      bucket.push(item)
    } else {
      bucketMap.set(dateKey, [item])
    }
  }

  const sortedKeys = [...bucketMap.keys()].sort((a, b) => (a < b ? 1 : a > b ? -1 : 0))
  const rtf = new Intl.RelativeTimeFormat(locale, { numeric: 'auto' })

  return sortedKeys.map((dateKey) => {
    const items = [...(bucketMap.get(dateKey) ?? [])].sort((a, b) => {
      const ta = a.created_at ? new Date(a.created_at).getTime() : 0
      const tb = b.created_at ? new Date(b.created_at).getTime() : 0
      return tb - ta
    })
    return {
      date: dateKey,
      label: formatGroupLabel(dateKey, rtf, locale, todayRef),
      items,
    }
  })
}

export function computeMemoryStats(memories: readonly MemoryItemLike[]): MemoryStats {
  if (memories.length === 0) {
    return { totalCount: 0, lastUpdatedAt: null }
  }
  let latest: string | null = null
  let latestTs = -Infinity
  for (const item of memories) {
    const candidate = item.updated_at ?? item.created_at ?? null
    const ts = candidate ? new Date(candidate).getTime() : 0
    if (Number.isFinite(ts) && ts > latestTs) {
      latestTs = ts
      latest = candidate
    }
  }
  return { totalCount: memories.length, lastUpdatedAt: latest }
}

export function computeDecayDaysFromIso(startIso: string | undefined, now: Date): number | undefined {
  if (!startIso) return undefined
  const match = /^(\d{4})-(\d{2})-(\d{2})$/.exec(startIso)
  if (!match) return undefined
  const selected = new Date(Number(match[1]), Number(match[2]) - 1, Number(match[3]))
  const todayMidnight = new Date(now.getFullYear(), now.getMonth(), now.getDate())
  const diffDays = Math.floor((todayMidnight.getTime() - selected.getTime()) / 86_400_000)
  return diffDays > 0 ? diffDays : undefined
}
