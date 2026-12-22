import type { ComponentPropsWithRef, ReactNode } from 'react'
import { cardFrame } from './card-frame'
import { cn } from './cn'
import { StatusDot, type StatusDotStatus } from './StatusDot'

const CARD_PADDING_CLASS = {
  none: 'p-0',
  sm: 'p-3',
  md: 'p-4',
  lg: 'p-5',
} as const

export interface SurfaceCardProps extends ComponentPropsWithRef<'div'> {
  /** Keep a visible 1px border in dark mode when nested inside another surface/dialog. */
  readonly bordered?: boolean
  readonly padding?: keyof typeof CARD_PADDING_CLASS
}

/**
 * Neutral card container matching 1.5 elevation rules: borderless color block in dark mode
 * (unless `bordered` is set) and crisp 1px hairline with zero shadow in light mode.
 */
export function SurfaceCard({
  bordered = false,
  padding = 'md',
  className,
  ref,
  ...rest
}: SurfaceCardProps) {
  return (
    <div
      ref={ref}
      data-slot="surface-card"
      className={cn(
        'text-ink',
        cardFrame(bordered),
        CARD_PADDING_CLASS[padding],
        className,
      )}
      {...rest}
    />
  )
}

export interface MetricReadoutProps {
  readonly label: ReactNode
  readonly value?: ReactNode
  readonly sub?: ReactNode
  /** When set, replaces the large numeric figure with a signal dot + status label. */
  readonly statusDot?: StatusDotStatus
  readonly pulse?: boolean
  /** Render inside a surface card frame (defaults to `true`). */
  readonly framed?: boolean
  readonly bordered?: boolean
  /** Enables narrow-pane responsive padding and typography inside `@container/pane`. */
  readonly compact?: boolean
  readonly className?: string
  readonly children?: ReactNode
}

/**
 * Single KPI metric cell with tabular numerals, optional status dot mode, and truncated limit line.
 * Caller owns the grid (`grid-cols-2 sm:grid-cols-4`); each tile keeps a consistent minimum height.
 */
export function MetricReadout({
  label,
  value,
  sub,
  statusDot,
  pulse = false,
  framed = true,
  bordered = false,
  compact = false,
  className,
  children,
}: MetricReadoutProps) {
  const displayValue = children ?? value

  return (
    <div
      data-slot="metric-readout"
      className={cn(
        'flex flex-col',
        framed &&
          (compact
            ? 'min-h-[68px] p-2.5 @[420px]/pane:min-h-[74px] @[420px]/pane:p-3.5'
            : 'min-h-[74px] p-3.5'),
        framed && cardFrame(bordered),
        className,
      )}
    >
      <p
        className={cn(
          'tracking-tight text-ink-3',
          compact
            ? 'text-[11.5px] leading-tight @[420px]/pane:truncate @[420px]/pane:text-[12px] @[420px]/pane:leading-snug'
            : 'truncate text-[12px] leading-snug',
        )}
      >
        {label}
      </p>

      {statusDot ? (
        <div className="mt-1.5 flex items-center gap-1.5">
          <StatusDot status={statusDot} size="xs" pulse={pulse} />
          <span
            className={cn(
              'truncate text-[14px] leading-none font-medium',
              statusDot === 'danger' ? 'text-danger' : 'text-ink',
            )}
          >
            {displayValue}
          </span>
        </div>
      ) : (
        <p
          className={cn(
            'truncate leading-snug font-semibold text-ink tabular-nums',
            compact
              ? 'mt-auto pt-1.5 text-[15.5px] @[420px]/pane:mt-1 @[420px]/pane:pt-0 @[420px]/pane:text-[18px]'
              : 'mt-1 text-[18px]',
          )}
        >
          {displayValue}
        </p>
      )}

      {sub !== undefined && sub !== null && sub !== '' && (
        <p
          className={cn(
            'truncate leading-snug text-ink-3 tabular-nums',
            compact
              ? 'mt-0.5 text-[11px] @[420px]/pane:mt-1 @[420px]/pane:text-[12px]'
              : 'mt-1 text-[12px]',
          )}
        >
          {sub}
        </p>
      )}
    </div>
  )
}
