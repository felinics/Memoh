import { defineComponent, h, type PropType, useId, type VNode } from 'vue'
import { SurfaceCard } from '@felinic/ui'
import {
  ACCENT_TONE_PALETTE,
  type AccentTone,
  isAccentTone,
  renderBlockFootnote,
  renderBlockHeader,
  toOptionalPositiveNumber,
} from './data-blocks'
import { renderScriptText } from './script-text'
import { useInsideGenerativeUiCard } from './surface-context'

export type SvgTone = AccentTone | 'surface' | 'card'
export type SvgColorToken
  = | 'none'
    | 'ink'
    | 'muted'
    | 'border'
    | 'surface'
    | 'card'
    | 'neutral'
    | 'blue'
    | 'emerald'
    | 'teal'
    | 'amber'
    | 'violet'
    | 'rose'
    | 'blue-soft'
    | 'emerald-soft'
    | 'teal-soft'
    | 'amber-soft'
    | 'violet-soft'
    | 'rose-soft'

interface SvgTonePalette {
  shapeFill: string
  shapeStroke: string
  lineStroke: string
  headerInk: string
  swatch: string
}

const SVG_COLOR_TOKEN_MAP: Record<SvgColorToken, string> = {
  'none': 'none',
  'ink': 'var(--foreground)',
  'muted': 'var(--muted-foreground)',
  'border': 'var(--border-hairline)',
  'surface': 'var(--muted)',
  'card': 'var(--card)',
  'neutral': 'var(--muted-foreground)',
  'blue': 'var(--accent-blue)',
  'emerald': 'var(--accent-green)',
  'teal': 'var(--accent-teal)',
  'amber': 'var(--accent-orange)',
  'violet': 'var(--accent-purple)',
  'rose': 'var(--accent-red)',
  'blue-soft': 'var(--accent-blue-soft)',
  'emerald-soft': 'var(--accent-green-soft)',
  'teal-soft': 'var(--accent-teal-soft)',
  'amber-soft': 'var(--accent-orange-soft)',
  'violet-soft': 'var(--accent-purple-soft)',
  'rose-soft': 'var(--accent-red-soft)',
}

const VIEWBOX_RE = /^\s*(-?\d+(?:\.\d+)?)(?:\s+|\s*,\s*)(-?\d+(?:\.\d+)?)(?:\s+|\s*,\s*)(\d+(?:\.\d+)?)(?:\s+|\s*,\s*)(\d+(?:\.\d+)?)\s*$/
const SVG_PATH_CHARS_RE = /^[MmLlHhVvCcSsQqTtAaZz\d\s,.eE+-]+$/
const SVG_PATH_TOKEN_RE = /[MmLlHhVvCcSsQqTtAaZz]|[-+]?(?:\d+\.?\d*|\.\d+)(?:[eE][-+]?\d+)?/g
const SVG_POINTS_CHARS_RE = /^[\d\s,.eE+-]+$/
const SVG_NUMBER_RE = /[-+]?(?:\d+\.?\d*|\.\d+)(?:[eE][-+]?\d+)?/g
const SVG_TRANSFORM_ITEM_RE = /(translate|scale|rotate)\(\s*([^)]+)\s*\)/g
const MAX_GROUP_DEPTH = 6

const PATH_COMMAND_ARITY: Record<string, number> = {
  M: 2,
  L: 2,
  H: 1,
  V: 1,
  C: 6,
  S: 4,
  Q: 4,
  T: 2,
  A: 7,
  Z: 0,
}

const HALO_TEXT_STYLE = {
  paintOrder: 'stroke',
  stroke: 'var(--card)',
  strokeWidth: '3.5px',
  strokeLinejoin: 'round',
} as const

