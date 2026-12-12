import { cva, type VariantProps } from 'class-variance-authority';
import type { HTMLAttributes, ReactNode, Ref } from 'react';
import { cn } from './cn';

export const badgeVariants = cva(
  'inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[11.5px] font-medium leading-4 whitespace-nowrap',
  {
    variants: {
      tone: {
        neutral: 'border border-card-border bg-inset text-ink-2',
        accent: 'bg-accent/12 text-accent',
        ok: 'bg-status-ok/12 text-status-ok',
        warning: 'bg-status-warning/14 text-status-warning',
        danger: 'bg-danger/12 text-danger',
      },
    },
    defaultVariants: {
      tone: 'neutral',
    },
  },
);

export interface BadgeProps extends HTMLAttributes<HTMLSpanElement>, VariantProps<typeof badgeVariants> {
  readonly children: ReactNode;
  readonly ref?: Ref<HTMLSpanElement>;
}

export function Badge({ tone, className, children, ref, ...rest }: BadgeProps) {
  return (
    <span ref={ref} className={cn(badgeVariants({ tone }), className)} {...rest}>
      {children}
    </span>
  );
}
