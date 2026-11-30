import { defineComponent, h, type PropType, ref, type VNode, type VNodeChild } from 'vue'
import { Badge } from '@felinic/ui'
import { Check, CircleCheckBig, CircleX, Info, TriangleAlert } from 'lucide-vue-next'
import { renderScriptText } from './script-text'

export type AccentTone = 'neutral' | 'blue' | 'emerald' | 'teal' | 'amber' | 'violet' | 'rose'

export interface AccentPaletteEntry {
  solid: string
  soft: string
  border: string
}

export const ACCENT_TONE_PALETTE: Record<AccentTone, AccentPaletteEntry> = {
  blue: {
    solid: 'var(--accent-blue)',
    soft: 'var(--accent-blue-soft)',
    border: 'var(--accent-blue-border)',
  },
  emerald: {
    solid: 'var(--accent-green)',
    soft: 'var(--accent-green-soft)',
    border: 'var(--accent-green-border)',
  },
  teal: {
    solid: 'var(--accent-teal)',
    soft: 'var(--accent-teal-soft)',
    border: 'var(--accent-teal-border)',
  },
  amber: {
    solid: 'var(--accent-orange)',
    soft: 'var(--accent-orange-soft)',
    border: 'var(--accent-orange-border)',
  },
  violet: {
    solid: 'var(--accent-purple)',
    soft: 'var(--accent-purple-soft)',
    border: 'var(--accent-purple-border)',
  },
  rose: {
    solid: 'var(--accent-red)',
    soft: 'var(--accent-red-soft)',
    border: 'var(--accent-red-border)',
  },
  neutral: {
    solid: 'var(--muted-foreground)',
    soft: 'var(--muted)',
    border: 'var(--border-hairline)',
  },
}

const BAR_SERIES_TONES: readonly AccentTone[] = ['blue', 'neutral', 'teal', 'amber', 'violet']
const SEGMENT_TONES: readonly AccentTone[] = ['blue', 'emerald', 'neutral', 'amber', 'violet', 'teal']
const PREFIX_CURRENCY_UNITS = new Set(['$', 'US$', 'HK$', 'NT$', '¥', '￥', 'CN¥', 'JP¥', '€', '£', '₩'])
const TIGHT_SUFFIX_UNITS = new Set(['%', '×', '°', '°C', '°F'])

export function isAccentTone(value: unknown): value is AccentTone {
  return typeof value === 'string' && Object.hasOwn(ACCENT_TONE_PALETTE, value)
}

export function resolveAccentPalette(tone: unknown, fallback: AccentTone = 'blue'): AccentPaletteEntry {
  return isAccentTone(tone) ? ACCENT_TONE_PALETTE[tone] : ACCENT_TONE_PALETTE[fallback]
}

export function formatChartValue(value: number, unit?: string, minFractionDigits = 0): string {
  const safeVal = Number.isFinite(value) ? (Object.is(value, -0) ? 0 : value) : 0
  const trimmedUnit = unit?.trim()
  const minDigits = Math.max(0, Math.min(2, Math.trunc(minFractionDigits)))
  const formatted = new Intl.NumberFormat(undefined, {
    minimumFractionDigits: minDigits,
    maximumFractionDigits: Math.max(2, minDigits),
  }).format(
    trimmedUnit && PREFIX_CURRENCY_UNITS.has(trimmedUnit) ? Math.abs(safeVal) : safeVal,
  )
  if (!trimmedUnit) return formatted
  if (TIGHT_SUFFIX_UNITS.has(trimmedUnit)) return `${formatted}${trimmedUnit}`
  if (PREFIX_CURRENCY_UNITS.has(trimmedUnit)) return `${safeVal < 0 ? '-' : ''}${trimmedUnit}${formatted}`
  return `${formatted} ${trimmedUnit}`
}

export function toSafeFiniteNumber(raw: unknown, fallback = 0): number {
  if (raw === null || raw === undefined || raw === '') return fallback
  const num = typeof raw === 'number' ? raw : Number(raw)
  return Number.isFinite(num) ? (Object.is(num, -0) ? 0 : num) : fallback
}

export function toOptionalPositiveNumber(raw: unknown): number | undefined {
  if (raw === null || raw === undefined || raw === '') return undefined
  const num = typeof raw === 'number' ? raw : Number(raw)
  return Number.isFinite(num) && num > 0 ? num : undefined
}