function resolveSvgTonePalette(tone: unknown): SvgTonePalette | null {
  if (tone === 'surface') {
    return {
      shapeFill: 'var(--muted)',
      shapeStroke: 'var(--border-hairline)',
      lineStroke: 'var(--muted-foreground)',
      headerInk: 'var(--foreground)',
      swatch: 'var(--muted-foreground)',
    }
  }
  if (tone === 'card') {
    return {
      shapeFill: 'var(--card)',
      shapeStroke: 'var(--border-hairline)',
      lineStroke: 'var(--muted-foreground)',
      headerInk: 'var(--foreground)',
      swatch: 'var(--border-hairline)',
    }
  }
  if (isAccentTone(tone)) {
    const entry = ACCENT_TONE_PALETTE[tone]
    return {
      shapeFill: tone === 'neutral'
        ? entry.soft
        : `color-mix(in oklab, ${entry.soft}, var(--card) 55%)`,
      shapeStroke: entry.border,
      lineStroke: entry.solid,
      headerInk: tone === 'neutral' ? 'var(--foreground)' : entry.solid,
      swatch: entry.solid,
    }
  }
  return null
}

function resolveSvgColorToken(raw: unknown): string | undefined {
  if (typeof raw !== 'string') return undefined
  return Object.hasOwn(SVG_COLOR_TOKEN_MAP, raw) ? SVG_COLOR_TOKEN_MAP[raw as SvgColorToken] : undefined
}

export interface ParsedSvgViewBox {
  attr: string
  width: number
  height: number
}

export function parseSvgViewBox(raw: unknown): ParsedSvgViewBox {
  if (typeof raw !== 'string') return { attr: '0 0 400 240', width: 400, height: 240 }
  const match = raw.match(VIEWBOX_RE)
  if (!match) return { attr: '0 0 400 240', width: 400, height: 240 }
  const minX = Number(match[1])
  const minY = Number(match[2])
  const width = Number(match[3])
  const height = Number(match[4])
  if (!Number.isFinite(minX) || !Number.isFinite(minY) || !Number.isFinite(width) || !Number.isFinite(height) || width <= 0 || height <= 0) {
    return { attr: '0 0 400 240', width: 400, height: 240 }
  }
  return { attr: `${minX} ${minY} ${width} ${height}`, width, height }
}

export function normalizeSvgViewBox(raw: unknown): string {
  return parseSvgViewBox(raw).attr
}

export function sanitizeSvgPath(raw: unknown): string | null {
  if (typeof raw !== 'string') return null
  const trimmed = raw.trim()
  if (!trimmed || !SVG_PATH_CHARS_RE.test(trimmed)) return null

  const leftover = trimmed.replace(SVG_PATH_TOKEN_RE, '').replace(/[\s,]+/g, '')
  if (leftover.length > 0) return null

  const tokens = trimmed.match(SVG_PATH_TOKEN_RE)
  if (!tokens || tokens.length === 0) return null
  const first = tokens[0]!
  if (first !== 'M' && first !== 'm') return null

  const normalizedTokens: string[] = []
  let idx = 0
  while (idx < tokens.length) {
    const cmd = tokens[idx]!
    const upper = cmd.toUpperCase()
    if (!Object.hasOwn(PATH_COMMAND_ARITY, upper)) return null
    const arity = PATH_COMMAND_ARITY[upper]!
    idx += 1

    const args: string[] = []
    while (idx < tokens.length && !Object.hasOwn(PATH_COMMAND_ARITY, tokens[idx]!.toUpperCase())) {
      const rawNum = tokens[idx]!
      const num = Number(rawNum)
      if (!Number.isFinite(num)) return null
      args.push(String(Object.is(num, -0) ? 0 : num))
      idx += 1
    }

    if (arity === 0) {
      if (args.length !== 0) return null
      normalizedTokens.push(cmd)
      continue
    }

    if (args.length < arity || args.length % arity !== 0) return null
    if (upper === 'A') {
      for (let g = 0; g < args.length; g += 7) {
        const largeArc = args[g + 3]
        const sweep = args[g + 4]
        if ((largeArc !== '0' && largeArc !== '1') || (sweep !== '0' && sweep !== '1')) {
          return null
        }
      }
    }
    normalizedTokens.push(cmd, ...args)
  }

  return normalizedTokens.join(' ')
}

