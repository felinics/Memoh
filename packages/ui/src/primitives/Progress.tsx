import { Progress as BaseProgress } from '@base-ui/react/progress'
import type { ReactNode, Ref } from 'react'
import { cn } from './cn'

export type ProgressTone = 'accent' | 'ink' | 'ok' | 'warning' | 'danger'

const PROGRESS_TONE_CLASS: Record<ProgressTone, string> = {
  accent: 'bg-accent',
  ink: 'bg-ink',
  ok: 'bg-status-ok',
  warning: 'bg-status-warning',
  danger: 'bg-danger',
}

export interface ProgressProps {
  /** Current value (`0`..`max`), or `null` for indeterminate. */
  readonly value: number | null
  readonly max?: number
  readonly tone?: ProgressTone
  readonly size?: 'sm' | 'md'
  readonly 'aria-label'?: string
  readonly className?: string
  readonly indicatorClassName?: string
  readonly ref?: Ref<HTMLDivElement>
}

export function Progress({
  value,
  max = 100,
  tone = 'accent',
  size = 'sm',
  'aria-label': ariaLabel,
  className,
  indicatorClassName,
  ref,
}: ProgressProps) {
  const safeMax = max > 0 ? max : 100
  const clamped = value === null ? null : Math.max(0, Math.min(safeMax, value))
  const isIndeterminate = clamped === null
  const percent = isIndeterminate ? undefined : (clamped / safeMax) * 100

  return (
    <BaseProgress.Root
      ref={ref}
      value={clamped}
      max={safeMax}
      aria-label={ariaLabel}
      data-slot="progress"
      className={cn('w-full', className)}
    >
      <BaseProgress.Track
        className={cn(
          'relative w-full overflow-hidden rounded-full bg-switch-off',
          size === 'md' ? 'h-2' : 'h-1.5',
        )}
      >
        <BaseProgress.Indicator
          style={isIndeterminate ? undefined : { width: `${percent}%` }}
          className={cn(
            'h-full rounded-full',
            isIndeterminate
              ? 'ui-progress-indeterminate'
              : 'transition-[width] duration-300 ease-out motion-reduce:transition-none',
            PROGRESS_TONE_CLASS[tone],
            indicatorClassName,
          )}
        />
      </BaseProgress.Track>
    </BaseProgress.Root>
  )
}

export interface ResourceMeterProps {
  /** Included/quota usage percentage (`0`..`100`). */
  readonly usedPercent: number
  /** Overage tail percentage (`0`..`100`) rendered in warning tone on the trailing end. */
  readonly overagePercent?: number
  readonly label?: ReactNode
  readonly valueLabel?: ReactNode
  readonly overageLabel?: ReactNode
  readonly usedTone?: 'ink' | 'accent'
  readonly size?: 'sm' | 'md'
  readonly 'aria-label'?: string
  readonly className?: string
  readonly barClassName?: string
}

/**
 * Dual-segment resource meter (`used` + `overage`) for sandbox CPU/Disk/Memory and quota cards.
 */
export function ResourceMeter({
  usedPercent,
  overagePercent = 0,
  label,
  valueLabel,
  overageLabel,
  usedTone = 'ink',
  size = 'sm',
  'aria-label': ariaLabel,
  className,
  barClassName,
}: ResourceMeterProps) {
  const safeUsed = Math.max(0, Math.min(100, Number.isFinite(usedPercent) ? usedPercent : 0))
  const safeOverage = Math.max(
    0,
    Math.min(100 - safeUsed, Number.isFinite(overagePercent) ? overagePercent : 0),
  )

  return (
    <div data-slot="resource-meter" className={cn('w-full', className)}>
      {(label || valueLabel || overageLabel) && (
        <div className="mb-1.5 flex items-baseline justify-between gap-2 text-[13px] leading-snug">
          {label ? <span className="truncate text-ink-2">{label}</span> : <span />}
          {(valueLabel || overageLabel) && (
            <span className="shrink-0 font-medium text-ink tabular-nums">
              {valueLabel}
              {overageLabel && <span className="ml-1 text-status-warning">{overageLabel}</span>}
            </span>
          )}
        </div>
      )}

      <div
        role="progressbar"
        aria-label={ariaLabel}
        aria-valuemin={0}
        aria-valuemax={100}
        aria-valuenow={Math.round(safeUsed + safeOverage)}
        className={cn(
          'flex w-full overflow-hidden rounded-full bg-switch-off',
          size === 'md' ? 'h-2' : 'h-1.5',
          barClassName,
        )}
      >
        {safeUsed > 0 && (
          <div
            style={{ width: `${safeUsed}%` }}
            className={cn(
              'h-full transition-[width] duration-300 ease-out motion-reduce:transition-none',
              usedTone === 'accent' ? 'bg-accent' : 'bg-ink',
            )}
          />
        )}
        {safeOverage > 0 && (
          <div
            style={{ width: `${safeOverage}%` }}
            className="h-full bg-status-warning transition-[width] duration-300 ease-out motion-reduce:transition-none"
          />
        )}
      </div>
    </div>
  )
}