export function renderBlockHeader(title?: unknown, subtitle?: unknown): VNode | null {
  const hasTitle = title != null && String(title).length > 0
  const hasSubtitle = subtitle != null && String(subtitle).length > 0
  if (!hasTitle && !hasSubtitle) return null
  return h('div', { class: 'space-y-0.5' }, [
    hasTitle
      ? h('h4', { 'data-genui-tier': 'medium', class: 'text-control font-medium leading-snug text-foreground' }, renderScriptText(String(title)))
      : null,
    hasSubtitle
      ? h('p', { class: 'text-body text-muted-foreground' }, renderScriptText(String(subtitle)))
      : null,
  ])
}

export function renderBlockFootnote(footnote?: unknown): VNode | null {
  if (footnote == null || String(footnote).length === 0) return null
  return h('p', { class: 'text-caption text-muted-foreground' }, renderScriptText(String(footnote)))
}

export interface BarListRenderProps {
  title?: unknown
  subtitle?: unknown
  items?: Array<{
    label?: unknown
    value?: unknown
    valueLabel?: unknown
    values?: unknown
    valueLabels?: unknown
    sub?: unknown
    tone?: unknown
  }>
  series?: Array<{ name?: unknown, tone?: unknown }>
  max?: unknown
  unit?: unknown
  sort?: unknown
  footnote?: unknown
}

export function renderBarList(props: BarListRenderProps): VNode | null {
  const rawItems = Array.isArray(props.items)
    ? props.items.filter(item => Boolean(item && typeof item === 'object'))
    : []
  if (rawItems.length === 0) return null

  const unitStr = props.unit != null ? String(props.unit) : undefined
  const seriesMeta = Array.isArray(props.series)
    ? props.series
        .filter(s => Boolean(s && typeof s === 'object' && s.name != null))
        .map((s, idx) => ({
          name: String(s.name),
          palette: resolveAccentPalette(s.tone, BAR_SERIES_TONES[idx % BAR_SERIES_TONES.length]),
        }))
    : []

  const normalized = rawItems.map((item) => {
    const isMulti = Array.isArray(item.values) && item.values.length > 0
    const values = isMulti
      ? (item.values as unknown[]).map(v => toSafeFiniteNumber(v, 0))
      : [toSafeFiniteNumber(item.value, 0)]
    const valueLabels = Array.isArray(item.valueLabels)
      ? (item.valueLabels as unknown[]).map(v => (v == null ? undefined : String(v)))
      : []
    return {
      label: String(item.label ?? ''),
      sub: item.sub != null && String(item.sub).length > 0 ? String(item.sub) : undefined,
      tone: item.tone,
      isMulti,
      values,
      singleValueLabel: item.valueLabel != null ? String(item.valueLabel) : undefined,
      valueLabels,
      primaryValue: values[0] ?? 0,
    }
  })

  if (props.sort === 'desc') {
    normalized.sort((a, b) => b.primaryValue - a.primaryValue)
  }
  else if (props.sort === 'asc') {
    normalized.sort((a, b) => a.primaryValue - b.primaryValue)
  }

  let maxObserved = toOptionalPositiveNumber(props.max) ?? 0
  let inferredMinDecimals = 0
  for (const row of normalized) {
    for (const v of row.values) {
      const positive = Math.max(0, v)
      if (positive > maxObserved) maxObserved = positive
      if (!Number.isInteger(v)) {
        const scaled = Math.round(Math.abs(v) * 100) % 100
        if (scaled % 10 !== 0) inferredMinDecimals = 2
        else if (scaled !== 0 && inferredMinDecimals < 1) inferredMinDecimals = 1
      }
    }
  }
  const resolvedMax = maxObserved > 0 ? maxObserved : 1

  const legendNode = seriesMeta.length > 0
    ? h(
        'div',
        { 'data-genui-barlist-legend': '', class: 'flex flex-wrap items-center gap-x-4 gap-y-1.5 text-caption text-muted-foreground' },
        seriesMeta.map((s, idx) =>
          h('span', { key: `${s.name}-${idx}`, class: 'inline-flex items-center gap-1.5' }, [
            h('span', {
              'aria-hidden': 'true',
              class: 'size-2 shrink-0 rounded-full',
              style: { backgroundColor: s.palette.solid },
            }),
            h('span', null, renderScriptText(s.name)),
          ]),
        ),
      )
    : null

  return h('div', { 'data-genui-barlist': '', class: 'w-full space-y-3' }, [
    renderBlockHeader(props.title, props.subtitle),
    legendNode,
    h(
      'div',
      { class: 'space-y-3' },
      normalized.map((row, rowIdx) => {
        const barRows = row.values.map((val, sIdx) => {
          const positiveVal = Math.max(0, val)
          const pct = Math.min(100, (positiveVal / resolvedMax) * 100)
          const palette = row.isMulti
            ? (seriesMeta[sIdx]?.palette ?? resolveAccentPalette(row.tone, BAR_SERIES_TONES[sIdx % BAR_SERIES_TONES.length]))
            : resolveAccentPalette(row.tone, 'blue')
          const readout = row.isMulti
            ? (row.valueLabels[sIdx] ?? formatChartValue(val, unitStr, inferredMinDecimals))
            : (row.singleValueLabel ?? formatChartValue(val, unitStr, inferredMinDecimals))
          const seriesName = row.isMulti ? seriesMeta[sIdx]?.name : undefined

          return h(
            'div',
            { key: sIdx, class: 'flex items-center justify-between gap-4' },
            [
              h('div', { class: 'flex min-w-0 flex-1 items-center' }, [
                h('div', {
                  'data-genui-bar': '',
                  title: seriesName ? `${seriesName}: ${readout}` : readout,
                  class: [
                    'h-3.5 rounded-sm transition-[width] duration-200',
                    positiveVal > 0 ? 'min-w-1.5' : 'w-0.5 opacity-40',
                  ],
                  style: {
                    ...(positiveVal > 0 ? { width: `${pct}%` } : {}),
                    backgroundColor: palette.solid,
                  },
                }),
              ]),
              h(
                'span',
                {
                  'data-genui-tier': 'medium',
                  class: 'shrink-0 text-body font-medium tabular-nums text-foreground',
                },
                () => readout,
              ),
            ],
          )
        })

        return h('div', { key: `${row.label}-${rowIdx}`, class: 'space-y-1.5' }, [
          h('div', { class: 'flex flex-wrap items-baseline justify-between gap-2' }, [
            h(
              'span',
              { 'data-genui-tier': 'medium', class: 'text-control font-medium leading-snug text-foreground' },
              renderScriptText(row.label),
            ),
            row.sub ? h('span', { class: 'text-caption text-muted-foreground' }, renderScriptText(row.sub)) : null,
          ]),
          h('div', { class: 'space-y-1.5' }, barRows),
        ])
      }),
    ),
    renderBlockFootnote(props.footnote),
  ])
}