export function sanitizeSvgPoints(raw: unknown): string | null {
  if (typeof raw !== 'string') return null
  const trimmed = raw.trim()
  if (!trimmed || !SVG_POINTS_CHARS_RE.test(trimmed)) return null
  const leftover = trimmed.replace(SVG_NUMBER_RE, '').replace(/[\s,]+/g, '')
  if (leftover.length > 0) return null
  const matches = trimmed.match(SVG_NUMBER_RE)
  if (!matches || matches.length < 4 || matches.length % 2 !== 0) return null
  const nums = matches.map(Number)
  if (nums.some(n => !Number.isFinite(n))) return null
  return nums.join(' ')
}

export function sanitizeSvgTransform(raw: unknown): string | undefined {
  if (typeof raw !== 'string') return undefined
  const trimmed = raw.trim()
  if (!trimmed) return undefined
  const stripped = trimmed.replace(SVG_TRANSFORM_ITEM_RE, '').trim()
  if (stripped.length > 0) return undefined

  const normalized: string[] = []
  for (const match of trimmed.matchAll(SVG_TRANSFORM_ITEM_RE)) {
    const fn = match[1]!
    const body = match[2]!
    const leftover = body.replace(SVG_NUMBER_RE, '').replace(/[\s,]+/g, '')
    if (leftover.length > 0) return undefined
    const rawNums = body.match(SVG_NUMBER_RE)
    if (!rawNums) return undefined
    const nums = rawNums.map(Number)
    if (nums.some(n => !Number.isFinite(n))) return undefined
    if ((fn === 'translate' || fn === 'scale') && (nums.length < 1 || nums.length > 2)) return undefined
    if (fn === 'rotate' && nums.length !== 1 && nums.length !== 3) return undefined
    normalized.push(`${fn}(${nums.join(' ')})`)
  }
  return normalized.length > 0 ? normalized.join(' ') : undefined
}

function toFiniteCoord(raw: unknown, fallback = 0): number {
  const num = typeof raw === 'number' ? raw : Number(raw)
  return Number.isFinite(num) ? num : fallback
}

function clampOpacity(raw: unknown): number | undefined {
  if (raw === undefined || raw === null || raw === '') return undefined
  const num = typeof raw === 'number' ? raw : Number(raw)
  if (!Number.isFinite(num)) return undefined
  return Math.max(0, Math.min(1, num))
}

function buildMarkerAttrs(arrow: unknown, markerId: string): Record<string, string> {
  const refUrl = `url(#${markerId})`
  if (arrow === true || arrow === 'end') return { 'marker-end': refUrl }
  if (arrow === 'start') return { 'marker-start': refUrl }
  if (arrow === 'both') return { 'marker-start': refUrl, 'marker-end': refUrl }
  return {}
}

function estimateTextPillWidth(label: string): number {
  let width = 12
  for (const ch of label) {
    width += (ch.codePointAt(0) ?? 0) > 0x2FF ? 11.5 : 6.6
  }
  return Math.ceil(width)
}

function renderCenteredShapeLabel(cx: number, cy: number, label?: unknown, sublabel?: unknown): VNode[] {
  const hasLabel = label != null && String(label).length > 0
  const hasSub = sublabel != null && String(sublabel).length > 0
  if (!hasLabel && !hasSub) return []
  if (hasLabel && hasSub) {
    return [
      h(
        'text',
        {
          'x': cx,
          'y': cy - 7,
          'font-size': 12,
          'font-weight': 500,
          'text-anchor': 'middle',
          'dominant-baseline': 'central',
          'fill': 'var(--foreground)',
        },
        String(label),
      ),
      h(
        'text',
        {
          'x': cx,
          'y': cy + 9,
          'font-size': 11,
          'font-weight': 400,
          'text-anchor': 'middle',
          'dominant-baseline': 'central',
          'fill': 'var(--muted-foreground)',
        },
        String(sublabel),
      ),
    ]
  }
  return [
    h(
      'text',
      {
        'x': cx,
        'y': cy,
        'font-size': 12,
        'font-weight': 500,
        'text-anchor': 'middle',
        'dominant-baseline': 'central',
        'fill': 'var(--foreground)',
      },
      String(hasLabel ? label : sublabel),
    ),
  ]
}

