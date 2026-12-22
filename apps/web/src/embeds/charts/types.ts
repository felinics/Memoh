import type { EChartsCoreOption } from 'echarts/core'

export type { EChartsCoreOption }

export type ChartType = 'bar' | 'line' | 'area' | 'pie'
export type ChartLegendPosition = 'auto' | 'top' | 'bottom' | 'right' | 'none'

export interface ChartSeries {
  readonly name: string
  readonly data: readonly number[]
}

export interface ChartPieItem {
  readonly name: string
  readonly value: number
}

export interface MemohChartTheme {
  readonly bar: string
  readonly barMuted: string
  readonly text: string
  readonly line: string
  readonly surface: string
  readonly series: readonly string[]
  readonly pie: readonly string[]
  readonly fontFamily: string
}

export interface ChartClickParams {
  readonly componentType?: string
  readonly seriesType?: string
  readonly seriesIndex?: number
  readonly seriesName?: string
  readonly name?: string
  readonly dataIndex?: number
  readonly data?: unknown
  readonly value?: unknown
  readonly color?: string
}

export interface DataChartOptionInput {
  readonly type: ChartType
  readonly categories?: readonly string[]
  readonly series?: readonly ChartSeries[]
  readonly pieItems?: readonly ChartPieItem[]
  readonly stacked?: boolean
  readonly smooth?: boolean
  readonly showSymbol?: boolean
  readonly legend?: ChartLegendPosition
  readonly yAxisMin?: number
  readonly yAxisMax?: number
  readonly xAxisLabelRotate?: number
  readonly xAxisLabelFormatter?: (label: string) => string
  readonly yAxisLabelFormatter?: (value: number) => string
  readonly valueFormatter?: (value: number) => string
  readonly tooltipValueLabel?: string
}

export interface EChartsCanvasProps {
  /** Raw ECharts option object, or a builder receiving the live theme. Takes precedence over declarative `type` props. */
  readonly option?: EChartsCoreOption | ((theme: MemohChartTheme) => EChartsCoreOption)
  /** Declarative 1.0 chart type (used when `option` is omitted). */
  readonly type?: ChartType
  readonly categories?: readonly string[]
  readonly series?: readonly ChartSeries[]
  readonly pieItems?: readonly ChartPieItem[]
  readonly stacked?: boolean
  readonly smooth?: boolean
  readonly showSymbol?: boolean
  readonly legend?: ChartLegendPosition
  readonly yAxisMin?: number
  readonly yAxisMax?: number
  readonly xAxisLabelRotate?: number
  readonly xAxisLabelFormatter?: (label: string) => string
  readonly yAxisLabelFormatter?: (value: number) => string
  readonly valueFormatter?: (value: number) => string
  readonly tooltipValueLabel?: string
  /** Chart height (`number` in px or CSS length string). Defaults to `'18.75rem'`. */
  readonly height?: string | number
  readonly className?: string
  readonly notMerge?: boolean
  readonly onChartClick?: (params: ChartClickParams) => void
}

export type DataChartProps = EChartsCanvasProps
