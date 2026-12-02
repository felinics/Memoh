import { defineComponent, h, type PropType, useId, type VNode } from 'vue'
import { type DataTone, SurfaceCard } from '@felinic/ui'
import { renderScriptText } from './script-text'
import { useInsideGenerativeUiCard } from './surface-context'

const LEGEND_TONE_COLOR: Record<DataTone, string> = {
  blue: 'var(--accent-blue)',
  emerald: 'var(--accent-green)',
  teal: 'var(--accent-teal)',
  amber: 'var(--accent-orange)',
  violet: 'var(--accent-purple)',
  rose: 'var(--accent-red)',
  neutral: 'var(--muted-foreground)',
}

function toPositiveMaxWidth(raw: unknown): number | undefined {
  if (raw === null || raw === undefined || raw === '') return undefined
  const num = typeof raw === 'number' ? raw : Number(raw)
  return Number.isFinite(num) && num > 0 ? num : undefined
}

const VIEWBOX_RE = /^\s*(-?\d+(?:\.\d+)?)(?:\s+|\s*,\s*)(-?\d+(?:\.\d+)?)(?:\s+|\s*,\s*)(\d+(?:\.\d+)?)(?:\s+|\s*,\s*)(\d+(?:\.\d+)?)\s*$/

const CANONICAL_SVG_TAGS: Record<string, string> = {
  svg: 'svg', g: 'g', defs: 'defs', symbol: 'symbol', use: 'use',
  rect: 'rect', circle: 'circle', ellipse: 'ellipse', line: 'line', polyline: 'polyline', polygon: 'polygon', path: 'path',
  text: 'text', tspan: 'tspan', textpath: 'textPath', title: 'title', desc: 'desc',
  marker: 'marker', clippath: 'clipPath', mask: 'mask', pattern: 'pattern',
  lineargradient: 'linearGradient', radialgradient: 'radialGradient', stop: 'stop',
  filter: 'filter', fedropshadow: 'feDropShadow', fegaussianblur: 'feGaussianBlur', feoffset: 'feOffset',
  feblend: 'feBlend', fecolormatrix: 'feColorMatrix', femerge: 'feMerge', femergenode: 'feMergeNode',
  feflood: 'feFlood', fecomposite: 'feComposite', femorphology: 'feMorphology',
  animate: 'animate', animatetransform: 'animateTransform', animatemotion: 'animateMotion', mpath: 'mpath',
}

const CANONICAL_SVG_ATTRS: Record<string, string> = {
  viewbox: 'viewBox', preserveaspectratio: 'preserveAspectRatio', pathlength: 'pathLength',
  gradientunits: 'gradientUnits', gradienttransform: 'gradientTransform', spreadmethod: 'spreadMethod',
  patternunits: 'patternUnits', patterncontentunits: 'patternContentUnits', patterntransform: 'patternTransform',
  clippathunits: 'clipPathUnits', maskunits: 'maskUnits', maskcontentunits: 'maskContentUnits',
  markerunits: 'markerUnits', markerwidth: 'markerWidth', markerheight: 'markerHeight', refx: 'refX', refy: 'refY',
  filterunits: 'filterUnits', primitiveunits: 'primitiveUnits', stddeviation: 'stdDeviation',
  textlength: 'textLength', lengthadjust: 'lengthAdjust', startoffset: 'startOffset',
  attributename: 'attributeName', attributetype: 'attributeType', repeatcount: 'repeatCount',
  calcmode: 'calcMode', keysplines: 'keySplines', keytimes: 'keyTimes', keypoints: 'keyPoints',
}