export interface SegmentedBarItemInput {
  label?: unknown
  value?: unknown
  valueLabel?: unknown
  tone?: unknown
}

export const GenUiSegmentedBar = defineComponent({
  name: 'GenUiSegmentedBar',
  props: {
    title: { type: [String, Number] as PropType<string | number>, default: undefined },
    subtitle: { type: [String, Number] as PropType<string | number>, default: undefined },
    items: { type: Array as PropType<SegmentedBarItemInput[]>, default: () => [] },
    total: { type: [Number, String] as PropType<number | string>, default: undefined },
    unit: { type: [String, Number] as PropType<string | number>, default: undefined },
    showPercent: { type: [Boolean, String] as PropType<boolean | string>, default: undefined },
    footnote: { type: [String, Number] as PropType<string | number>, default: undefined },
  },
  setup(p) {
    const hoveredIdx = ref<number | null>(null)

    return () => {
      const rawItems = Array.isArray(p.items)
        ? p.items.filter(item => Boolean(item && typeof item === 'object'))
        : []
      if (rawItems.length === 0) return null

      const unitStr = p.unit != null ? String(p.unit) : undefined
      const parsed = rawItems.map((item, idx) => {
        const val = Math.max(0, toSafeFiniteNumber(item.value, 0))
        const palette = resolveAccentPalette(item.tone, SEGMENT_TONES[idx % SEGMENT_TONES.length])
        return {
          idx,
          label: String(item.label ?? ''),
          value: val,
          readout: item.valueLabel != null ? String(item.valueLabel) : formatChartValue(val, unitStr),
          palette,
        }
      })

      const sum = parsed.reduce((acc, item) => acc + item.value, 0)
      const explicitTotal = toOptionalPositiveNumber(p.total) ?? 0
      const denom = Math.max(sum, explicitTotal)
      const displayPercent = p.showPercent !== false && p.showPercent !== 'false' && unitStr?.trim() !== '%'
      const activeHover = hoveredIdx.value !== null && denom > 0 && (parsed[hoveredIdx.value]?.value ?? 0) > 0
        ? hoveredIdx.value
        : null

      return h('div', { 'data-genui-segmented-bar': '', class: 'w-full space-y-3' }, [
        renderBlockHeader(p.title, p.subtitle),
        h(
          'div',
          {
            'data-genui-segmented-strip': '',
            class: 'flex h-3.5 w-full gap-0.5 overflow-hidden rounded-sm bg-muted',
          },
          parsed
            .filter(item => item.value > 0 && denom > 0)
            .map((item) => {
              const pct = denom > 0 ? Math.min(100, (item.value / denom) * 100) : 0
              const dimmed = activeHover !== null && activeHover !== item.idx
              return h('div', {
                key: item.idx,
                'data-genui-segment': '',
                title: `${item.label}: ${item.readout}`,
                class: ['h-full min-w-1 transition-opacity duration-150', dimmed ? 'opacity-40' : ''],
                style: {
                  width: `${pct}%`,
                  backgroundColor: item.palette.solid,
                },
                onMouseenter: () => { hoveredIdx.value = item.idx },
                onMouseleave: () => { hoveredIdx.value = null },
              })
            }),
        ),
        h(
          'div',
          { class: 'space-y-2' },
          parsed.map((item) => {
            const pct = denom > 0 ? Math.round((item.value / denom) * 100) : 0
            const dimmed = activeHover !== null && activeHover !== item.idx
            return h(
              'div',
              {
                key: item.idx,
                'data-genui-segment-row': '',
                class: ['flex items-center justify-between gap-3 text-body transition-opacity duration-150', dimmed ? 'opacity-40' : ''],
                onMouseenter: () => { hoveredIdx.value = item.value > 0 ? item.idx : null },
                onMouseleave: () => { hoveredIdx.value = null },
              },
              [
                h('div', { class: 'flex min-w-0 items-center gap-2' }, [
                  h('span', {
                    'aria-hidden': 'true',
                    class: 'size-2 shrink-0 rounded-full',
                    style: { backgroundColor: item.palette.solid },
                  }),
                  h('span', { class: 'truncate text-foreground' }, renderScriptText(item.label)),
                ]),
                h('div', { class: 'flex shrink-0 items-baseline gap-2.5 tabular-nums' }, [
                  displayPercent
                    ? h('span', { class: 'text-caption text-muted-foreground' }, `${pct}%`)
                    : null,
                  h('span', { 'data-genui-tier': 'medium', class: 'font-medium text-foreground' }, renderScriptText(item.readout)),
                ]),
              ],
            )
          }),
        ),
        renderBlockFootnote(p.footnote),
      ])
    }
  },
})

