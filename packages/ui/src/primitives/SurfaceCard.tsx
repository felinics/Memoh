import type { HTMLAttributes, ReactNode, Ref } from 'react';
import { cn } from './cn';

export interface SurfaceCardProps extends HTMLAttributes<HTMLDivElement> {
  readonly children: ReactNode;
  readonly ref?: Ref<HTMLDivElement>;
}

export function SurfaceCard({ className, children, ref, ...rest }: SurfaceCardProps) {
  return (
    <div
      ref={ref}
      className={cn('rounded-[var(--radius-card)] border border-card-border bg-surface text-ink', className)}
      {...rest}
    >
      {children}
    </div>
  );
}