const ALLOWED_SVG_ATTRS = new Set([
  'id', 'x', 'y', 'x1', 'y1', 'x2', 'y2', 'cx', 'cy', 'r', 'rx', 'ry', 'fx', 'fy', 'fr',
  'width', 'height', 'd', 'path', 'points', 'pathLength', 'transform', 'viewBox', 'preserveAspectRatio',
  'fill', 'fill-opacity', 'fill-rule', 'stroke', 'stroke-width', 'stroke-opacity',
  'stroke-dasharray', 'stroke-dashoffset', 'stroke-linecap', 'stroke-linejoin', 'stroke-miterlimit',
  'opacity', 'color', 'paint-order', 'vector-effect', 'shape-rendering',
  'font-size', 'font-weight', 'font-family', 'font-style', 'font-variant-numeric', 'letter-spacing',
  'text-anchor', 'dominant-baseline', 'alignment-baseline', 'dx', 'dy', 'rotate', 'textLength', 'lengthAdjust', 'startOffset',
  'marker-start', 'marker-mid', 'marker-end', 'markerUnits', 'markerWidth', 'markerHeight', 'refX', 'refY', 'orient',
  'clip-path', 'clip-rule', 'mask', 'clipPathUnits', 'maskUnits', 'maskContentUnits',
  'gradientUnits', 'gradientTransform', 'spreadMethod', 'offset', 'stop-color', 'stop-opacity',
  'patternUnits', 'patternContentUnits', 'patternTransform',
  'filter', 'filterUnits', 'primitiveUnits', 'in', 'in2', 'result', 'stdDeviation', 'flood-color', 'flood-opacity',
  'operator', 'mode', 'type', 'values', 'k1', 'k2', 'k3', 'k4', 'radius',
  'href', 'xlink:href', 'style', 'role', 'aria-label', 'aria-hidden',
  'attributeName', 'attributeType', 'from', 'to', 'by', 'dur', 'begin', 'end', 'repeatCount', 'calcMode', 'keySplines', 'keyTimes', 'keyPoints',
])

const SAFE_STYLE_PROPS = new Set([
  'fill', 'fill-opacity', 'stroke', 'stroke-width', 'stroke-opacity', 'stroke-dasharray', 'stroke-dashoffset',
  'stroke-linecap', 'stroke-linejoin', 'opacity', 'color', 'paint-order', 'vector-effect',
  'font-size', 'font-weight', 'font-family', 'font-style', 'font-variant-numeric', 'letter-spacing',
  'text-anchor', 'dominant-baseline', 'transform', 'transform-origin', 'transform-box', 'mix-blend-mode',
  'stop-color', 'stop-opacity', 'flood-color', 'flood-opacity',
])