export interface StatusListRenderProps {
  title?: unknown
  subtitle?: unknown
  items?: Array<{
    label?: unknown
    value?: unknown
    sub?: unknown
    meta?: unknown
    status?: unknown
  }>
  divided?: unknown
  footnote?: unknown
}

function resolveStatusVisual(status: unknown): { icon: typeof CircleCheckBig | null, color: string } {
  switch (status) {
    case 'ok':
      return { icon: CircleCheckBig, color: 'var(--accent-green)' }
    case 'warn':
      return { icon: TriangleAlert, color: 'var(--accent-orange)' }
    case 'error':
      return { icon: CircleX, color: 'var(--accent-red)' }
    case 'info':
      return { icon: Info, color: 'var(--accent-blue)' }
    default:
      return { icon: null, color: 'var(--foreground)' }
  }
}

export function renderStatusList(props: StatusListRenderProps): VNode | null {
  const rawItems = Array.isArray(props.items)
    ? props.items.filter(item => Boolean(item && typeof item === 'object'))
    : []
  if (rawItems.length === 0) return null

  const divided = props.divided !== false && props.divided !== 'false'

  return h('div', { 'data-genui-status-list': '', class: 'w-full space-y-2.5' }, [
    renderBlockHeader(props.title, props.subtitle),
    h(
      'div',
      { class: divided ? 'divide-y divide-border-soft' : 'space-y-1.5' },
      rawItems.map((item, idx) => {
        const statusStr = typeof item.status === 'string' ? item.status : undefined
        const visual = resolveStatusVisual(statusStr)
        const label = String(item.label ?? '')
        const valueStr = item.value == null ? '—' : String(item.value)
        const sub = item.sub != null && String(item.sub).length > 0 ? String(item.sub) : undefined
        const meta = item.meta != null && String(item.meta).length > 0 ? String(item.meta) : undefined

        return h(
          'div',
          {
            key: `${label}-${idx}`,
            'data-genui-status-row': '',
            'data-status': statusStr ?? 'neutral',
            class: ['flex items-center justify-between gap-4', divided ? 'py-2 first:pt-0 last:pb-0' : 'py-0.5'],
          },
          [
            h('div', { class: 'flex min-w-0 items-start gap-2.5' }, [
              visual.icon
                ? h(visual.icon, {
                    'aria-hidden': 'true',
                    class: 'mt-0.5 size-4 shrink-0',
                    style: { color: visual.color },
                  })
                : null,
              h('div', { class: 'min-w-0' }, [
                h(
                  'div',
                  { 'data-genui-tier': 'medium', class: 'text-control font-medium leading-snug text-foreground' },
                  renderScriptText(label),
                ),
                sub ? h('div', { class: 'text-caption text-muted-foreground' }, renderScriptText(sub)) : null,
              ]),
            ]),
            h('div', { class: 'flex shrink-0 items-baseline gap-2.5 tabular-nums' }, [
              meta ? h('span', { class: 'text-caption text-muted-foreground' }, renderScriptText(meta)) : null,
              h(
                'span',
                {
                  'data-genui-tier': 'medium',
                  class: 'text-control font-medium',
                  style: { color: visual.color },
                },
                renderScriptText(valueStr),
              ),
            ]),
          ],
        )
      }),
    ),
    renderBlockFootnote(props.footnote),
  ])
}

