import { cva, type VariantProps } from 'class-variance-authority';
import type { HTMLAttributes, ReactNode, Ref } from 'react';
import { cn } from './cn';

export const badgeVariants = cva(
  'inline-flex shrink-0 items-center justify-center gap-1 rounded-full font-medium whitespace-nowrap select-none',
  {
    variants: {
      tone: {
        neutral: 'bg-selected text-ink-2',
        surface: 'border border-card-border bg-surface text-ink-2',
        accent: 'bg-accent/12 text-accent',
        ok: 'bg-status-ok/14 text-status-ok',
        warning: 'bg-status-warning/14 text-status-warning',
        danger: 'bg-danger/12 text-danger',
      },
      size: {
        xs: 'h-5 px-1.5 text-[11px] leading-none',
        sm: 'h-6 px-2 text-[12px] leading-none',
      },
    },
    defaultVariants: {
      tone: 'neutral',
      size: 'xs',
    },
  },
);

export interface BadgeProps extends HTMLAttributes<HTMLSpanElement>, VariantProps<typeof badgeVariants> {
  readonly children: ReactNode;
  readonly ref?: Ref<HTMLSpanElement>;
}

export function Badge({ tone, size, className, children, ref, ...rest }: BadgeProps) {
  return (
    <span ref={ref} className={cn(badgeVariants({ tone, size }), className)} {...rest}>
      {children}
    </span>
  );
}
