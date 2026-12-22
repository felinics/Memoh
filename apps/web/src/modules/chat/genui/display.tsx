import type { Components } from '@json-render/react'
import {
  Badge,
  type BadgeProps,
  CalloutBanner,
  MetricReadout,
  Progress,
  Separator,
  SurfaceCard,
  Table,
  TableBody,
  TableCell,
  TableFooter,
  TableHead,
  TableHeader,
  TableRow,
  cn,
} from '@memohai/ui'
import { Children, createContext, useContext, useId, type ReactNode } from 'react'
import { compileSafeSvgMarkup } from './svg-canvas'
import { DataChart } from '@/embeds/charts'
import type { GenerativeUiCatalog } from './catalog'
import { renderScriptText } from './script-text'

type DisplayComponents = Pick<
  Components<GenerativeUiCatalog>,
  'Card' | 'Stack' | 'Grid' | 'Separator' | 'Text' | 'Metric' | 'Badge' | 'Callout' | 'Progress' | 'Table' | 'Chart'
  | 'BarList' | 'SegmentedBar' | 'StatusList' | 'Steps' | 'Svg'
>

const InsideCard = createContext(false)

const tones = { blue: 'var(--accent)', emerald: 'var(--status-ok)', teal: 'var(--chart-3)', amber: 'var(--status-warning)', violet: 'var(--chart-1)', rose: 'var(--danger)', neutral: 'var(--ink-3)' }
function color(tone: keyof typeof tones | undefined, index: number) {
  return tone && Object.hasOwn(tones, tone) ? tones[tone] : `var(--chart-${index % 3 + 1})`
}

function DataBlock({ title, subtitle, footnote, children }: { title?: string; subtitle?: string; footnote?: string; children: ReactNode }) {
  return (
    <div className="w-full min-w-0 space-y-2 text-sm">
      <SectionTitle title={title} />
      {subtitle && <p className="text-ink-2">{renderScriptText(subtitle)}</p>}
      {children}
      <Footnote text={footnote} />
    </div>
  )
}

function mapBadgeVariant(tone?: string): BadgeProps['variant'] {
  switch (tone) {
    case 'success': return 'ok'
    case 'warning': return 'warning'
    case 'destructive': return 'danger'
    case 'info': return 'accent'
    case 'outline': return 'surface'
    default: return 'neutral'
  }
}

const PREFIX_CURRENCY_UNITS = new Set(['$', 'US$', 'HK$', 'NT$', '¥', '￥', 'CN¥', 'JP¥', '€', '£', '₩'])

export function formatChartValue(value: number, unit?: string): string {
  const safeVal = Number.isFinite(value) ? (Object.is(value, -0) ? 0 : value) : 0
  const trimmedUnit = unit?.trim()
  const formatted = new Intl.NumberFormat(undefined, { maximumFractionDigits: 2 }).format(
    trimmedUnit && PREFIX_CURRENCY_UNITS.has(trimmedUnit) ? Math.abs(safeVal) : safeVal,
  )
  if (!trimmedUnit) return formatted
  if (trimmedUnit === '%') return `${formatted}%`
  if (PREFIX_CURRENCY_UNITS.has(trimmedUnit)) return `${safeVal < 0 ? '-' : ''}${trimmedUnit}${formatted}`
  return `${formatted} ${trimmedUnit}`
}

const CHART_HEIGHTS = { sm: 180, md: 224, lg: 280 } as const
const STACK_GAPS = { sm: 'gap-2', md: 'gap-4', lg: 'gap-6' } as const
const GRID_COLS = {
  '1': 'grid-cols-1',
  '2': 'grid-cols-1 sm:grid-cols-2',
  '3': 'grid-cols-1 sm:grid-cols-3',
  '4': 'grid-cols-2 sm:grid-cols-4',
} as const

function SectionTitle({ title }: { title?: string }) {
  return title ? (
    <h4 data-genui-tier="medium" className="text-[14px] leading-snug font-medium text-ink">
      {renderScriptText(title, 'medium')}
    </h4>
  ) : null
}

function Footnote({ text }: { text?: string }) {
  return text ? <p className="text-[12px] text-ink-3">{renderScriptText(text)}</p> : null
}

