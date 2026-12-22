import type { EChartsCoreOption, MemohChartTheme } from '@/embeds/charts'
import type { GraphNodeSelection } from './memory-helpers'

export const MEMORY_GRAPH_SERIES_ID = 'memory-graph'
export const LABEL_MAX_CHARS = 20
export const MAX_VISIBLE_EDGES_PER_NODE = 4

export interface GraphNodeLike {
  readonly id?: string
  readonly label?: string
  readonly memory?: string
  readonly memory_ids?: readonly string[]
  readonly subject?: string
  readonly topic?: string
  readonly slug?: string
  readonly count?: number
  readonly metadata?: Readonly<Record<string, unknown>>
}

export interface GraphEdgeLike {
  readonly source?: string
  readonly target?: string
  readonly rel?: string
  readonly rels?: readonly string[]
  readonly weight?: number
  readonly count?: number
}

export interface GraphEdgeCandidate extends GraphEdgeLike {
  readonly source: string
  readonly target: string
  readonly strength: number
}

export interface GraphNodeWithId extends GraphNodeLike {
  readonly id: string
}

export function graphRelWeight(rel: string | undefined): number {
  switch (rel) {
    case 'refs':
      return 1.2
    case 'same_profile':
      return 1
    case 'same_topic':
      return 0.8
    case 'same_day':
      return 0.5
    default:
      return 0.4
  }
}

export function graphRelRank(rel: string | undefined): number {
  switch (rel) {
    case 'refs':
      return 0
    case 'same_profile':
      return 1
    case 'same_topic':
      return 2
    case 'same_day':
      return 3
    default:
      return 100
  }
}

export function graphEdgeStrength(edge: GraphEdgeLike): number {
  const weight = Number(edge.weight)
  if (Number.isFinite(weight) && weight > 0) return weight
  const count = Number(edge.count)
  if (Number.isFinite(count) && count > 0) return count
  return graphRelWeight(edge.rel)
}

export function compareGraphEdges(a: GraphEdgeCandidate, b: GraphEdgeCandidate): number {
  if (a.strength !== b.strength) return b.strength - a.strength
  const relRank = graphRelRank(a.rel) - graphRelRank(b.rel)
  if (relRank !== 0) return relRank
  if (a.source !== b.source) return a.source < b.source ? -1 : 1
  if (a.target !== b.target) return a.target < b.target ? -1 : 1
  return 0
}

export function toGraphEdgeCandidates(edges: readonly GraphEdgeLike[]): GraphEdgeCandidate[] {
  return edges
    .filter(
      (edge): edge is GraphEdgeLike & { readonly source: string; readonly target: string } =>
        Boolean(edge.source) && Boolean(edge.target),
    )
    .map((edge) => ({ ...edge, strength: graphEdgeStrength(edge) }))
}

export function selectVisibleGraphEdges(
  edges: readonly GraphEdgeCandidate[],
  maxPerNode = MAX_VISIBLE_EDGES_PER_NODE,
): GraphEdgeCandidate[] {
  const degree = new Map<string, number>()
  const selected: GraphEdgeCandidate[] = []

  for (const edge of [...edges].sort(compareGraphEdges)) {
    const sourceDegree = degree.get(edge.source) ?? 0
    const targetDegree = degree.get(edge.target) ?? 0
    if (sourceDegree >= maxPerNode || targetDegree >= maxPerNode) continue
    selected.push(edge)
    degree.set(edge.source, sourceDegree + 1)
    degree.set(edge.target, targetDegree + 1)
  }

  return selected.sort((a, b) => {
    if (a.source !== b.source) return a.source < b.source ? -1 : 1
    if (a.target !== b.target) return a.target < b.target ? -1 : 1
    return graphRelRank(a.rel) - graphRelRank(b.rel)
  })
}

export function neighborIdsFor(
  edges: readonly GraphEdgeCandidate[],
  nodeId: string,
): ReadonlySet<string> {
  const neighbors = new Set<string>()
  for (const edge of edges) {
    if (edge.source === nodeId) neighbors.add(edge.target)
    else if (edge.target === nodeId) neighbors.add(edge.source)
  }
  return neighbors
}

export function nodeCaption(node: GraphNodeLike): string {
  return (node.memory || node.label || node.subject || node.topic || '').trim()
}

export function truncateLabel(text: string, max = LABEL_MAX_CHARS): string {
  const value = text.trim()
  if (value.length <= max) return value
  return `${value.slice(0, Math.max(0, max - 1))}…`
}

export function isTechnicalSlug(slug: string): boolean {
  return /^mem[-_]/i.test(slug.trim())
}

export function escapeTooltip(value: string): string {
  return value
    .replaceAll('&', '&amp;')
    .replaceAll('<', '&lt;')
    .replaceAll('>', '&gt;')
    .replaceAll('"', '&quot;')
    .replaceAll('\'', '&#39;')
    .replaceAll('\n', '<br>')
}

