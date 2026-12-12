import type { HTMLAttributes, ReactNode } from 'react';
import { cn } from '#shared/lib/cn';

export interface SurfaceCardProps extends HTMLAttributes<HTMLDivElement> {
  readonly children: ReactNode;
}

export function SurfaceCard({ className, children, ...rest }: SurfaceCardProps) {
  return (
    <div
      className={cn('rounded-[var(--radius-card)] border border-card-border bg-surface text-ink', className)}
      {...rest}
    >
      {children}
    </div>
  );
}