const ALLOWED_ANIMATE_TARGETS = new Set([
  'opacity', 'fill-opacity', 'stroke-opacity', 'stroke-dashoffset', 'stroke-dasharray', 'stroke-width',
  'x', 'y', 'x1', 'y1', 'x2', 'y2', 'cx', 'cy', 'r', 'rx', 'ry',
  'width', 'height', 'd', 'points', 'pathLength', 'transform', 'offset', 'stdDeviation',
  'fill', 'stroke', 'stop-color', 'stop-opacity', 'flood-color', 'flood-opacity',
])
const ANIMATE_TAGS = new Set(['animate', 'animateTransform'])
const ANIMATE_VALUE_ATTRS = new Set(['from', 'to', 'by', 'values'])
const URL_REF_ATTRS = new Set(['fill', 'stroke', 'filter', 'clip-path', 'mask', 'marker-start', 'marker-mid', 'marker-end'])
const SAFE_FRAGMENT_ID_RE = /^[A-Za-z_][\w.-]*$/
const STRICT_LOCAL_URL_RE = /^\s*url\(\s*(['"]?)#([A-Za-z_][\w.-]*)\1\s*\)(?:\s+(none|currentColor|var\(--[A-Za-z0-9_-]+\)|#[0-9a-fA-F]{3,8}))?\s*$/i
const UNSAFE_SVG_VALUE_RE = /\\|expression\s*\(|@import|image-set\s*\(|javascript:|vbscript:|data:|https?:|file:|blob:|(?:^|[\s('"(:])\/\//i
const SAFE_SVG_SELECTOR_RE = /^(?:[a-zA-Z][\w-]*|\.[a-zA-Z_][\w-]*|#[a-zA-Z_][\w-]*)(?:\s+(?:[a-zA-Z][\w-]*|\.[a-zA-Z_][\w-]*|#[a-zA-Z_][\w-]*))*$/
const NEUTRAL_SLAB_FILL_RE = /^var\(\s*--(?:card|muted|secondary|popover)\s*\)$/i
const MAX_SVG_STYLE_CHARS = 8192
const MAX_SVG_DEPTH = 12
const MAX_SVG_NODES = 400
const MAX_SVG_USES = 24

export interface ParsedSvgViewBox {
  attr: string
  width: number
  height: number
}

export function parseSvgViewBox(raw: unknown): ParsedSvgViewBox {
  if (typeof raw !== 'string') return { attr: '0 0 480 260', width: 480, height: 260 }
  const match = raw.match(VIEWBOX_RE)
  if (!match) return { attr: '0 0 480 260', width: 480, height: 260 }
  const minX = Number(match[1])
  const minY = Number(match[2])
  const width = Number(match[3])
  const height = Number(match[4])
  if (!Number.isFinite(minX) || !Number.isFinite(minY) || !Number.isFinite(width) || !Number.isFinite(height) || width <= 0 || height <= 0) {
    return { attr: '0 0 480 260', width: 480, height: 260 }
  }
  return { attr: `${minX} ${minY} ${width} ${height}`, width, height }
}

interface SvgSanitizeContext {
  scopePrefix: string
  knownIds: ReadonlySet<string>
  useSafeIds: ReadonlySet<string>
  nodes: number
  uses: number
}

function rewriteUrlFragments(value: string, scopePrefix: string, knownIds: ReadonlySet<string>): string | null {
  if (UNSAFE_SVG_VALUE_RE.test(value)) return null
  if (!/url\s*\(/i.test(value)) return value
  const match = value.match(STRICT_LOCAL_URL_RE)
  if (!match) return null
  const frag = match[2]!
  if (!knownIds.has(frag) && frag !== 'arrow') return null
  return `url(#${scopePrefix}-${frag})${match[3] ? ` ${match[3]}` : ''}`
}

function sanitizeAnimationValue(
  canonicalName: string,
  rawVal: string,
  scopePrefix: string,
  knownIds: ReadonlySet<string>,
): string | null {
  if (!rawVal || UNSAFE_SVG_VALUE_RE.test(rawVal)) return null
  if (canonicalName !== 'values') {
    return rewriteUrlFragments(rawVal, scopePrefix, knownIds)
  }
  const rawFrames = rawVal.split(';')
  const sanitizedFrames: string[] = []
  for (const rawFrame of rawFrames) {
    const trimmed = rawFrame.trim()
    if (!trimmed) {
      sanitizedFrames.push('')
      continue
    }
    const cleanFrame = rewriteUrlFragments(trimmed, scopePrefix, knownIds)
    if (cleanFrame === null) return null
    sanitizedFrames.push(cleanFrame)
  }
  return sanitizedFrames.join(';')
}

function sanitizeInlineStyle(rawStyle: string, scopePrefix: string, knownIds: ReadonlySet<string>): string | undefined {
  if (/\\|expression\s*\(|@import/i.test(rawStyle)) return undefined
  const kept: string[] = []
  for (const decl of rawStyle.split(';')) {
    const colonIdx = decl.indexOf(':')
    if (colonIdx <= 0) continue
    const prop = decl.slice(0, colonIdx).trim().toLowerCase()
    if (!SAFE_STYLE_PROPS.has(prop)) continue
    const rawVal = decl.slice(colonIdx + 1).trim()
    if (!rawVal) continue
    const safeVal = rewriteUrlFragments(rawVal, scopePrefix, knownIds)
    if (safeVal) kept.push(`${prop}: ${safeVal}`)
  }
  return kept.length > 0 ? kept.join('; ') : undefined
}

function inlineScopedSvgStyles(svgEl: Element): void {
  const styleNodes = Array.from(svgEl.querySelectorAll('style'))
  if (styleNodes.length === 0) return

  const combined = styleNodes
    .map(node => node.textContent ?? '')
    .join('\n')
    .slice(0, MAX_SVG_STYLE_CHARS)
    .replace(/\/\*[\s\S]*?\*\//g, '')

  const ruleMap = new Map<Element, string[]>()
  const ruleRe = /([^{}@]+)\{([^{}]*)\}/g
  for (const match of combined.matchAll(ruleRe)) {
    const rawSelectors = match[1]?.trim()
    const decls = match[2]?.trim().replace(/;+\s*$/, '')
    if (!rawSelectors || !decls) continue

    for (const rawSel of rawSelectors.split(',')) {
      const sel = rawSel.trim()
      if (!sel || !SAFE_SVG_SELECTOR_RE.test(sel)) continue
      let targets: NodeListOf<Element>
      try {
        targets = svgEl.querySelectorAll(sel)
      }
      catch {
        continue
      }
      let matched = 0
      for (const target of Array.from(targets)) {
        if (matched >= MAX_SVG_NODES) break
        matched += 1
        const list = ruleMap.get(target)
        if (list) list.push(decls)
        else ruleMap.set(target, [decls])
      }
    }
  }

  for (const [target, declList] of ruleMap.entries()) {
    const existing = target.getAttribute('style')?.trim()
    const prefix = declList.join('; ')
    target.setAttribute('style', existing ? `${prefix}; ${existing}` : prefix)
  }
}

function hasStyleProp(styleStr: string | undefined, propName: string): boolean {
  if (!styleStr) return false
  return new RegExp(`(?:^|;\\s*)${propName}\\s*:`, 'i').test(styleStr)
}

function extractStyleProp(styleStr: string | undefined, propName: string): string | undefined {
  if (!styleStr) return undefined
  const m = styleStr.match(new RegExp(`(?:^|;\\s*)${propName}\\s*:\\s*([^;]+)`, 'i'))
  return m?.[1]?.trim()
}

function sanitizeSvgElement(
  el: Element,
  ctx: SvgSanitizeContext,
  depth: number,
  inheritedFill = false,
): VNode | null {
  if (depth > MAX_SVG_DEPTH || ctx.nodes >= MAX_SVG_NODES) return null
  const canonicalTag = CANONICAL_SVG_TAGS[el.tagName.toLowerCase()]
  if (!canonicalTag || canonicalTag === 'svg') return null
  if (canonicalTag === 'use' && ctx.uses >= MAX_SVG_USES) return null
  ctx.nodes += 1

  const { scopePrefix, knownIds, useSafeIds } = ctx
  const attrs: Record<string, string> = {}
  for (const attr of Array.from(el.attributes)) {
    const lowerName = attr.name.toLowerCase()
    if (lowerName.startsWith('on')) continue
    const canonicalName = CANONICAL_SVG_ATTRS[lowerName] ?? lowerName
    if (!ALLOWED_SVG_ATTRS.has(canonicalName)) continue

    const val = attr.value.trim()
    if (canonicalName === 'id') {
      if (SAFE_FRAGMENT_ID_RE.test(val)) attrs.id = `${scopePrefix}-${val}`
      continue
    }
    if (canonicalName === 'href' || canonicalName === 'xlink:href') {
      if (val.startsWith('#')) {
        const frag = val.slice(1)
        const allowedRef = canonicalTag === 'use'
          ? useSafeIds.has(frag)
          : (knownIds.has(frag) || frag === 'arrow')
        if (SAFE_FRAGMENT_ID_RE.test(frag) && allowedRef) {
          attrs.href = `#${scopePrefix}-${frag}`
        }
      }
      continue
    }
    if (canonicalName === 'attributeName') {
      const targetAttr = CANONICAL_SVG_ATTRS[val.toLowerCase()] ?? val.toLowerCase()
      if (!ALLOWED_ANIMATE_TARGETS.has(targetAttr)) return null
      attrs[canonicalName] = targetAttr
      continue
    }
    if (ANIMATE_VALUE_ATTRS.has(canonicalName)) {
      const cleanAnimVal = sanitizeAnimationValue(canonicalName, val, scopePrefix, knownIds)
      if (cleanAnimVal === null) return null
      attrs[canonicalName] = cleanAnimVal
      continue
    }
    if (canonicalName === 'style') {
      const cleanStyle = sanitizeInlineStyle(val, scopePrefix, knownIds)
      if (cleanStyle) {
        attrs.style = cleanStyle
        const paintMatch = extractStyleProp(cleanStyle, 'paint-order')
        if (paintMatch && !attrs['paint-order']) attrs['paint-order'] = paintMatch
      }
      continue
    }
    if (URL_REF_ATTRS.has(canonicalName)) {
      const rewritten = rewriteUrlFragments(val, scopePrefix, knownIds)
      if (rewritten) attrs[canonicalName] = rewritten
      continue
    }
    if (canonicalName !== 'aria-label' && (UNSAFE_SVG_VALUE_RE.test(val) || /url\s*\(/i.test(val))) continue
    attrs[canonicalName] = val
  }

  if ((canonicalTag === 'use' || canonicalTag === 'mpath') && !attrs.href) return null
  if (ANIMATE_TAGS.has(canonicalTag) && !attrs.attributeName) return null
  if (canonicalTag === 'use') ctx.uses += 1

  // Strip opaque neutral card/muted slab fills on <rect> so diagrams stay transparent on the chat surface
  // instead of punching gray/black holes inside nested containers.
  if (canonicalTag === 'rect') {
    const rawFill = attrs.fill ?? extractStyleProp(attrs.style, 'fill')
    if (rawFill && NEUTRAL_SLAB_FILL_RE.test(rawFill)) {
      const hasStroke = Boolean(attrs.stroke && attrs.stroke !== 'none') || hasStyleProp(attrs.style, 'stroke')
      attrs.fill = hasStroke ? 'none' : 'var(--background)'
      if (!hasStroke) attrs.stroke = 'var(--border-hairline)'
      if (attrs.style && hasStyleProp(attrs.style, 'fill')) {
        const filtered = attrs.style
          .split(';')
          .map(s => s.trim())
          .filter(s => s && !/^fill\s*:/i.test(s))
          .join('; ')
        if (filtered) attrs.style = filtered
        else delete attrs.style
      }
    }
  }

  const ownFill = Boolean(attrs.fill) || hasStyleProp(attrs.style, 'fill')
  if (canonicalTag === 'text' && !inheritedFill && !ownFill) {
    attrs.fill = 'var(--foreground)'
  }
  const nextInheritedFill = inheritedFill || ownFill

  const children: Array<VNode | string> = []
  for (const child of Array.from(el.childNodes)) {
    if (child.nodeType === 1) {
      const childVNode = sanitizeSvgElement(child as Element, ctx, depth + 1, nextInheritedFill)
      if (childVNode) children.push(childVNode)
    }
    else if (child.nodeType === 3 && (canonicalTag === 'text' || canonicalTag === 'tspan' || canonicalTag === 'textPath' || canonicalTag === 'title' || canonicalTag === 'desc')) {
      if (child.nodeValue) children.push(child.nodeValue)
    }
  }

  return h(canonicalTag, attrs, children)
}

export function compileSafeSvgMarkup(rawCode: unknown, fallbackViewBox: unknown, scopePrefix: string): {
  viewBox: ParsedSvgViewBox
  children: VNode[]
  ariaLabel?: string
} | null {
  if (typeof rawCode !== 'string' || typeof DOMParser === 'undefined') return null
  const trimmed = rawCode.trim()
  if (!trimmed) return null

  const wrapped = /^<svg[\s>]/i.test(trimmed)
    ? trimmed
    : `<svg viewBox="${parseSvgViewBox(fallbackViewBox).attr}">${trimmed}</svg>`
  const xmlReady = wrapped
    .replace(/^<svg(?![^>]*\bxmlns=)/i, '<svg xmlns="http://www.w3.org/2000/svg"')
    .replace(/&(?!(?:#\d+|#x[\da-fA-F]+|[a-zA-Z]\w*);)/g, '&amp;')

  const parser = new DOMParser()
  const xmlDoc = parser.parseFromString(xmlReady, 'image/svg+xml')
  const svgEl = !xmlDoc.querySelector('parsererror') && xmlDoc.documentElement?.tagName.toLowerCase() === 'svg'
    ? xmlDoc.documentElement
    : parser.parseFromString(wrapped, 'text/html').querySelector('svg')
  if (!svgEl) return null

  inlineScopedSvgStyles(svgEl)

  const knownIds = new Set<string>()
  const useSafeIds = new Set<string>()
  for (const node of Array.from(svgEl.querySelectorAll('[id]'))) {
    const idVal = node.getAttribute('id')?.trim()
    if (idVal && SAFE_FRAGMENT_ID_RE.test(idVal)) {
      knownIds.add(idVal)
      if (node.tagName.toLowerCase() !== 'use' && !node.querySelector('use')) {
        useSafeIds.add(idVal)
      }
    }
  }

  const ctx: SvgSanitizeContext = {
    scopePrefix,
    knownIds,
    useSafeIds,
    nodes: 0,
    uses: 0,
  }
  const viewBox = parseSvgViewBox(svgEl.getAttribute('viewBox') ?? svgEl.getAttribute('viewbox') ?? fallbackViewBox)
  const ariaLabel = svgEl.getAttribute('aria-label')?.trim() || undefined
  const children: VNode[] = []
  for (const child of Array.from(svgEl.children)) {
    const clean = sanitizeSvgElement(child, ctx, 1)
    if (clean) children.push(clean)
  }
  return children.length > 0 ? { viewBox, children, ariaLabel } : null
}

export const GenUiSvg = defineComponent({
  name: 'GenUiSvg',
  props: {
    code: { type: String, default: '' },
    viewBox: { type: [String, Number] as PropType<string | number>, default: undefined },
    title: { type: [String, Number] as PropType<string | number>, default: undefined },
    subtitle: { type: [String, Number] as PropType<string | number>, default: undefined },
    caption: { type: [String, Number] as PropType<string | number>, default: undefined },
    label: { type: [String, Number] as PropType<string | number>, default: undefined },
    maxWidth: { type: [Number, String] as PropType<number | string>, default: undefined },
    framed: { type: [Boolean, String] as PropType<boolean | string>, default: undefined },
    legend: { type: Array as PropType<Array<{ label?: unknown, tone?: DataTone }>>, default: undefined },
  },
  setup(p) {
    const uid = `genui-svg-${useId().replace(/[^A-Za-z0-9_-]/g, '')}`
    const insideCard = useInsideGenerativeUiCard()

    return () => {
      const compiled = compileSafeSvgMarkup(p.code, p.viewBox, uid)
      if (!compiled) return null

      const explicitMaxW = toPositiveMaxWidth(p.maxWidth)
      const autoMaxW = compiled.viewBox.height > compiled.viewBox.width
        ? Math.max(180, Math.round(compiled.viewBox.width * 1.05))
        : Math.max(280, Math.round(compiled.viewBox.width * 1.35))

      const ariaLabel = (p.label != null && String(p.label).length > 0 ? String(p.label) : undefined)
        ?? compiled.ariaLabel
        ?? (p.title != null && String(p.title).length > 0 ? String(p.title) : undefined)
        ?? 'Diagram'

      const defaultDefs = h('defs', null, [
        h('marker', {
          id: `${uid}-arrow`,
          viewBox: '0 0 10 10',
          refX: 8,
          refY: 5,
          markerWidth: 6,
          markerHeight: 6,
          orient: 'auto-start-reverse',
        }, [
          h('path', {
            'd': 'M 1.5 1.5 L 8.5 5 L 1.5 8.5',
            'fill': 'none',
            'stroke': 'context-stroke',
            'stroke-width': 1.6,
            'stroke-linecap': 'round',
            'stroke-linejoin': 'round',
          }),
        ]),
      ])

      const svgNode = h(
        'svg',
        {
          'data-slot': 'gen-ui-svg',
          'viewBox': compiled.viewBox.attr,
          'role': 'img',
          'aria-label': ariaLabel,
          'stroke-linecap': 'round',
          'stroke-linejoin': 'round',
          'class': 'mx-auto block h-auto w-full select-none',
          'style': { maxWidth: `${explicitMaxW ?? autoMaxW}px`, fontFamily: 'inherit' },
        },
        [defaultDefs, ...compiled.children],
      )

      const legendItems = Array.isArray(p.legend)
        ? p.legend.filter(item => Boolean(item && typeof item === 'object' && item.label != null))
        : []
      const legendNode = legendItems.length > 0
        ? h(
            'div',
            { 'data-slot': 'gen-ui-svg-legend', class: 'flex flex-wrap items-center justify-center gap-x-4 gap-y-1.5 pt-1 text-caption text-muted-foreground' },
            legendItems.map((item, idx) =>
              h('span', { key: `${String(item.label)}-${idx}`, class: 'inline-flex items-center gap-1.5' }, [
                h('span', {
                  'aria-hidden': 'true',
                  class: 'size-2 shrink-0 rounded-full',
                  style: { backgroundColor: (typeof item.tone === 'string' && Object.hasOwn(LEGEND_TONE_COLOR, item.tone)) ? LEGEND_TONE_COLOR[item.tone] : LEGEND_TONE_COLOR.blue },
                }),
                h('span', null, renderScriptText(String(item.label))),
              ]),
            ),
          )
        : null

      const hasTitle = p.title != null && String(p.title).length > 0
      const hasSubtitle = p.subtitle != null && String(p.subtitle).length > 0
      const headerNode = hasTitle || hasSubtitle
        ? h('div', { class: 'space-y-0.5' }, [
            hasTitle ? h('h4', { class: 'text-control font-semibold leading-snug text-foreground' }, renderScriptText(String(p.title))) : null,
            hasSubtitle ? h('p', { class: 'text-body text-muted-foreground' }, renderScriptText(String(p.subtitle))) : null,
          ])
        : null
      const captionNode = p.caption != null && String(p.caption).length > 0
        ? h('p', { class: 'text-caption text-muted-foreground' }, renderScriptText(String(p.caption)))
        : null

      const useOuterFrame = (p.framed === true || p.framed === 'true') && !insideCard
      return h('div', { class: 'w-full space-y-2.5' }, [
        headerNode,
        useOuterFrame
          ? h(SurfaceCard, { padding: 'lg', bordered: false, class: 'w-full space-y-3' }, () => [svgNode, legendNode, captionNode])
          : h('div', { class: 'w-full space-y-2.5' }, [svgNode, legendNode, captionNode]),
      ])
    }
  },
})
