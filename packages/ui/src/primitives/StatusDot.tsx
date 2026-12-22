import { cva, type VariantProps } from 'class-variance-authority'
import type { ComponentPropsWithRef } from 'react'
import { cn } from './cn'

export const statusDotVariants = cva('inline-block shrink-0 rounded-full', {
  variants: {
    status: {
      ok: 'bg-status-ok',
      warning: 'bg-status-warning',
      danger: 'bg-danger',
      neutral: 'bg-ink-3',
      accent: 'bg-accent',
    },
    size: {
      xs: 'size-1.5',
      sm: 'size-2',
      md: 'size-2.5',
    },
  },
  defaultVariants: {
    status: 'neutral',
    size: 'sm',
  },
})

export type StatusDotStatus = NonNullable<VariantProps<typeof statusDotVariants>['status']>

export interface StatusDotProps
  extends Omit<ComponentPropsWithRef<'span'>, 'children'>,
    VariantProps<typeof statusDotVariants> {
  readonly pulse?: boolean
  readonly label?: string
}

export function StatusDot({
  status = 'neutral',
  size = 'sm',
  pulse = false,
  label,
  className,
  ref,
  ...rest
}: StatusDotProps) {
  if (!pulse) {
    return (
      <span
        ref={ref}
        role={label ? 'img' : undefined}
        aria-label={label}
        aria-hidden={label ? undefined : true}
        data-slot="status-dot"
        data-status={status}
        className={cn(statusDotVariants({ status, size }), className)}
        {...rest}
      />
    )
  }

  return (
    <span
      ref={ref}
      role={label ? 'img' : undefined}
      aria-label={label}
      aria-hidden={label ? undefined : true}
      data-slot="status-dot"
      data-status={status}
      className={cn('relative inline-flex shrink-0 items-center justify-center', className)}
      {...rest}
    >
      <span
        aria-hidden="true"
        className={cn('ui-status-pulse absolute inset-0 rounded-full', statusDotVariants({ status, size }))}
      />
      <span className={cn('relative', statusDotVariants({ status, size }))} />
    </span>
  )
}
