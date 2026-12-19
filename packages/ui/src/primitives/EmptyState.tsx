import type { ReactNode } from 'react';
import { cn } from './cn';

export interface EmptyStateProps {
  readonly icon?: ReactNode;
  readonly title?: ReactNode;
  readonly description?: ReactNode;
  readonly action?: ReactNode;
  /** Render inside a solid surface card border. Defaults to `false`. */
  readonly bordered?: boolean;
  readonly size?: 'sm' | 'md';
  readonly className?: string;
  readonly children?: ReactNode;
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
      {icon && <span className="mb-1 flex items-center justify-center text-ink-3">{icon}</span>}
      {title && <div className="text-[14px] leading-snug font-medium text-ink">{title}</div>}
      {description && <p className="max-w-sm text-[13px] leading-relaxed text-ink-3">{description}</p>}
      {children}
      {action && <div className="mt-2 flex items-center justify-center gap-2">{action}</div>}
    </div>
  );
}
