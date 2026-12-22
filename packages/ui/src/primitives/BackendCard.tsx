import { ChevronRight } from 'lucide-react'
import type { ComponentPropsWithRef, ReactNode } from 'react'
import { cardFrame } from './card-frame'
import { cn } from './cn'
import { Skeleton } from './Skeleton'
import { StatusDot, type StatusDotStatus } from './StatusDot'

export interface BackendCardProps {
  readonly name: ReactNode
  readonly subtitle?: ReactNode
  /** Leading brand logo or icon; an active `status` / `enabled` badge pins to its bottom-right corner. */
  readonly leading?: ReactNode
  /** Optional count / badge rendered ahead of the trailing chevron. */
  readonly count?: ReactNode
  /** Overrides the default trailing chevron (or pass `null` to omit). */
  readonly trailing?: ReactNode
  /** Shorthand for `status="ok"`. */
  readonly enabled?: boolean
  readonly status?: StatusDotStatus
  /** Keep a visible 1px border in dark mode when nested inside another surface/dialog. */
  readonly bordered?: boolean
  readonly disabled?: boolean
  readonly onClick?: () => void
  readonly className?: string
}

/**
 * Whole-card button tile for 2-column backend/provider/channel/agent galleries.
 */
export function BackendCard({
  name,
  subtitle,
  leading,
  count,
  trailing,
  enabled = false,
  status,
  bordered = false,
  disabled = false,
  onClick,
  className,
}: BackendCardProps) {
  const effectiveStatus = status ?? (enabled ? 'ok' : undefined)

  return (
    <button
      type="button"
      disabled={disabled}
      onClick={onClick}
      data-slot="backend-card"
      className={cn(
        'group/card flex w-full items-center gap-3 p-3.5 text-left outline-none hover:bg-hover-layer active:bg-press-layer focus-visible:ring-2 focus-visible:ring-accent disabled:pointer-events-none disabled:opacity-45',
        cardFrame(bordered),
        className,
      )}
    >
      {leading && (
        <span className="relative flex shrink-0 items-center justify-center">
          {leading}
          {effectiveStatus && (
            <StatusDot
              status={effectiveStatus}
              size="sm"
              className="absolute -right-0.5 -bottom-0.5 ring-2 ring-surface"
            />
          )}
        </span>
      )}

      <span className="min-w-0 flex-1">
        <span className="block truncate text-[14px] leading-snug font-medium text-ink">{name}</span>
        {subtitle && (
          <span className="mt-0.5 block truncate text-[12.5px] leading-snug text-ink-3">
            {subtitle}
          </span>
        )}
      </span>

      {count !== undefined && count !== null && (
        <span className="shrink-0 text-[12.5px] text-ink-3 tabular-nums">{count}</span>
      )}

      {trailing === undefined ? (
        <ChevronRight size={16} strokeWidth={1.65} className="shrink-0 text-ink-3" aria-hidden="true" />
      ) : (
        trailing
      )}
    </button>
  )
}

export type BackendCardGridProps = ComponentPropsWithRef<'div'>

export function BackendCardGrid({ className, ref, ...rest }: BackendCardGridProps) {
  return (
    <div className="@container/grid w-full">
      <div
        ref={ref}
        data-slot="backend-card-grid"
        className={cn('grid grid-cols-1 gap-3 @[460px]/grid:grid-cols-2', className)}
        {...rest}
      />
    </div>
  )
}

export interface BackendCardGridSkeletonProps {
  readonly count?: number
  readonly bordered?: boolean
  readonly className?: string
}

export function BackendCardGridSkeleton({
  count = 4,
  bordered = false,
  className,
}: BackendCardGridSkeletonProps) {
  return (
    <div className="@container/grid w-full">
      <div
        data-slot="backend-card-grid-skeleton"
        className={cn('grid grid-cols-1 gap-3 @[460px]/grid:grid-cols-2', className)}
      >
        {Array.from({ length: count }, (_, idx) => (
          <div
            key={idx}
            className={cn(
              'flex items-center gap-3 p-3.5',
              cardFrame(bordered),
            )}
          >
            <Skeleton className="size-9 shrink-0 rounded-full" />
            <div className="min-w-0 flex-1 space-y-1.5">
              <Skeleton className="h-4 w-2/5 rounded-md" />
              <Skeleton className="h-3 w-3/5 rounded-md" />
            </div>
          </div>
        ))}
      </div>
    </div>
  )
}

export interface ActionCardProps {
  readonly title: ReactNode
  readonly description?: ReactNode
  /** Bare leading icon (16px, never boxed inside an extra tile). */
  readonly icon?: ReactNode
  /** Overrides the default trailing forward chevron (e.g. ArrowUpRight for external links). */
  readonly trailing?: ReactNode
  readonly bordered?: boolean
  readonly disabled?: boolean
  readonly href?: string
  readonly target?: string
  readonly rel?: string
  readonly onClick?: () => void
  readonly className?: string
}

/**
 * Slim single-line action entry card: bare leading icon, title, optional single-line description,
 * and trailing forward chevron. Whole surface responds with instant neutral hover/press fill.
 */
export function ActionCard({
  title,
  description,
  icon,
  trailing,
  bordered = false,
  disabled = false,
  href,
  target,
  rel,
  onClick,
  className,
}: ActionCardProps) {
  const sharedClass = cn(
    'group/action flex min-h-12 w-full items-center gap-3 px-4 py-3 text-left outline-none hover:bg-hover-layer active:bg-press-layer focus-visible:ring-2 focus-visible:ring-accent',
    cardFrame(bordered),
    disabled && 'pointer-events-none opacity-45',
    className,
  )

  const content = (
    <>
      {icon && (
        <span className="flex shrink-0 items-center justify-center text-ink [&_svg]:size-4">
          {icon}
        </span>
      )}

      <span className="min-w-0 flex-1">
        <span className="block text-[14px] leading-snug font-medium text-ink">
          {title}
        </span>
        {description && (
          <span className="mt-0.5 block text-[12.5px] leading-snug font-normal text-ink-3">
            {description}
          </span>
        )}
      </span>

      {trailing === undefined ? (
        <ChevronRight size={16} strokeWidth={1.65} className="shrink-0 text-ink-3" aria-hidden="true" />
      ) : (
        trailing
      )}
    </>
  )

  if (href) {
    return (
      <a
        href={disabled ? undefined : href}
        target={target}
        rel={rel ?? (target === '_blank' ? 'noopener noreferrer' : undefined)}
        aria-disabled={disabled || undefined}
        onClick={onClick}
        data-slot="action-card"
        className={sharedClass}
      >
        {content}
      </a>
    )
  }

  return (
    <button
      type="button"
      disabled={disabled}
      onClick={onClick}
      data-slot="action-card"
      className={sharedClass}
    >
      {content}
    </button>
  )
}
