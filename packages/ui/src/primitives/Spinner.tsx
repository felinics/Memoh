import { cva, type VariantProps } from 'class-variance-authority'
import type { SVGAttributes } from 'react'
import { cn } from './cn'
import { useUiLabels } from './ui-labels'

export const spinnerVariants = cva('ui-spinner shrink-0 text-current', {
  variants: {
    size: {
      xs: 'size-3',
      sm: 'size-3.5',
      md: 'size-4',
      lg: 'size-5',
      xl: 'size-6',
      page: 'size-8',
    },
  },
  defaultVariants: {
    size: 'md',
  },
})

export interface SpinnerProps
  extends Omit<SVGAttributes<SVGSVGElement>, 'children'>,
    VariantProps<typeof spinnerVariants> {
  readonly label?: string
}

/**
 * Use one indicator per blocking wait, at the smallest affected surface.
 * Prefer Button.loading for actions. Keep visible content during background
 * refreshes and omit the ring when progress or animated status already exists.
 * Reserve page size for standalone waits. CSS delays only the visual feedback.
 */
export function Spinner({ size, label, className, ...rest }: SpinnerProps) {
  const labels = useUiLabels()
  return (
    <svg
      role="status"
      aria-label={label ?? labels.loading}
      viewBox="0 0 24 24"
      fill="none"
      className={cn(spinnerVariants({ size }), className)}
      {...rest}
    >
      <circle
        cx="12"
        cy="12"
        r="9.5"
        stroke="currentColor"
        strokeWidth="2.4"
        strokeOpacity="0.16"
      />
      <path
        d="M21.5 12a9.5 9.5 0 0 1-9.5 9.5"
        stroke="currentColor"
        strokeWidth="2.4"
        strokeLinecap="round"
      />
    </svg>
  )
}