export function formatNodeTooltipHtml(caption: string): string {
  if (!caption) return ''
  return `<div style="max-width:18rem;white-space:normal;word-break:break-word;font-size:12px;line-height:1.45">${escapeTooltip(caption)}</div>`
}

export function buildGraphNodeSelection(node: GraphNodeWithId): GraphNodeSelection {
  const caption = nodeCaption(node) || node.id
  const memoryIds = (node.memory_ids ?? []).filter(
    (id): id is string => typeof id === 'string' && id.trim().length > 0,
  )
  const rawTerms = [node.memory, node.label, node.subject, node.topic]
    .filter((value): value is string => typeof value === 'string')
    .map((value) => value.trim().toLowerCase())
    .filter((value) => value.length > 0 && !isTechnicalSlug(value))
  const matchTerms = [...new Set(rawTerms)]
  return {
    id: node.id,
    caption,
    memoryIds,
    matchTerms,
  }
}

export function graphNodeSize(count: number | undefined, compact: boolean): number {
  const value = Number(count)
  const base = compact ? 24 : 34
  const max = compact ? 38 : 48
  const step = compact ? 4 : 5
  if (!Number.isFinite(value) || value <= 1) return base
  return Math.min(max, base + Math.log2(value) * step)
}

export function graphEdgeWidth(strength: number): number {
  return Math.min(3, 0.8 + Math.log2(strength + 1) * 0.55)
}

export function graphEdgeOpacity(strength: number): number {
  return Math.min(0.72, 0.32 + Math.log2(strength + 1) * 0.08)
}

