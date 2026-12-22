/**
 * Pre-computes desktop ModelSelector menu width from actual item text so
 * long model names (+ effort label + trailing indicator) expand cleanly
 * instead of truncating prematurely at a fixed 264px width.
 */

export const MODEL_MENU_MIN_WIDTH_PX = 264
export const MODEL_MENU_MAX_WIDTH_PX = 420

// Matches packages/ui MenuContent (.menu-panel) + MenuItem / MenuSubmenuTrigger geometry:
// 2 * (1px border + 5px --menu-pad) = 12px outer panel chrome
const PANEL_CHROME_PX = 12
// px-2.5 on each side = 20px
const ROW_PADDING_X_PX = 20
// gap-1.5 between model display name and effort label
const EFFORT_GAP_PX = 6
// gap-2.5 (10px) + 14px Check / ChevronRight icon (reserved on all model rows so
// selecting the longest non-reasoning model never causes sudden truncation)
const INDICATOR_COLUMN_PX = 24
// Breathing room before the trailing indicator + subpixel/font-metric buffer
const ROW_BREATHING_PX = 16
const GROUP_LABEL_BREATHING_PX = 12

const ROW_FONT_SIZE_PX = 14
const GROUP_LABEL_FONT_SIZE_PX = 12.5

export interface ModelMenuWidthItem {
  readonly displayName: string
  readonly effortLabel?: string
}

export interface ComputeModelMenuWidthInput {
  readonly items: readonly ModelMenuWidthItem[]
  readonly groupLabels?: readonly string[]
  readonly minWidth?: number
  readonly maxWidth?: number
}

let cachedMeasureContext: CanvasRenderingContext2D | null | undefined

function getMeasureContext(): CanvasRenderingContext2D | null {
  if (cachedMeasureContext !== undefined) return cachedMeasureContext
  if (typeof document === 'undefined') return null
  const canvas = document.createElement('canvas')
  cachedMeasureContext = canvas.getContext('2d')
  return cachedMeasureContext
}

function resolveUiFontFamily(): string {
  if (typeof document === 'undefined' || typeof getComputedStyle !== 'function') {
    return 'system-ui, sans-serif'
  }
  const target = document.body ?? document.documentElement
  const family = target ? getComputedStyle(target).fontFamily.trim() : ''
  return family || 'system-ui, sans-serif'
}

function estimateTextWidthFallback(text: string, fontSizePx: number): number {
  let width = 0
  for (const ch of text) {
    width += ch.charCodeAt(0) > 0x2e7f ? fontSizePx : fontSizePx * 0.58
  }
  return width
}

function measureTextWidth(text: string, fontSizePx: number, fontFamily: string): number {
  if (!text) return 0
  const ctx = getMeasureContext()
  if (!ctx) return estimateTextWidthFallback(text, fontSizePx)
  ctx.font = `400 ${fontSizePx}px ${fontFamily}`
  return ctx.measureText(text).width
}

export function computeModelMenuWidth({
  items,
  groupLabels = [],
  minWidth = MODEL_MENU_MIN_WIDTH_PX,
  maxWidth = MODEL_MENU_MAX_WIDTH_PX,
}: ComputeModelMenuWidthInput): number {
  if (items.length === 0 && groupLabels.length === 0) return minWidth

  const fontFamily = resolveUiFontFamily()
  let requiredWidth = minWidth

  for (const item of items) {
    const nameWidth = measureTextWidth(item.displayName, ROW_FONT_SIZE_PX, fontFamily)
    const effortWidth = item.effortLabel
      ? EFFORT_GAP_PX + measureTextWidth(item.effortLabel, ROW_FONT_SIZE_PX, fontFamily)
      : 0
    const rowWidth =
      PANEL_CHROME_PX
      + ROW_PADDING_X_PX
      + nameWidth
      + effortWidth
      + INDICATOR_COLUMN_PX
      + ROW_BREATHING_PX
    if (rowWidth > requiredWidth) {
      requiredWidth = rowWidth
      if (requiredWidth >= maxWidth) return maxWidth
    }
  }

  for (const label of groupLabels) {
    if (!label) continue
    const labelWidth =
      PANEL_CHROME_PX
      + ROW_PADDING_X_PX
      + measureTextWidth(label, GROUP_LABEL_FONT_SIZE_PX, fontFamily)
      + GROUP_LABEL_BREATHING_PX
    if (labelWidth > requiredWidth) {
      requiredWidth = labelWidth
      if (requiredWidth >= maxWidth) return maxWidth
    }
  }

  return Math.min(maxWidth, Math.max(minWidth, Math.ceil(requiredWidth)))
}
