import type { ReactNode } from 'react'
import { cn } from './cn'
import { Spinner } from './Spinner'

export interface EmptyStateProps {
  readonly icon?: ReactNode
  readonly title?: ReactNode
  readonly description?: ReactNode
  readonly action?: ReactNode
  readonly bordered?: boolean
  readonly size?: 'sm' | 'md'
  readonly className?: string
  readonly children?: ReactNode
}

/**
 * Centered empty-state container with icon, title, muted description, and primary action slot.
 */
export function EmptyState({
  icon,
  title,
  description,
  action,
  bordered = false,
  size = 'md',
  className,
  children,
}: EmptyStateProps) {
  return (
    <div
      data-slot="empty-state"
      className={cn(
        'flex min-w-0 flex-col items-center justify-center text-center text-balance',
        size === 'sm' ? 'gap-2 px-4 py-8' : 'gap-2.5 px-6 py-12',
        bordered && 'rounded-card border border-card-border bg-surface',
        className,
      )}
    >
      {icon && (
        <span className="mb-1 flex items-center justify-center text-ink-3">{icon}</span>
      )}
      {title && <p className="text-[14px] leading-snug font-medium text-ink">{title}</p>}
      {description && (
        <p className="max-w-sm text-[13px] leading-relaxed text-ink-3">{description}</p>
      )}
      {children}
      {action && <div className="mt-2 flex items-center justify-center gap-2">{action}</div>}
    </div>
  )
}

export interface PanePlaceholderProps {
  /** Renders a centered horizontal spinner + message. Takes priority over `title`. */
  readonly loading?: boolean
  /** Emphasized two-line placeholder (bold title + muted subtitle). */
  readonly title?: ReactNode
  readonly icon?: ReactNode
  readonly action?: ReactNode
  readonly className?: string
  readonly children?: ReactNode
}

/**
 * Full-height borderless placeholder for empty/loading/404/unauthorized panes.
 */
export function PanePlaceholder({
  loading = false,
  title,
  icon,
  action,
  className,
  children,
}: PanePlaceholderProps) {
  if (loading) {
    return (
      <div
        data-slot="pane-placeholder"
        className={cn('flex h-full min-h-40 items-center justify-center gap-2 text-[13px] text-ink-3', className)}
      >
        <Spinner size="sm" />
        {children}
      </div>
    )
  }

  if (title) {
    return (
      <div
        data-slot="pane-placeholder"
        className={cn(
          'flex h-full min-h-40 flex-col items-center justify-center px-6 text-center',
          className,
        )}
      >
        <div className="max-w-md space-y-1.5">
          {icon && <div className="mb-2 flex justify-center text-ink-3">{icon}</div>}
          <p className="text-[14px] leading-snug font-medium text-ink">{title}</p>
          {children && (
            <div className="break-words text-[13px] leading-relaxed text-ink-3">{children}</div>
          )}
          {action && <div className="pt-2">{action}</div>}
        </div>
      </div>
    )
  }

  return (
    <div
      data-slot="pane-placeholder"
      className={cn(
        'flex h-full min-h-40 flex-col items-center justify-center gap-3 px-6 text-center text-ink-3',
        className,
      )}
    >
      {icon}
      {children && <div className="max-w-md text-[13px] leading-relaxed">{children}</div>}
      {action}
    </div>
  )
}
