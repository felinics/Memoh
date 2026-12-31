import { useEffect, useRef, useState } from 'react'
import * as echarts from 'echarts/core'
import { BarChart, GraphChart, LineChart, PieChart } from 'echarts/charts'
import {
  DataZoomComponent,
  GridComponent,
  LegendComponent,
  TitleComponent,
  TooltipComponent,
} from 'echarts/components'
import { CanvasRenderer } from 'echarts/renderers'
import { buildChartOption, readMemohChartTheme } from './theme'
import type { ChartClickParams, EChartsCanvasProps, EChartsCoreOption } from './types'

echarts.use([
  CanvasRenderer,
  BarChart,
  GraphChart,
  LineChart,
  PieChart,
  GridComponent,
  TooltipComponent,
  LegendComponent,
  TitleComponent,
  DataZoomComponent,
])

function useDocumentThemeRevision(): number {
  const [revision, setRevision] = useState(0)

  useEffect(() => {
    if (typeof document === 'undefined' || typeof MutationObserver === 'undefined') return
    const observer = new MutationObserver(() => {
      setRevision((prev) => prev + 1)
    })
    observer.observe(document.documentElement, {
      attributes: true,
      attributeFilter: ['class', 'data-color-scheme', 'data-theme'],
    })
    return () => {
      observer.disconnect()
    }
  }, [])

  return revision
}

export function EChartsCanvas({
  option,
  type = 'line',
  categories,
  series,
  pieItems,
  stacked = false,
  smooth = true,
  showSymbol = false,
  legend = 'auto',
  yAxisMin,
  yAxisMax,
  xAxisLabelRotate,
  xAxisLabelFormatter,
  yAxisLabelFormatter,
  valueFormatter,
  tooltipValueLabel,
  height = '18.75rem',
  className,
  notMerge = true,
  onChartClick,
}: EChartsCanvasProps) {
  const containerRef = useRef<HTMLDivElement | null>(null)
  const chartRef = useRef<echarts.ECharts | null>(null)
  const clickHandlerRef = useRef(onChartClick)
  const pendingOptionRef = useRef<{
    readonly option: EChartsCoreOption
    readonly notMerge: boolean
  } | null>(null)
  const themeRevision = useDocumentThemeRevision()

  useEffect(() => {
    clickHandlerRef.current = onChartClick
  })

  useEffect(() => {
    const container = containerRef.current
    if (!container) return

    const instance = echarts.init(container, undefined, { renderer: 'canvas' })
    chartRef.current = instance

    const handleClick = (params: unknown) => {
      if (!clickHandlerRef.current) return
      clickHandlerRef.current((params ?? {}) as ChartClickParams)
    }
    instance.on('click', handleClick)

    let wasCollapsed = container.clientWidth <= 0 || container.clientHeight <= 0
    let resizeObserver: ResizeObserver | null = null
    if (typeof ResizeObserver !== 'undefined') {
      resizeObserver = new ResizeObserver(([entry]) => {
        if (!entry || instance.isDisposed()) return
        // The first observation usually repeats the CSS pixel size measured by echarts.init.
        const width = Math.round(entry.contentRect.width)
        const height = Math.round(entry.contentRect.height)
        if (width <= 0 || height <= 0) {
          wasCollapsed = true
          return
        }
        if (wasCollapsed || width !== instance.getWidth() || height !== instance.getHeight()) {
          wasCollapsed = false
          instance.resize({ width, height })
        }
        const pending = pendingOptionRef.current
        if (pending) {
          pendingOptionRef.current = null
          instance.setOption(pending.option, { notMerge: pending.notMerge })
        }
      })
      resizeObserver.observe(container)
    }

    return () => {
      pendingOptionRef.current = null
      resizeObserver?.disconnect()
      instance.off('click', handleClick)
      instance.dispose()
      if (chartRef.current === instance) {
        chartRef.current = null
      }
    }
  }, [])

  useEffect(() => {
    const container = containerRef.current
    const instance = chartRef.current
    if (!container || !instance || instance.isDisposed()) return

    void themeRevision
    const theme = readMemohChartTheme()
    const resolvedOption: EChartsCoreOption =
      typeof option === 'function'
        ? option(theme)
        : option
          ?? buildChartOption(
            {
              type,
              categories,
              series,
              pieItems,
              stacked,
              smooth,
              showSymbol,
              legend,
              yAxisMin,
              yAxisMax,
              xAxisLabelRotate,
              xAxisLabelFormatter,
              yAxisLabelFormatter,
              valueFormatter,
              tooltipValueLabel,
            },
            theme,
          )

    const width = Math.round(container.clientWidth)
    const height = Math.round(container.clientHeight)
    if (typeof ResizeObserver !== 'undefined' && (width <= 0 || height <= 0)) {
      pendingOptionRef.current = { option: resolvedOption, notMerge }
      return
    }
    if (width > 0 && height > 0 && (instance.getWidth() <= 0 || instance.getHeight() <= 0)) {
      instance.resize({ width, height })
    }
    pendingOptionRef.current = null
    instance.setOption(resolvedOption, { notMerge })
  }, [
    categories,
    legend,
    notMerge,
    option,
    pieItems,
    series,
    showSymbol,
    smooth,
    stacked,
    themeRevision,
    tooltipValueLabel,
    type,
    valueFormatter,
    xAxisLabelFormatter,
    xAxisLabelRotate,
    yAxisLabelFormatter,
    yAxisMax,
    yAxisMin,
  ])

  const resolvedHeight = typeof height === 'number' ? `${height}px` : height

  return (
    <div
      ref={containerRef}
      className={className}
      style={{ width: '100%', height: resolvedHeight }}
    />
  )
}

export default EChartsCanvas