export interface StepsRenderProps {
  title?: unknown
  subtitle?: unknown
  items?: Array<{
    title?: unknown
    description?: unknown
    badge?: unknown
    status?: unknown
  }>
}

export function renderSteps(props: StepsRenderProps): VNode | null {
  const rawItems = Array.isArray(props.items)
    ? props.items.filter(item => Boolean(item && typeof item === 'object'))
    : []
  if (rawItems.length === 0) return null

  return h('div', { 'data-genui-steps': '', class: 'w-full space-y-3' }, [
    renderBlockHeader(props.title, props.subtitle),
    h(
      'ol',
      { class: 'm-0 list-none p-0' },
      rawItems.map((item, idx) => {
        const isLast = idx === rawItems.length - 1
        const status = item.status === 'done' || item.status === 'current' || item.status === 'warn'
          ? item.status
          : 'upcoming'
        const title = String(item.title ?? '')
        const description = item.description != null && String(item.description).length > 0 ? String(item.description) : undefined
        const badge = item.badge != null && String(item.badge).length > 0 ? String(item.badge) : undefined

        let markerStyle: Record<string, string> | undefined
        let markerClass = 'flex size-6 shrink-0 items-center justify-center rounded-full text-caption font-semibold tabular-nums'
        let markerChild: VNodeChild = String(idx + 1)

        if (status === 'done') {
          markerStyle = {
            backgroundColor: 'var(--accent-green-soft)',
            color: 'var(--accent-green)',
            border: '1px solid var(--accent-green-border)',
          }
          markerChild = h(Check, { 'aria-hidden': 'true', class: 'size-3.5' })
        }
        else if (status === 'current') {
          markerStyle = {
            backgroundColor: 'var(--accent-blue-soft)',
            color: 'var(--accent-blue)',
            border: '1px solid var(--accent-blue-border)',
          }
        }
        else if (status === 'warn') {
          markerStyle = {
            backgroundColor: 'var(--accent-orange-soft)',
            color: 'var(--accent-orange)',
            border: '1px solid var(--accent-orange-border)',
          }
          markerChild = h(TriangleAlert, { 'aria-hidden': 'true', class: 'size-3.5' })
        }
        else {
          markerClass += ' border border-border-soft bg-muted text-muted-foreground'
        }

        return h('li', { key: `${title}-${idx}`, 'data-genui-step': '', 'data-status': status, class: 'flex gap-3.5' }, [
          h('div', { class: 'flex flex-col items-center' }, [
            h('span', { class: markerClass, style: markerStyle }, [markerChild]),
            !isLast ? h('span', { 'aria-hidden': 'true', class: 'my-1 min-h-3 w-px flex-1 bg-border-soft' }) : null,
          ]),
          h('div', { class: ['min-w-0 flex-1', isLast ? 'pb-0' : 'pb-4'] }, [
            h('div', { class: 'flex flex-wrap items-center gap-2' }, [
              h(
                'span',
                { 'data-genui-tier': 'medium', class: 'text-control font-medium leading-snug text-foreground' },
                renderScriptText(title),
              ),
              badge ? h(Badge, { variant: 'secondary' }, () => badge) : null,
            ]),
            description
              ? h('p', { class: 'mt-1 text-body leading-relaxed text-muted-foreground' }, renderScriptText(description))
              : null,
          ]),
        ])
      }),
    ),
  ])
}
