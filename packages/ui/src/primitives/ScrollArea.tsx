import { ScrollArea as BaseScrollArea } from '@base-ui/react/scroll-area'
import type { AriaRole, CSSProperties, ReactNode, Ref, UIEventHandler, WheelEventHandler } from 'react'
import { cn } from './cn'

export type ScrollAreaOverscroll = 'auto' | 'contain' | 'x' | 'y'

export interface ScrollAreaProps {
  readonly children: ReactNode
  readonly className?: string
  readonly viewportClassName?: string
  readonly contentClassName?: string
  readonly viewportRef?: Ref<HTMLDivElement>
  readonly viewportStyle?: CSSProperties
  readonly viewportId?: string
  readonly viewportRole?: AriaRole
  readonly orientation?: 'vertical' | 'horizontal' | 'both'
  /**
   * Controls overscroll chaining. Defaults to `'auto'` so nested or horizontal scroll areas
   * (code blocks, tables, tabs) never trap vertical wheel scrolling of ancestor viewports.
   */
  readonly overscroll?: ScrollAreaOverscroll
  readonly overflowEdgeThreshold?: BaseScrollArea.Root.Props['overflowEdgeThreshold']
  readonly onScroll?: UIEventHandler<HTMLDivElement>
  readonly onWheel?: WheelEventHandler<HTMLDivElement>
  /** Mark the viewport as a target scroll container for ?target= deep-link scrolling. */
  readonly targetScrollContainer?: boolean
  readonly 'data-slot'?: string
}

const VERTICAL_VIEWPORT_STYLE: CSSProperties = {
  overflow: 'hidden auto',
}

const HORIZONTAL_VIEWPORT_STYLE: CSSProperties = {
  overflow: 'auto hidden',
}

const VERTICAL_CONTENT_STYLE: CSSProperties = {
  minWidth: 0,
  width: '100%',
  maxWidth: '100%',
}

function resolveOverscrollClass(
  overscroll: ScrollAreaOverscroll,
  orientation: 'vertical' | 'horizontal' | 'both',
): string | undefined {
  if (overscroll === 'auto') return undefined
  if (orientation === 'horizontal') {
    // Never set overscroll-y-contain on horizontal-only scroll containers: Chromium blocks
    // vertical wheel scroll chaining to ancestor scroll containers when overscroll-y is contain.
    return overscroll === 'x' || overscroll === 'contain' ? 'overscroll-x-contain' : undefined
  }
  if (overscroll === 'y') return 'overscroll-y-contain'
  if (overscroll === 'x') return 'overscroll-x-contain'
  return 'overscroll-contain'
}

/**
 * Overlay thin scrollbar area built on Base UI ScrollArea.
 * Uses a flex column root so both fixed-height flex panes and shrink-wrapping `max-h-*` popups
 * scroll cleanly without exposing native OS scrollbars.
 */
export function ScrollArea({
  children,
  className,
  viewportClassName,
  contentClassName,
  viewportRef,
  viewportStyle,
  viewportId,
  viewportRole,
  orientation = 'vertical',
  overscroll = 'auto',
  overflowEdgeThreshold,
  onScroll,
  onWheel,
  targetScrollContainer = false,
  'data-slot': dataSlot,
}: ScrollAreaProps) {
  const showVertical = orientation === 'vertical' || orientation === 'both'
  const showHorizontal = orientation === 'horizontal' || orientation === 'both'

  const baseViewportStyle =
    orientation === 'vertical'
      ? VERTICAL_VIEWPORT_STYLE
      : orientation === 'horizontal'
        ? HORIZONTAL_VIEWPORT_STYLE
        : undefined
  const mergedViewportStyle =
    baseViewportStyle || viewportStyle
      ? { ...baseViewportStyle, ...viewportStyle }
      : undefined
  const overscrollClass = resolveOverscrollClass(overscroll, orientation)

  return (
    <BaseScrollArea.Root
      data-slot={dataSlot}
      overflowEdgeThreshold={overflowEdgeThreshold}
      className={cn('relative flex min-w-0 flex-col overflow-hidden', className)}
    >
      <BaseScrollArea.Viewport
        ref={viewportRef}
        id={viewportId}
        role={viewportRole}
        data-slot="scroll-area-viewport"
        onScroll={onScroll}
        onWheel={onWheel}
        style={mergedViewportStyle}
        data-target-scroll-container={targetScrollContainer ? 'true' : undefined}
        className={cn(
          'min-h-0 w-full max-w-full flex-1 outline-none',
          overscrollClass,
          viewportClassName,
        )}
      >
        <BaseScrollArea.Content
          style={orientation === 'vertical' ? VERTICAL_CONTENT_STYLE : undefined}
          className={cn(
            orientation === 'vertical' ? 'block w-full max-w-full min-w-0' : 'min-w-full',
            contentClassName,
          )}
        >
          {children}
        </BaseScrollArea.Content>
      </BaseScrollArea.Viewport>
      {showVertical && (
        <BaseScrollArea.Scrollbar
          orientation="vertical"
          data-slot="scroll-area-scrollbar"
          className="ui-scrollbar pointer-events-none flex w-2.5 touch-none px-[2px] py-1.5 select-none max-md:hidden data-[hovering]:pointer-events-auto data-[scrolling]:pointer-events-auto"
        >
          <BaseScrollArea.Thumb className="relative flex-1 rounded-full bg-ink/15 hover:bg-ink/28" />
        </BaseScrollArea.Scrollbar>
      )}
      {showHorizontal && (
        <BaseScrollArea.Scrollbar
          orientation="horizontal"
          data-slot="scroll-area-scrollbar"
          className="ui-scrollbar pointer-events-none flex h-2.5 touch-none px-1.5 py-[2px] select-none max-md:hidden data-[hovering]:pointer-events-auto data-[scrolling]:pointer-events-auto"
        >
          <BaseScrollArea.Thumb className="relative flex-1 rounded-full bg-ink/15 hover:bg-ink/28" />
        </BaseScrollArea.Scrollbar>
      )}
      {orientation === 'both' && <BaseScrollArea.Corner />}
    </BaseScrollArea.Root>
  )
}