function parseColorChannels(color: string): readonly [number, number, number] | null {
  const rgbMatch = color.match(/rgba?\(\s*([\d.]+)\s*[,\s]\s*([\d.]+)\s*[,\s]\s*([\d.]+)/i)
  if (rgbMatch) {
    return [Number(rgbMatch[1]), Number(rgbMatch[2]), Number(rgbMatch[3])]
  }
  const hexMatch = color.trim().match(/^#([0-9a-f]{6})$/i)
  if (hexMatch) {
    const hex = hexMatch[1]!
    return [
      Number.parseInt(hex.slice(0, 2), 16),
      Number.parseInt(hex.slice(2, 4), 16),
      Number.parseInt(hex.slice(4, 6), 16),
    ]
  }
  return null
}

function readThemeVarChannels(tokenName: string): readonly [number, number, number] | null {
  if (typeof document === 'undefined') return null
  const value = getComputedStyle(document.documentElement).getPropertyValue(tokenName).trim()
  if (!value) return null
  return parseColorChannels(value)
}

function buildThemePalette(theme: MemohChartTheme): readonly (readonly [number, number, number])[] {
  const candidates: Array<readonly [number, number, number] | null> = [
    readThemeVarChannels('--accent'),
    readThemeVarChannels('--status-ok'),
    readThemeVarChannels('--status-warning'),
    readThemeVarChannels('--danger'),
    ...theme.series.map((color) => parseColorChannels(color)),
  ]

  const palette: Array<readonly [number, number, number]> = []
  const seen = new Set<string>()
  for (const entry of candidates) {
    if (!entry) continue
    const key = `${entry[0]},${entry[1]},${entry[2]}`
    if (seen.has(key)) continue
    seen.add(key)
    palette.push(entry)
  }
  return palette
}

function resolveNodeChannels(
  subject: string | undefined,
  palette: readonly (readonly [number, number, number])[],
  fallback: readonly [number, number, number] | null,
): readonly [number, number, number] | null {
  if (!subject || palette.length === 0) return fallback ?? palette[0] ?? null
  let hash = 0
  for (let i = 0; i < subject.length; i += 1) {
    hash = ((hash << 5) - hash + subject.charCodeAt(i)) | 0
  }
  return palette[Math.abs(hash) % palette.length] ?? fallback ?? null
}

function buildParticleItemStyle(
  channels: readonly [number, number, number] | null,
  fallbackColor: string,
  options: {
    readonly opacity: number
    readonly isSelected: boolean
    readonly borderColor: string
  },
) {
  if (!channels) {
    return {
      color: fallbackColor,
      opacity: options.opacity,
      borderWidth: options.isSelected ? 2 : 0,
      borderColor: options.isSelected ? options.borderColor : 'transparent',
    }
  }

  const [r, g, b] = channels
  const coreFill = `rgb(${r}, ${g}, ${b})`
  const diskFill = `rgba(${r}, ${g}, ${b}, 0.26)`

  return {
    color: {
      type: 'radial' as const,
      x: 0.5,
      y: 0.5,
      r: 0.5,
      colorStops: [
        { offset: 0, color: coreFill },
        { offset: 0.18, color: coreFill },
        { offset: 0.19, color: diskFill },
        { offset: 1, color: diskFill },
      ],
    },
    opacity: options.opacity,
    borderWidth: options.isSelected ? 2 : 0,
    borderColor: options.isSelected ? coreFill : 'transparent',
  }
}

export interface BuildMemoryGraphOptionInput {
  readonly theme: MemohChartTheme
  readonly nodes: readonly GraphNodeWithId[]
  readonly edges: readonly GraphEdgeCandidate[]
  readonly selectedNodeId: string | null
  readonly compact: boolean
}

export function buildMemoryGraphOption(input: BuildMemoryGraphOptionInput): EChartsCoreOption {
  const { theme, nodes, edges, selectedNodeId, compact } = input
  const palette = buildThemePalette(theme)
  const fallbackChannels = parseColorChannels(theme.barMuted) ?? parseColorChannels(theme.bar)
  const neighbors = selectedNodeId ? neighborIdsFor(edges, selectedNodeId) : null

  return {
    animation: false,
    animationDuration: 0,
    animationDurationUpdate: 0,
    tooltip: {
      trigger: 'item',
      backgroundColor: 'transparent',
      borderWidth: 0,
      padding: 0,
      confine: true,
      extraCssText: [
        'background: var(--tooltip)',
        'color: var(--tooltip-ink)',
        'border: 1px solid var(--tooltip-ring)',
        'border-radius: var(--radius-sm)',
        'padding: 6px 10px',
        'box-shadow: var(--tooltip-shadow)',
        `font-family: ${theme.fontFamily}`,
      ].join('; '),
      formatter: (params: unknown) => {
        const record = params as {
          readonly dataType?: string
          readonly data?: { readonly caption?: string; readonly memory?: string; readonly label?: string }
        }
        if (record.dataType === 'edge' || !record.data) return ''
        const text = String(record.data.caption || record.data.memory || record.data.label || '').trim()
        if (!text || isTechnicalSlug(text)) return ''
        return formatNodeTooltipHtml(text)
      },
    },
    series: [
      {
        id: MEMORY_GRAPH_SERIES_ID,
        type: 'graph',
        layout: 'force',
        zoom: compact ? Math.max(0.45, Math.min(0.89, Math.sqrt(14 / nodes.length) * 0.89)) : 1,
        labelLayout: { hideOverlap: true },
        roam: true,
        draggable: true,
        cursor: 'pointer',
        force: {
          initLayout: 'circular',
          repulsion: compact ? 105 : 210,
          edgeLength: compact ? [41, 89] : [60, 160],
          gravity: compact ? 0.145 : 0.08,
          layoutAnimation: false,
        },
        lineStyle: {
          color: theme.line,
          width: 1,
          curveness: 0,
        },
        emphasis: {
          focus: selectedNodeId ? 'none' : 'adjacency',
          scale: 1.08,
          label: {
            show: true,
          },
        },
        data: nodes.map((node) => {
          const caption = nodeCaption(node)
          const channels = resolveNodeChannels(
            node.subject || node.slug || node.topic,
            palette,
            fallbackChannels,
          )
          const isSelected = selectedNodeId === node.id
          const isNeighbor = Boolean(neighbors?.has(node.id))
          const isDimmed = Boolean(selectedNodeId) && !isSelected && !isNeighbor
          const showLabel =
            isSelected ||
            isNeighbor ||
            (!selectedNodeId &&
              (compact
                ? nodes.length <= 6 || (nodes.length <= 22 && Number(node.count) >= 2)
                : Number(node.count) > 1 || nodes.length <= 16))

          return {
            id: node.id,
            name: node.id,
            caption,
            value: node.count ?? 1,
            symbol: 'circle',
            symbolSize: graphNodeSize(node.count, compact),
            itemStyle: buildParticleItemStyle(channels, theme.barMuted, {
              opacity: isDimmed ? 0.2 : 1,
              isSelected,
              borderColor: theme.bar,
            }),
            label: {
              show: showLabel,
              position: 'bottom',
              distance: 5,
              fontSize: 11.5,
              fontFamily: theme.fontFamily,
              color: compact || isSelected ? theme.bar : theme.text,
              formatter: () => {
                if (!caption || isTechnicalSlug(caption)) return ''
                return compact ? truncateLabel(caption, 8) : truncateLabel(caption)
              },
            },
          }
        }),
        links: edges.map((edge) => {
          const baseWidth = graphEdgeWidth(edge.strength)
          const baseOpacity = graphEdgeOpacity(edge.strength)
          const adjacent =
            Boolean(selectedNodeId) && (edge.source === selectedNodeId || edge.target === selectedNodeId)
          const opacity = !selectedNodeId
            ? baseOpacity
            : adjacent
              ? Math.min(0.82, baseOpacity * 1.2)
              : 0.06
          return {
            source: edge.source,
            target: edge.target,
            value: edge.strength,
            silent: true,
            tooltip: { show: false },
            lineStyle: {
              color: compact ? theme.text : theme.line,
              width: adjacent ? Math.min(3.4, baseWidth * 1.15) : baseWidth,
              opacity,
            },
          }
        }),
      },
    ],
  }
}