function renderSvgNode(rawNode: unknown, idx: number, markerId: string, depth: number): VNode | null {
  if (!rawNode || typeof rawNode !== 'object' || Array.isArray(rawNode)) return null
  const node = rawNode as Record<string, unknown>
  const kind = node.kind
  const tonePalette = resolveSvgTonePalette(node.tone)
  const opacity = clampOpacity(node.opacity)
  const dashed = node.dashed === true ? '4 3' : undefined

  if (kind === 'rect') {
    const x = toFiniteCoord(node.x)
    const y = toFiniteCoord(node.y)
    const width = toFiniteCoord(node.width)
    const height = toFiniteCoord(node.height)
    if (width <= 0 || height <= 0) return null
    const rx = node.rx !== undefined ? Math.max(0, toFiniteCoord(node.rx, 8)) : 8
    const fill = resolveSvgColorToken(node.fill) ?? tonePalette?.shapeFill ?? 'var(--card)'
    const stroke = resolveSvgColorToken(node.stroke) ?? tonePalette?.shapeStroke ?? 'var(--border-hairline)'
    const strokeWidth = node.strokeWidth !== undefined ? Math.max(0, toFiniteCoord(node.strokeWidth, 1.25)) : 1.25

    const rectEl = h('rect', {
      x,
      y,
      width,
      height,
      rx,
      fill,
      stroke,
      'stroke-width': strokeWidth,
      ...(dashed ? { 'stroke-dasharray': dashed } : {}),
      ...(opacity !== undefined ? { opacity } : {}),
    })

    const hasLabel = node.label != null && String(node.label).length > 0
    const hasSub = node.sublabel != null && String(node.sublabel).length > 0
    if (!hasLabel && !hasSub) return h('g', { key: `rect-${idx}` }, [rectEl])

    if (node.labelAlign === 'top-left') {
      const headerInk = tonePalette?.headerInk ?? 'var(--foreground)'
      return h('g', { key: `rect-${idx}` }, [
        rectEl,
        hasLabel
          ? h(
              'text',
              {
                'x': x + 14,
                'y': y + 22,
                'font-size': 12,
                'font-weight': 600,
                'text-anchor': 'start',
                'fill': headerInk,
              },
              String(node.label),
            )
          : null,
        hasSub
          ? h(
              'text',
              {
                'x': x + 14,
                'y': hasLabel ? y + 38 : y + 22,
                'font-size': 11,
                'font-weight': 400,
                'text-anchor': 'start',
                'fill': 'var(--muted-foreground)',
              },
              String(node.sublabel),
            )
          : null,
      ])
    }

    return h('g', { key: `rect-${idx}` }, [
      rectEl,
      ...renderCenteredShapeLabel(x + width / 2, y + height / 2, node.label, node.sublabel),
    ])
  }

  if (kind === 'circle') {
    const cx = toFiniteCoord(node.cx)
    const cy = toFiniteCoord(node.cy)
    const r = toFiniteCoord(node.r)
    if (r <= 0) return null
    const isPointMarker = r <= 14
    const fill = resolveSvgColorToken(node.fill)
      ?? (isPointMarker && tonePalette ? tonePalette.lineStroke : tonePalette?.shapeFill)
      ?? 'var(--card)'
    const stroke = resolveSvgColorToken(node.stroke) ?? tonePalette?.shapeStroke ?? 'var(--border-hairline)'
    const strokeWidth = node.strokeWidth !== undefined ? Math.max(0, toFiniteCoord(node.strokeWidth, 1.25)) : 1.25
    const circleEl = h('circle', {
      cx,
      cy,
      r,
      fill,
      stroke,
      'stroke-width': strokeWidth,
      ...(dashed ? { 'stroke-dasharray': dashed } : {}),
      ...(opacity !== undefined ? { opacity } : {}),
    })

    if (node.label == null || String(node.label).length === 0) return circleEl
    if (isPointMarker) {
      const labelY = cy - r >= 16 ? cy - r - 7 : cy + r + 13
      return h('g', { key: `circle-${idx}` }, [
        circleEl,
        h(
          'text',
          {
            'x': cx,
            'y': labelY,
            'font-size': 11,
            'font-weight': 500,
            'text-anchor': 'middle',
            'dominant-baseline': 'auto',
            'fill': 'var(--foreground)',
            'style': HALO_TEXT_STYLE,
          },
          String(node.label),
        ),
      ])
    }

    const labels = renderCenteredShapeLabel(cx, cy, node.label)
    return h('g', { key: `circle-${idx}` }, [circleEl, ...labels])
  }

  if (kind === 'ellipse') {
    const cx = toFiniteCoord(node.cx)
    const cy = toFiniteCoord(node.cy)
    const rx = toFiniteCoord(node.rx)
    const ry = toFiniteCoord(node.ry)
    if (rx <= 0 || ry <= 0) return null
    const fill = resolveSvgColorToken(node.fill) ?? tonePalette?.shapeFill ?? 'var(--card)'
    const stroke = resolveSvgColorToken(node.stroke) ?? tonePalette?.shapeStroke ?? 'var(--border-hairline)'
    const strokeWidth = node.strokeWidth !== undefined ? Math.max(0, toFiniteCoord(node.strokeWidth, 1.25)) : 1.25
    const ellipseEl = h('ellipse', {
      cx,
      cy,
      rx,
      ry,
      fill,
      stroke,
      'stroke-width': strokeWidth,
      ...(dashed ? { 'stroke-dasharray': dashed } : {}),
      ...(opacity !== undefined ? { opacity } : {}),
    })
    const labels = renderCenteredShapeLabel(cx, cy, node.label)
    return labels.length > 0 ? h('g', { key: `ellipse-${idx}` }, [ellipseEl, ...labels]) : ellipseEl
  }

  if (kind === 'line') {
    const x1 = toFiniteCoord(node.x1)
    const y1 = toFiniteCoord(node.y1)
    const x2 = toFiniteCoord(node.x2)
    const y2 = toFiniteCoord(node.y2)
    const segLen = Math.hypot(x2 - x1, y2 - y1)
    if (segLen === 0) return null

    const stroke = resolveSvgColorToken(node.stroke) ?? tonePalette?.lineStroke ?? 'var(--muted-foreground)'
    const strokeWidth = node.strokeWidth !== undefined ? Math.max(0, toFiniteCoord(node.strokeWidth, 1.5)) : 1.5
    const lineEl = h('line', {
      key: `line-${idx}`,
      x1,
      y1,
      x2,
      y2,
      stroke,
      'stroke-width': strokeWidth,
      ...(dashed ? { 'stroke-dasharray': dashed } : {}),
      ...(opacity !== undefined ? { opacity } : {}),
      ...buildMarkerAttrs(node.arrow, markerId),
    })

    if (node.label == null || String(node.label).length === 0) return lineEl
    const labelStr = String(node.label)
    const mx = (x1 + x2) / 2
    const my = (y1 + y2) / 2

    if (segLen < 52) {
      return h('g', { key: `line-grp-${idx}` }, [
        lineEl,
        h(
          'text',
          {
            'x': mx,
            'y': my,
            'font-size': 11,
            'font-weight': 500,
            'text-anchor': 'middle',
            'dominant-baseline': 'central',
            'fill': 'var(--muted-foreground)',
            'style': {
              paintOrder: 'stroke',
              stroke: 'var(--card)',
              strokeWidth: '4px',
              strokeLinejoin: 'round',
            },
          },
          labelStr,
        ),
      ])
    }

    const pillW = estimateTextPillWidth(labelStr)
    return h('g', { key: `line-grp-${idx}` }, [
      lineEl,
      h('rect', {
        x: mx - pillW / 2,
        y: my - 9,
        width: pillW,
        height: 18,
        rx: 4,
        fill: 'var(--card)',
      }),
      h(
        'text',
        {
          'x': mx,
          'y': my,
          'font-size': 11,
          'font-weight': 500,
          'text-anchor': 'middle',
          'dominant-baseline': 'central',
          'fill': 'var(--muted-foreground)',
        },
        labelStr,
      ),
    ])
  }

  if (kind === 'path') {
    const cleanPath = sanitizeSvgPath(node.d)
    if (!cleanPath) return null
    const fill = resolveSvgColorToken(node.fill) ?? 'none'
    const stroke = resolveSvgColorToken(node.stroke) ?? tonePalette?.lineStroke ?? 'var(--foreground)'
    const strokeWidth = node.strokeWidth !== undefined ? Math.max(0, toFiniteCoord(node.strokeWidth, 2.25)) : 2.25
    return h('path', {
      key: `path-${idx}`,
      d: cleanPath,
      fill,
      stroke,
      'stroke-width': strokeWidth,
      ...(dashed ? { 'stroke-dasharray': dashed } : {}),
      ...(opacity !== undefined ? { opacity } : {}),
      ...buildMarkerAttrs(node.arrow, markerId),
    })
  }

  if (kind === 'polygon' || kind === 'polyline') {
    const points = sanitizeSvgPoints(node.points)
    if (!points) return null
    const isPolygon = kind === 'polygon'
    const fill = resolveSvgColorToken(node.fill) ?? (isPolygon ? (tonePalette?.shapeFill ?? 'var(--card)') : 'none')
    const stroke = resolveSvgColorToken(node.stroke)
      ?? (isPolygon ? (tonePalette?.shapeStroke ?? 'var(--border-hairline)') : (tonePalette?.lineStroke ?? 'var(--foreground)'))
    const strokeWidth = node.strokeWidth !== undefined ? Math.max(0, toFiniteCoord(node.strokeWidth, isPolygon ? 1.25 : 2)) : (isPolygon ? 1.25 : 2)
    return h(kind, {
      key: `${kind}-${idx}`,
      points,
      fill,
      stroke,
      'stroke-width': strokeWidth,
      ...(dashed ? { 'stroke-dasharray': dashed } : {}),
      ...(opacity !== undefined ? { opacity } : {}),
    })
  }

  if (kind === 'text') {
    if (node.text == null) return null
    const x = toFiniteCoord(node.x)
    const y = toFiniteCoord(node.y)
    const size = node.size !== undefined ? Math.max(8, Math.min(32, toFiniteCoord(node.size, 12))) : 12
    const weight = node.weight === 'semibold' ? 600 : node.weight === 'medium' ? 500 : 400
    const anchor = node.anchor === 'middle' || node.anchor === 'end' ? node.anchor : 'start'
    const fill = resolveSvgColorToken(node.fill) ?? tonePalette?.headerInk ?? 'var(--foreground)'
    return h(
      'text',
      {
        key: `text-${idx}`,
        x,
        y,
        'font-size': size,
        'font-weight': weight,
        'text-anchor': anchor,
        fill,
        ...(opacity !== undefined ? { opacity } : {}),
      },
      String(node.text),
    )
  }

  if (kind === 'group') {
    if (depth >= MAX_GROUP_DEPTH || !Array.isArray(node.children)) return null
    const transform = sanitizeSvgTransform(node.transform)
    const childNodes = node.children
      .map((child, cIdx) => renderSvgNode(child, cIdx, markerId, depth + 1))
      .filter((v): v is VNode => v !== null)
    if (childNodes.length === 0) return null
    return h(
      'g',
      {
        key: `group-${idx}`,
        ...(transform ? { transform } : {}),
        ...(opacity !== undefined ? { opacity } : {}),
      },
      childNodes,
    )
  }

  return null
}

