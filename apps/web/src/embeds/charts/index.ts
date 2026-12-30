import { createElement, Suspense } from 'react'
import { lazyPanel } from '../lazy-panel'
import type { DataChartProps } from './types'

export type {
  ChartClickParams,
  ChartLegendPosition,
  ChartPieItem,
  ChartSeries,
  ChartType,
  DataChartOptionInput,
  DataChartProps,
  EChartsCanvasProps,
  EChartsCoreOption,
  MemohChartTheme,
} from './types'

export const LazyEChartsCanvas = lazyPanel<DataChartProps>(() =>
  import('./EChartsCanvas').then((mod) => ({ default: mod.EChartsCanvas })),
)

export const preloadDataChart = LazyEChartsCanvas.preload

function ChartSkeleton({
  height = '18.75rem',
  className,
}: {
  readonly height?: string | number
  readonly className?: string
}) {
  const resolvedHeight = typeof height === 'number' ? `${height}px` : height
  return createElement('div', {
    role: 'status',
    'aria-busy': 'true',
    className: className
      ? `animate-pulse rounded-xl bg-hover-soft ${className}`
      : 'animate-pulse rounded-xl bg-hover-soft',
    style: { width: '100%', height: resolvedHeight },
  })
}

export function DataChart(props: DataChartProps) {
  return createElement(
    Suspense,
    { fallback: createElement(ChartSkeleton, { height: props.height, className: props.className }) },
    createElement(LazyEChartsCanvas, props),
  )
}
