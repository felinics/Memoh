// React adapter for apps/web/src/components/generative-ui/registry.ts at 31758ab9.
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
import { Children, createContext, useContext } from 'react'
import { DataChart } from '@/embeds/charts'
import type { GenerativeUiCatalog } from './catalog'
import { renderScriptText } from './script-text'

type DisplayComponents = Pick<
  Components<GenerativeUiCatalog>,
  'Card' | 'Stack' | 'Grid' | 'Separator' | 'Text' | 'Metric' | 'Badge' | 'Callout' | 'Progress' | 'Table' | 'Chart'
>

const InsideCard = createContext(false)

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
