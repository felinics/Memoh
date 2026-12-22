import type { EChartsCoreOption } from 'echarts/core'
import type {
  ChartLegendPosition,
  ChartType,
  DataChartOptionInput,
  MemohChartTheme,
} from './types'

let sharedColorCanvas: CanvasRenderingContext2D | null | undefined

function getSharedColorCanvas(): CanvasRenderingContext2D | null {
  if (sharedColorCanvas !== undefined) return sharedColorCanvas
  if (typeof document === 'undefined') return null
  sharedColorCanvas = document
    .createElement('canvas')
    .getContext('2d', { willReadFrequently: true })
  return sharedColorCanvas
}

/**
 * Rasterizes a resolved CSS color string through a 1x1 canvas pixel to produce
 * concrete `rgb()` / `rgba()` bytes so ECharts zrender emphasis helpers work
 * reliably with CSS Color 4 (`oklch(...)`) tokens.
 */
export function rasterizeCanvasColor(
  resolved: string,
  canvas: CanvasRenderingContext2D | null = getSharedColorCanvas(),
): string {
  if (!resolved || !canvas) return resolved
  try {
    canvas.clearRect(0, 0, 1, 1)
    canvas.fillStyle = 'black'
    canvas.fillStyle = resolved
    canvas.fillRect(0, 0, 1, 1)
    const [r = 0, g = 0, b = 0, a = 255] = canvas.getImageData(0, 0, 1, 1).data
    return a === 255 ? `rgb(${r}, ${g}, ${b})` : `rgba(${r}, ${g}, ${b}, ${(a / 255).toFixed(3)})`
  } catch {
    return resolved
  }
}