export interface SvgLegendItemInput {
  label?: unknown
  tone?: unknown
}

export const GenUiSvg = defineComponent({
  name: 'GenUiSvg',
  props: {
    viewBox: { type: [String, Number] as PropType<string | number>, default: '' },
    title: { type: [String, Number] as PropType<string | number>, default: undefined },
    subtitle: { type: [String, Number] as PropType<string | number>, default: undefined },
    caption: { type: [String, Number] as PropType<string | number>, default: undefined },
    label: { type: [String, Number] as PropType<string | number>, default: undefined },
    maxWidth: { type: [Number, String] as PropType<number | string>, default: undefined },
    framed: { type: [Boolean, String] as PropType<boolean | string>, default: undefined },
    legend: { type: Array as PropType<SvgLegendItemInput[]>, default: undefined },
    items: { type: Array as PropType<unknown[]>, default: () => [] },
  },
  setup(p) {
    const uid = useId()
    const insideCard = useInsideGenerativeUiCard()
    const markerId = `genui-arrow-${uid}`

    return () => {
      const rawItems = Array.isArray(p.items) ? p.items : []
      const renderedChildren = rawItems
        .map((item, idx) => renderSvgNode(item, idx, markerId, 0))
        .filter((v): v is VNode => v !== null)
      if (renderedChildren.length === 0) return null

      const parsedVb = parseSvgViewBox(p.viewBox)
      const explicitMaxW = toOptionalPositiveNumber(p.maxWidth)
      const autoMaxW = parsedVb.height > parsedVb.width
        ? Math.max(180, Math.round(parsedVb.width * 1.05))
        : Math.max(280, Math.round(parsedVb.width * 1.35))
      const resolvedMaxWidthPx = explicitMaxW ?? autoMaxW

      const ariaLabel = (p.label != null && String(p.label).length > 0 ? String(p.label) : undefined)
        ?? (p.title != null && String(p.title).length > 0 ? String(p.title) : undefined)
        ?? 'Diagram'

      const svgNode = h(
        'svg',
        {
          'data-genui-svg': '',
          'viewBox': parsedVb.attr,
          'role': 'img',
          'aria-label': ariaLabel,
          'stroke-linecap': 'round',
          'stroke-linejoin': 'round',
          'class': 'mx-auto block h-auto w-full select-none',
          'style': {
            maxWidth: `${resolvedMaxWidthPx}px`,
            fontFamily: 'inherit',
          },
        },
        [
          h('defs', null, [
            h(
              'marker',
              {
                id: markerId,
                viewBox: '0 0 10 10',
                refX: 8,
                refY: 5,
                markerWidth: 6,
                markerHeight: 6,
                orient: 'auto-start-reverse',
              },
              [
                h('path', {
                  'd': 'M 1.5 1.5 L 8.5 5 L 1.5 8.5',
                  'fill': 'none',
                  'stroke': 'context-stroke',
                  'stroke-width': 1.6,
                  'stroke-linecap': 'round',
                  'stroke-linejoin': 'round',
                }),
              ],
            ),
          ]),
          ...renderedChildren,
        ],
      )

      const legendItems = Array.isArray(p.legend)
        ? p.legend.filter(item => Boolean(item && typeof item === 'object' && item.label != null))
        : []

      const legendNode = legendItems.length > 0
        ? h(
            'div',
            { 'data-genui-svg-legend': '', class: 'flex flex-wrap items-center justify-center gap-x-4 gap-y-1.5 pt-1 text-caption text-muted-foreground' },
            legendItems.map((item, idx) => {
              const palette = resolveSvgTonePalette(item.tone)
              return h('span', { key: `${String(item.label)}-${idx}`, class: 'inline-flex items-center gap-1.5' }, [
                h('span', {
                  'aria-hidden': 'true',
                  class: 'size-2 shrink-0 rounded-full',
                  style: { backgroundColor: palette?.swatch ?? 'var(--accent-blue)' },
                }),
                h('span', null, renderScriptText(String(item.label))),
              ])
            }),
          )
        : null

      const captionNode = renderBlockFootnote(p.caption)
      const useOuterFrame = p.framed !== false && p.framed !== 'false' && !insideCard

      return h('div', { class: 'w-full space-y-2.5' }, [
        renderBlockHeader(p.title, p.subtitle),
        useOuterFrame
          ? h(SurfaceCard, { padding: 'lg', bordered: false, class: 'w-full space-y-3' }, () => [
              svgNode,
              legendNode,
              captionNode,
            ])
          : h('div', { class: 'w-full space-y-2.5' }, [
              svgNode,
              legendNode,
              captionNode,
            ]),
      ])
    }
  },
})
