import type { ReactNode } from 'react'
import { cn } from '../primitives/cn'

export interface TopOverlayHeaderProps {
  readonly leading?: ReactNode
  readonly center?: ReactNode
  readonly trailing?: ReactNode
  /** Reserve space on the leading edge for the pinned sidebar toggle when the sidebar is collapsed. */
  readonly reserveLeadingNav?: boolean
  /** Reserve space on the trailing edge for the pinned right-panel toggle when needed. */
  readonly reserveTrailingNav?: boolean
  readonly className?: string
}

/**
 * Unified 54px (48px mobile) three-column centered overlay header with a fade at the viewport edge
 * and zero bottom hairline. Equal minmax(0,1fr) outer tracks keep `center` aligned to canvas center.
 */
export function TopOverlayHeader({
  leading,
  center,
  trailing,
  reserveLeadingNav = false,
  reserveTrailingNav = false,
  className,
}: TopOverlayHeaderProps) {
  return (
    <header
      data-ime-fixed=""
      className={cn(
        'pointer-events-none absolute inset-x-0 top-0 z-20 grid h-[54px] grid-cols-[minmax(0,1fr)_auto_minmax(0,1fr)] items-center gap-2 px-2 max-md:h-[calc(var(--phone-bar-height,48px)+var(--safe-top))] max-md:pt-[var(--safe-top)]',
        className,
      )}
    >
      <div
        aria-hidden="true"
        className="pointer-events-none absolute inset-x-0 top-0 h-[calc(var(--safe-top,0px)+36px)] bg-[linear-gradient(to_bottom,var(--page)_var(--safe-top,0px),transparent_100%)] max-md:h-[calc(100%+12px)] max-md:bg-[linear-gradient(to_bottom,var(--page)_calc(100%-22px),transparent)]"
      />
      <div
        aria-hidden="true"
        data-desktop-drag-strip=""
        className="pointer-events-none absolute inset-0"
      />
      <div className="relative z-[1] flex min-w-0 items-center gap-2">
        {reserveLeadingNav && (
          <span
            aria-hidden="true"
            className="flex h-9 shrink-0 items-center"
          >
            <span className="h-9 w-[var(--desktop-header-leading-inset,var(--desktop-traffic-light-inset,0px))] shrink-0" />
            <span className="h-9 w-[var(--desktop-header-leading-nav,2.25rem)] shrink-0 [-webkit-app-region:no-drag]" />
          </span>
        )}
        {leading ? (
          <div className="pointer-events-auto flex min-w-0 items-center gap-2 [-webkit-app-region:no-drag]">
            {leading}
          </div>
        ) : null}
      </div>

      <div className="relative z-[1] flex min-w-0 items-center justify-center">
        {center ? (
          <div className="pointer-events-auto flex min-w-0 items-center justify-center [-webkit-app-region:no-drag]">
            {center}
          </div>
        ) : null}
      </div>

      <div className="relative z-[1] flex min-w-0 items-center justify-end gap-2">
        {trailing ? (
          <div className="pointer-events-auto flex min-w-0 items-center justify-end gap-2 [-webkit-app-region:no-drag]">
            {trailing}
          </div>
        ) : null}
        {reserveTrailingNav && (
          <span aria-hidden="true" className="h-9 w-9 shrink-0 [-webkit-app-region:no-drag]" />
        )}
      </div>
    </header>
  )
}