function withRgbAlpha(rgbColor: string, alpha: number): string {
  const match = rgbColor.match(/rgba?\(\s*([\d.]+)\s*,\s*([\d.]+)\s*,\s*([\d.]+)/i)
  if (!match) return rgbColor
  return `rgba(${match[1]}, ${match[2]}, ${match[3]}, ${alpha})`
}

export function readMemohChartTheme(): MemohChartTheme {
  const style = typeof document !== 'undefined' ? getComputedStyle(document.body) : null
  function color(token: string, fallback: string): string {
    const value = style?.getPropertyValue(token).trim()
    return value ? rasterizeCanvasColor(value) : fallback
  }

  const fontFamily = style?.fontFamily || 'inherit'
  const bar = color('--ink', 'CanvasText')
  const barMuted = color('--ink-3', 'GrayText')
  const secondary = color('--ink-2', 'CanvasText')
  const line = color('--line', 'CanvasText')
  const surface = color('--surface', 'Canvas')

  return {
    bar,
    barMuted,
    text: barMuted,
    line,
    surface,
    series: [bar, barMuted, secondary, line],
    pie: [bar, barMuted, line],
    fontFamily,
  }
}

export function escapeTooltipHtml(raw: string): string {
  return raw
    .replaceAll('&', '&amp;')
    .replaceAll('<', '&lt;')
    .replaceAll('>', '&gt;')
    .replaceAll('"', '&quot;')
    .replaceAll('\'', '&#39;')
}

export function buildChartTooltipSurface(fontFamily: string) {
  return {
    backgroundColor: 'transparent',
    borderWidth: 0,
    padding: 0,
    extraCssText: [
      'background: var(--raised)',
      'color: var(--ink)',
      'border: 1px solid var(--menu-border, var(--line))',
      'border-radius: 10px',
      'box-shadow: var(--menu-shadow)',
      'padding: 10px 12px',
      `font-family: ${fontFamily}`,
    ].join('; '),
  }
}

interface AxisTooltipParam {
  seriesName?: string
  value?: number
  color?: string
  axisValueLabel?: string
}

interface ItemTooltipParam {
  name?: string
  value?: number
  percent?: number
}

function buildAxisTooltipFormatter(formatValue: (v: number) => string) {
  return (params: AxisTooltipParam[] | AxisTooltipParam): string => {
    const list = Array.isArray(params) ? params : [params]
    const head = escapeTooltipHtml(String(list[0]?.axisValueLabel ?? ''))
    const rows = list
      .map((p) => {
        const val = escapeTooltipHtml(formatValue(typeof p.value === 'number' ? p.value : 0))
        const name = escapeTooltipHtml(String(p.seriesName ?? ''))
        const dotColor = typeof p.color === 'string' && p.color ? p.color : 'var(--ink-3)'
        const dot = `<span style="display:inline-block;width:6px;height:6px;border-radius:9999px;margin-right:7px;background:${dotColor};"></span>`
        return (
          '<div style="display:flex;align-items:center;justify-content:space-between;gap:24px;line-height:1.7;">'
          + `<span style="color:var(--ink-3);">${dot}${name}</span>`
          + `<span style="color:var(--ink);font-weight:500;font-variant-numeric:tabular-nums;">${val}</span></div>`
        )
      })
      .join('')
    return (
      '<div style="font-size:12.5px;line-height:1.45;min-width:140px;">'
      + `<div style="color:var(--ink-3);margin-bottom:3px;">${head}</div>${rows}</div>`
    )
  }
}

function buildItemTooltipFormatter(formatValue: (v: number) => string, valueLabel?: string) {
  return (params: ItemTooltipParam): string => {
    const title = escapeTooltipHtml(String(params.name ?? ''))
    const val = escapeTooltipHtml(formatValue(typeof params.value === 'number' ? params.value : 0))
    const pct = typeof params.percent === 'number' ? ` (${params.percent}%)` : ''
    const labelHtml = valueLabel
      ? `<span style="color:var(--ink-3);">${escapeTooltipHtml(valueLabel)}</span>`
      : ''
    return (
      '<div style="font-size:12.5px;line-height:1.45;min-width:140px;">'
      + `<div style="color:var(--ink);font-weight:500;margin-bottom:3px;">${title}</div>`
      + '<div style="display:flex;align-items:center;justify-content:space-between;gap:24px;line-height:1.7;">'
      + `${labelHtml}<span style="color:var(--ink);font-weight:500;font-variant-numeric:tabular-nums;">${val}${pct}</span></div></div>`
    )
  }
}

function defaultFormatNumber(value: number): string {
  return new Intl.NumberFormat(undefined, { maximumFractionDigits: 2 }).format(value)
}

function resolveLegendPosition(
  requested: ChartLegendPosition | undefined,
  type: ChartType,
  seriesCount: number,
): Exclude<ChartLegendPosition, 'auto'> {
  if (requested && requested !== 'auto') return requested
  if (type === 'pie') return 'right'
  return seriesCount > 1 ? 'bottom' : 'none'
}

function buildLegendConfig(
  position: Exclude<ChartLegendPosition, 'auto'>,
  names: readonly string[],
  theme: MemohChartTheme,
) {
  if (position === 'none') return undefined

  const base = {
    icon: 'roundRect' as const,
    itemWidth: 8,
    itemHeight: 8,
    textStyle: {
      color: theme.text,
      fontFamily: theme.fontFamily,
      fontSize: 11,
    },
  }

  if (position === 'right') {
    return {
      ...base,
      orient: 'vertical' as const,
      right: 8,
      top: 'middle' as const,
      textStyle: {
        ...base.textStyle,
        overflow: 'truncate' as const,
        width: 130,
      },
    }
  }

  if (position === 'top') {
    return {
      ...base,
      type: names.length > 6 ? ('scroll' as const) : ('plain' as const),
      top: 0,
      left: 'center' as const,
    }
  }

  return {
    ...base,
    type: names.length > 6 ? ('scroll' as const) : ('plain' as const),
    bottom: 0,
    left: 'center' as const,
  }
}

export function buildChartOption(
  input: DataChartOptionInput,
  theme: MemohChartTheme,
): EChartsCoreOption {
  const formatValue = input.valueFormatter ?? defaultFormatNumber
  const seriesList = input.series ?? []
  const legendPos = resolveLegendPosition(input.legend, input.type, seriesList.length)

  if (input.type === 'pie') {
    const items =
      input.pieItems
      ?? (seriesList[0]?.data ?? []).map((value, idx) => ({
        name: input.categories?.[idx] ?? String(idx + 1),
        value,
      }))

    const legend = buildLegendConfig(
      legendPos,
      items.map((item) => item.name),
      theme,
    )

    return {
      color: [...theme.pie],
      textStyle: { fontFamily: theme.fontFamily },
      tooltip: {
        trigger: 'item',
        ...buildChartTooltipSurface(theme.fontFamily),
        formatter: buildItemTooltipFormatter(formatValue, input.tooltipValueLabel),
      },
      ...(legend ? { legend } : {}),
      series: [
        {
          type: 'pie',
          radius: ['52%', '72%'],
          center:
            legendPos === 'right'
              ? ['36%', '50%']
              : ['50%', legendPos === 'bottom' ? '45%' : '50%'],
          avoidLabelOverlap: true,
          itemStyle: {
            borderRadius: 4,
            borderColor: theme.surface,
            borderWidth: 2,
          },
          label: { show: false },
          emphasis: { label: { show: false } },
          data: items.map((item) => ({ name: item.name, value: item.value })),
        },
      ],
    }
  }

  const isBar = input.type === 'bar'
  const isArea = input.type === 'area'
  const stacked = Boolean(input.stacked)
  const categories = [...(input.categories ?? [])]
  const legend = buildLegendConfig(
    legendPos,
    seriesList.map((s) => s.name),
    theme,
  )

  let autoScaleLine = false
  if (input.type === 'line' && input.yAxisMin === undefined) {
    let minVal = Infinity
    let maxVal = -Infinity
    let finiteCount = 0
    for (const s of seriesList) {
      for (const v of s.data) {
        if (!Number.isFinite(v)) continue
        finiteCount += 1
        if (v < minVal) minVal = v
        if (v > maxVal) maxVal = v
      }
    }
    if (finiteCount >= 2 && minVal > 0 && maxVal > minVal && (maxVal - minVal) / maxVal < 0.4) {
      autoScaleLine = true
    }
  }

  const gridTop = legendPos === 'top' ? 36 : 14
  const gridBottom = input.xAxisLabelRotate ? 64 : legendPos === 'bottom' ? 40 : 24

  const series = seriesList.map((s, idx) => {
    const color = theme.series[idx % theme.series.length] ?? theme.bar
    if (isBar) {
      const isTopCap = !stacked || idx === seriesList.length - 1
      return {
        name: s.name,
        type: 'bar' as const,
        ...(stacked ? { stack: 'total' } : { barMaxWidth: 32 }),
        itemStyle: {
          color,
          ...(isTopCap ? { borderRadius: [3, 3, 0, 0] as [number, number, number, number] } : {}),
        },
        data: [...s.data],
      }
    }

    return {
      name: s.name,
      type: 'line' as const,
      smooth: input.smooth ?? true,
      symbol: input.showSymbol ? ('circle' as const) : ('none' as const),
      symbolSize: 5,
      lineStyle: { color, width: 2 },
      itemStyle: { color },
      ...(isArea
        ? {
            areaStyle: {
              color: {
                type: 'linear' as const,
                x: 0,
                y: 0,
                x2: 0,
                y2: 1,
                colorStops: [
                  { offset: 0, color: withRgbAlpha(color, 0.16) },
                  { offset: 1, color: withRgbAlpha(color, 0.01) },
                ],
              },
            },
          }
        : {}),
      data: [...s.data],
    }
  })

  return {
    textStyle: { fontFamily: theme.fontFamily },
    tooltip: {
      trigger: 'axis',
      ...buildChartTooltipSurface(theme.fontFamily),
      ...(isBar
        ? {
            axisPointer: {
              type: 'shadow',
              shadowStyle: { color: withRgbAlpha(theme.barMuted, 0.12) },
            },
          }
        : {}),
      formatter: buildAxisTooltipFormatter(formatValue),
    },
    ...(legend ? { legend } : {}),
    grid: {
      left: 8,
      right: 8,
      top: gridTop,
      bottom: gridBottom,
      containLabel: true,
    },
    xAxis: {
      type: 'category',
      data: categories,
      axisTick: { show: false },
      axisLine: { lineStyle: { color: theme.line } },
      axisLabel: {
        color: theme.text,
        fontFamily: theme.fontFamily,
        fontSize: 10,
        ...(input.xAxisLabelRotate ? { rotate: input.xAxisLabelRotate } : {}),
        ...(input.xAxisLabelFormatter ? { formatter: input.xAxisLabelFormatter } : {}),
      },
    },
    yAxis: {
      type: 'value',
      ...(input.yAxisMin !== undefined ? { min: input.yAxisMin } : {}),
      ...(input.yAxisMax !== undefined ? { max: input.yAxisMax } : {}),
      ...(autoScaleLine ? { scale: true } : {}),
      axisLine: { show: false },
      splitLine: { lineStyle: { color: theme.line } },
      axisLabel: {
        color: theme.text,
        fontFamily: theme.fontFamily,
        fontSize: 10,
        formatter: input.yAxisLabelFormatter ?? formatValue,
      },
    },
    series,
  }
}
