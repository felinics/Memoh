import type { HTMLAttributes, ReactNode, Ref } from 'react';
import { cardFrame } from './card-frame';
import { cn } from './cn';

const CARD_PADDING_CLASS = {
  none: 'p-0',
  sm: 'p-3',
  md: 'p-4',
  lg: 'p-5',
} as const;

export interface SurfaceCardProps extends HTMLAttributes<HTMLDivElement> {
  /** Keep a visible 1px border in dark mode when nested inside another surface/dialog. */
  readonly bordered?: boolean;
  readonly padding?: keyof typeof CARD_PADDING_CLASS;
  readonly children: ReactNode;
  readonly ref?: Ref<HTMLDivElement>;
}

/**
 * Neutral card container using inset-ring framing: borderless color block in dark mode
 * (unless `bordered` is set) and crisp 1px hairline with zero shadow in light mode.
 */
export function SurfaceCard({ bordered = false, padding = 'md', className, children, ref, ...rest }: SurfaceCardProps) {
  return (
    <div
      ref={ref}
      data-slot="surface-card"
      className={cn('text-ink', cardFrame(bordered), CARD_PADDING_CLASS[padding], className)}
      {...rest}
    >
      {children}
    </div>
  );
}