export const displayComponents = {
  Card({ props, children, slots }) {
    const insideOuterCard = useContext(InsideCard)
    const titleTier = insideOuterCard ? 'medium' : 'heading'
    const content = (
      <>
        {(props.title || props.description || props.badge) && (
          <div className="flex items-start justify-between gap-3">
            <div className="min-w-0 space-y-1">
              {props.title && (
                <h3
                  data-genui-tier={titleTier}
                  className={cn(
                    'leading-snug text-ink',
                    insideOuterCard ? 'text-[14px] font-medium' : 'text-[16px] font-semibold',
                  )}
                >
                  {renderScriptText(props.title, titleTier)}
                </h3>
              )}
              {props.description && (
                <p className="text-[14px] text-ink-2">{renderScriptText(props.description)}</p>
              )}
            </div>
            {props.badge && <Badge variant={mapBadgeVariant(props.badgeTone)}>{String(props.badge)}</Badge>}
          </div>
        )}
        {Children.count(children) > 0 && <div className="min-w-0 space-y-5">{children}</div>}
        {Children.count(slots?.footer) > 0 && (
          <div className="mt-auto flex flex-wrap items-center justify-end gap-2 border-t border-line pt-4">
            {slots?.footer}
          </div>
        )}
      </>
    )
    if (insideOuterCard || props.bordered === false) {
      return <div className="w-full space-y-4">{content}</div>
    }
    return (
      <SurfaceCard padding="lg" className="flex h-full w-full min-w-0 flex-col gap-5">
        <InsideCard value>{content}</InsideCard>
      </SurfaceCard>
    )
  },

  Stack({ props, children }) {
    const isHorizontal = props.direction === 'horizontal'
    const align = { start: 'items-start', center: 'items-center', end: 'items-end', stretch: 'items-stretch' }[
      props.align ?? (isHorizontal ? 'center' : 'stretch')
    ] ?? 'items-stretch'
    const justify = { start: 'justify-start', center: 'justify-center', end: 'justify-end', between: 'justify-between' }[
      props.justify ?? 'start'
    ] ?? 'justify-start'

    return (
      <div
        className={cn(
          'flex min-w-0',
          isHorizontal ? 'flex-row' : 'flex-col',
          STACK_GAPS[props.gap ?? 'md'] ?? 'gap-4',
          align,
          justify,
          props.wrap && 'flex-wrap',
        )}
      >
        {children}
      </div>
    )
  },

  Grid: ({ props, children }) => (
    <div className={cn('grid w-full min-w-0 items-stretch gap-x-6 gap-y-4', GRID_COLS[props.columns ?? '2'] ?? GRID_COLS['2'])}>
      {children}
    </div>
  ),

  Separator({ props }) {
    const insideCard = useContext(InsideCard)
    if (props.orientation === 'vertical') return <Separator orientation="vertical" className="h-auto self-stretch" />
    return insideCard ? <Separator /> : <div aria-hidden="true" className="h-1" />
  },

  Text({ props }) {
    const content = String(props.text ?? '')
    const tone = props.muted ? 'text-ink-2' : 'text-ink'
    switch (props.variant) {
      case 'heading':
        return (
          <h3 data-genui-tier="heading" className={cn('text-[16px] leading-snug font-semibold', tone)}>
            {renderScriptText(content, 'heading')}
          </h3>
        )
      case 'subheading':
        return (
          <h4 data-genui-tier="medium" className={cn('text-[14px] leading-snug font-medium', tone)}>
            {renderScriptText(content, 'medium')}
          </h4>
        )
      case 'caption':
        return <p className={cn('text-[12px]', props.muted === false ? 'text-ink' : 'text-ink-3')}>{renderScriptText(content)}</p>
      case 'mono':
        return <p className={cn('font-mono text-[12px] tabular-nums', tone)}>{content}</p>
      default:
        return <p className={cn('text-[14px] leading-relaxed', tone)}>{renderScriptText(content)}</p>
    }
  },

  Metric: ({ props }) => (
    <MetricReadout
      label={String(props.label ?? '')}
      value={String(props.value ?? '')}
      sub={props.sub !== undefined ? String(props.sub) : undefined}
      statusDot={props.status === 'warn' ? 'warning' : props.status === 'error' ? 'danger' : props.status}
      framed={false}
    />
  ),

  // Read aliases used in early 1.5 history without advertising them to the model.
  Badge({ props }) {
    const label = props.label ?? ('text' in props ? props.text : '')
    return <Badge className="w-fit" variant={mapBadgeVariant(props.variant)}>{String(label ?? '')}</Badge>
  },

  Callout({ props }) {
    const insideCard = useContext(InsideCard)
    return (
      <CalloutBanner
        title={props.title !== undefined ? String(props.title) : undefined}
        description={props.description !== undefined ? String(props.description) : undefined}
        tone={props.tone === 'destructive' ? 'danger' : props.tone}
        className={insideCard || props.bare ? '[&>div]:border-0 [&>div]:bg-transparent [&>div]:p-0' : undefined}
      />
    )
  },

  Progress({ props }) {
    const rawNum = Number(props.value ?? 0)
    const max = 'max' in props ? Number(props.max) : 100
    const pct = Number.isFinite(max) && max > 0 ? rawNum / max * 100 : rawNum
    const clamped = Number.isFinite(pct) ? Math.max(0, Math.min(100, pct)) : 0
    const label = props.valueLabel ?? ('formattedValue' in props ? props.formattedValue : undefined)
    const readout = label != null ? String(label) : `${Math.round(clamped)}%`
    return (
      <div className="w-full space-y-1.5">
        {(props.label || label != null) && (
          <div className="flex items-center justify-between gap-2 text-[14px]">
            <span className="truncate text-ink-2">{renderScriptText(props.label)}</span>
            <span data-genui-tier="medium" className="shrink-0 font-medium text-ink tabular-nums">{readout}</span>
          </div>
        )}
        <Progress value={clamped} aria-label={props.label ?? readout} tone="ink" />
      </div>
    )
  },

  Table({ props }) {
    const insideCard = useContext(InsideCard)
    const columns = Array.isArray(props.columns)
      ? props.columns.filter(col => Boolean(col && typeof col === 'object' && typeof col.key === 'string'))
      : []
    if (columns.length === 0) return null
    const rows = Array.isArray(props.rows)
      ? props.rows.filter(row => Boolean(row && typeof row === 'object' && !Array.isArray(row)))
      : []
    const summary = props.summary && typeof props.summary === 'object' && !Array.isArray(props.summary) ? props.summary : undefined

    function cells(row: Record<string, unknown>, footer = false) {
      return columns.map(({ key, align }) => {
        const raw = Object.hasOwn(row, key) ? row[key] : undefined
        return (
          <TableCell
            key={key}
            align={align}
            numeric={align === 'right'}
            data-genui-tier={footer ? 'medium' : undefined}
            className={footer ? 'font-medium' : undefined}
          >
            {renderScriptText(raw ?? (footer ? '' : '—'), footer ? 'medium' : 'body')}
          </TableCell>
        )
      })
    }

    return (
      <div className="w-full min-w-0 space-y-2">
        <SectionTitle title={props.title} />
        <Table bordered={insideCard}>
          <TableHeader>
            <TableRow>
              {columns.map(({ key, align, label }) => (
                <TableHead key={key} align={align} className={!align || align === 'left' ? 'whitespace-normal' : undefined}>
                  {String(label ?? key)}
                </TableHead>
              ))}
            </TableRow>
          </TableHeader>
          <TableBody>
            {rows.map((row, i) => <TableRow key={i}>{cells(row)}</TableRow>)}
          </TableBody>
          {summary && <TableFooter><TableRow>{cells(summary, true)}</TableRow></TableFooter>}
        </Table>
        <Footnote text={props.footnote} />
      </div>
    )
  },

  BarList({ props }) {
    const rows = (props.items ?? []).map(item => ({ ...item, bars: item.values?.length ? item.values : [item.value ?? 0] }))
    const max = rows.reduce((n, row) => row.bars.reduce((a, b) => Math.max(a, b), n), 0)
    const limit = props.max && props.max > 0 ? props.max : max || 1
    if (props.sort === 'asc' || props.sort === 'desc') {
      const dir = props.sort === 'asc' ? 1 : -1
      rows.sort((a, b) => dir * ((a.bars[0] ?? 0) - (b.bars[0] ?? 0)))
    }
    return (
      <DataBlock title={props.title} subtitle={props.subtitle} footnote={props.footnote}>
        {rows.map((row, i) => (
          <div key={i}>
            {renderScriptText(row.label)} {row.sub && <small className="text-ink-2">{renderScriptText(row.sub)}</small>}
            {row.bars.map((value, j) => (
              <div key={j} className="flex items-center gap-2 text-xs tabular-nums">
                {props.series?.[j]?.name}
                <div className="flex-1 overflow-clip rounded-full bg-hover">
                  <div className="h-2 rounded-full" style={{ backgroundColor: color(props.series?.[j]?.tone ?? row.tone, j), width: `${Math.min(100, Math.max(0, value / limit * 100))}%` }} />
                </div>
                {row.valueLabels?.[j] ?? (j === 0 ? row.valueLabel : undefined) ?? formatChartValue(value, props.unit)}
              </div>
            ))}
          </div>
        ))}
      </DataBlock>
    )
  },

  SegmentedBar({ props }) {
    const items = props.items ?? []
    const sum = items.reduce((n, item) => n + Math.max(0, item.value), 0)
    const total = Math.max(props.total ?? 0, sum) || 1
    const percent = (value: number) => Math.max(0, value) / total * 100
    return (
      <DataBlock title={props.title} subtitle={props.subtitle} footnote={props.footnote}>
        <div className="flex h-3 overflow-clip rounded-full bg-hover" aria-hidden>
          {items.map((item, i) => <span key={i} style={{ width: `${percent(item.value)}%`, backgroundColor: color(item.tone, i) }} />)}
        </div>
        {items.map((item, i) => (
          <div key={i} className="flex items-center gap-2 tabular-nums">
            <span className="size-2 rounded-full" style={{ backgroundColor: color(item.tone, i) }} />
            <span className="flex-1">{renderScriptText(item.label)}</span>
            {item.valueLabel ?? formatChartValue(item.value, props.unit)}
            {props.showPercent !== false && <small>{Math.round(percent(item.value))}%</small>}
          </div>
        ))}
      </DataBlock>
    )
  },

  StatusList({ props }) {
    const status = { ok: 'bg-status-ok', warn: 'bg-status-warning', error: 'bg-danger', info: 'bg-accent', neutral: 'bg-ink-3' }
    return (
      <DataBlock title={props.title} subtitle={props.subtitle} footnote={props.footnote}>
        <ul className={cn(props.divided !== false && 'divide-y divide-line')}>
          {props.items?.map((item, i) => (
            <li key={i} className="flex items-center gap-2 py-2">
              <span className={cn('size-2 rounded-full', status[item.status ?? 'neutral'])} role="img" aria-label={item.status ?? 'neutral'} />
              <div className="flex-1">{renderScriptText(item.label)}{item.sub && <p className="text-xs text-ink-2">{renderScriptText(item.sub)}</p>}</div>
              <div className="text-right">{renderScriptText(String(item.value))}{item.meta && <p className="text-xs text-ink-2">{item.meta}</p>}</div>
            </li>
          ))}
        </ul>
      </DataBlock>
    )
  },

  Steps({ props }) {
    return (
      <DataBlock title={props.title} subtitle={props.subtitle}>
        <ol className="space-y-3">
          {props.items?.map((item, i) => (
            <li key={i} className="flex gap-2" aria-current={item.status === 'current' ? 'step' : undefined}>
              <span className={cn('grid size-5 shrink-0 place-items-center rounded-full bg-hover text-xs', item.status === 'current' && 'text-accent', item.status === 'warn' && 'text-status-warning', item.status === 'done' && 'text-status-ok')}>
                {item.status === 'done' ? '✓' : item.status === 'warn' ? '!' : i + 1}
              </span>
              <div className="flex-1">{renderScriptText(item.title)}{item.description && <p className="text-ink-2">{renderScriptText(item.description)}</p>}</div>
              {item.badge && <Badge variant="surface">{item.badge}</Badge>}
            </li>
          ))}
        </ol>
      </DataBlock>
    )
  },

  Svg({ props }) {
    const uid = `genui-svg-${useId().replace(/[^A-Za-z0-9_-]/g, '')}`
    const inside = useContext(InsideCard)
    const compiled = compileSafeSvgMarkup(props.code, props.viewBox, uid)
    if (!compiled) return null
    const { width, height, attr } = compiled.viewBox
    const maxWidth = props.maxWidth && props.maxWidth > 0 ? props.maxWidth : height > width ? Math.max(180, width * 1.05) : Math.max(280, width * 1.35)
    const content = (
      <DataBlock title={props.title} subtitle={props.subtitle} footnote={props.caption}>
        <svg
          viewBox={attr}
          role="img"
          aria-label={props.label || compiled.ariaLabel || props.title || 'Diagram'}
          strokeLinecap="round"
          strokeLinejoin="round"
          className="mx-auto block h-auto w-full [--foreground:var(--ink)] [--muted-foreground:var(--ink-3)] [--border-hairline:var(--line)] [--accent-blue:var(--accent)] [--accent-green:var(--status-ok)] [--accent-orange:var(--status-warning)] [--accent-red:var(--danger)] [--accent-purple:var(--chart-1)] [--accent-teal:var(--chart-3)]"
          style={{ maxWidth }}
        >
          <defs>
            <marker id={`${uid}-arrow`} viewBox="0 0 10 10" refX={8} refY={5} markerWidth={6} markerHeight={6} orient="auto-start-reverse">
              <path d="M 1.5 1.5 L 8.5 5 L 1.5 8.5" fill="none" stroke="context-stroke" strokeWidth={1.6} />
            </marker>
          </defs>
          {compiled.children}
        </svg>
        {props.legend?.length ? (
          <div className="flex flex-wrap justify-center gap-3 text-xs text-ink-2">
            {props.legend.map((item, i) => <span key={i}><span className="mr-1 inline-block size-2 rounded-full" style={{ backgroundColor: color(item.tone, i) }} />{renderScriptText(item.label)}</span>)}
          </div>
        ) : null}
      </DataBlock>
    )
    return props.framed && !inside ? <SurfaceCard padding="lg">{content}</SurfaceCard> : content
  },

  Chart({ props }) {
    const series = (Array.isArray(props.series) ? props.series : [])
      .filter(s => Boolean(s && typeof s === 'object'))
      .map(s => ({
        name: String(s.name ?? ''),
        data: Array.isArray(s.data) ? s.data.map(v => (Number.isFinite(Number(v)) ? Number(v) : 0)) : [],
      }))
    if (series.length === 0) return null
    const labels = props.xAxis ?? ('labels' in props ? props.labels : undefined)
    const categories = Array.isArray(labels) ? labels.map(v => String(v ?? '')) : []
    const kind = props.type ?? ('kind' in props ? props.kind : undefined)
    const unit = typeof props.unit === 'string' ? props.unit : undefined
    const formatter = (value: number) => formatChartValue(value, unit)

    return (
      <div className="w-full min-w-0 space-y-2">
        {(props.title || props.subtitle) && (
          <div className="space-y-0.5">
            <SectionTitle title={props.title} />
            {props.subtitle && <p className="text-[14px] text-ink-2">{renderScriptText(props.subtitle)}</p>}
          </div>
        )}
        <DataChart
          type={kind === 'line' || kind === 'area' || kind === 'pie' ? kind : 'bar'}
          categories={categories}
          series={series}
          stacked={Boolean(props.stacked)}
          height={CHART_HEIGHTS[props.height ?? 'md'] ?? CHART_HEIGHTS.md}
          yAxisMin={Number.isFinite(props.yAxisMin) ? props.yAxisMin : undefined}
          yAxisMax={Number.isFinite(props.yAxisMax) ? props.yAxisMax : undefined}
          yAxisLabelFormatter={unit ? formatter : undefined}
          valueFormatter={formatter}
        />
        <Footnote text={props.footnote} />
      </div>
    )
  },
} satisfies DisplayComponents
