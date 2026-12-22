import { Button as BaseButton } from '@base-ui/react/button'
import { cva, type VariantProps } from 'class-variance-authority'
import type { ReactNode, Ref } from 'react'
import { cn } from './cn'
import { Spinner } from './Spinner'
import { touchFeedback } from './touch-feedback'

export const buttonVariants = cva(
  'inline-flex shrink-0 items-center justify-center font-[450] whitespace-nowrap select-none outline-none focus-visible:ring-2 focus-visible:ring-accent focus-visible:ring-offset-2 focus-visible:ring-offset-page disabled:pointer-events-none disabled:opacity-40 data-[disabled]:pointer-events-none data-[disabled]:opacity-40',
  {
    variants: {
      variant: {
        primary: 'bg-send-neutral text-send-neutral-ink hover:bg-action-hover pointer-fine:active:bg-action-press',
        secondary:
          'border border-[color:var(--secondary-btn-border,var(--card-border))] bg-[color:var(--secondary-btn-bg,var(--raised))] text-ink hover:border-[color:var(--secondary-btn-border-hover,var(--card-border-hover))] hover:bg-[color:var(--secondary-btn-hover,var(--hover))] pointer-fine:active:bg-[color:var(--secondary-btn-active,var(--press))]',
        ghost:
          'bg-transparent font-normal text-ink-2 hover:bg-hover hover:text-ink pointer-fine:active:bg-press data-[popup-open]:bg-hover data-[popup-open]:text-ink',
        danger: 'bg-danger text-danger-ink hover:bg-action-hover pointer-fine:active:bg-action-press',
        'bot-accent': 'bg-send text-send-ink hover:bg-action-hover pointer-fine:active:bg-action-press',
      },
      size: {
        xs: 'h-7 gap-1 px-3 text-[12.5px] leading-4',
        sm: 'h-8 gap-1.5 px-3.5 text-[13.5px] leading-5',
        md: 'h-9 gap-2 px-4.5 text-[14px] leading-5',
        lg: 'h-10 gap-2 px-5 text-[14.5px] leading-5',
      },
      shape: {
        pill: 'rounded-full',
        rounded: 'rounded-control',
      },
    },
    defaultVariants: {
      variant: 'secondary',
      size: 'md',
      shape: 'pill',
    },
  },
)

export interface ButtonProps
  extends Omit<BaseButton.Props, 'className' | 'children'>,
    VariantProps<typeof buttonVariants> {
  readonly loading?: boolean
  readonly leadingIcon?: ReactNode
  readonly trailingIcon?: ReactNode
  readonly className?: string
  readonly children?: ReactNode
  readonly ref?: Ref<HTMLButtonElement>
}

export function Button({
  variant,
  size,
  shape,
  loading = false,
  disabled,
  leadingIcon,
  trailingIcon,
  className,
  children,
  type = 'button',
  ref,
  ...rest
}: ButtonProps) {
  const spinnerSize = size === 'xs' ? 'xs' : size === 'sm' ? 'sm' : 'md'
  const effectiveDisabled = Boolean(disabled || loading)

  return (
    <BaseButton
      {...touchFeedback}
      ref={ref}
      type={type}
      disabled={effectiveDisabled}
      aria-busy={loading || undefined}
      data-loading={loading ? 'true' : undefined}
      className={cn(buttonVariants({ variant, size, shape }), className)}
      {...rest}
    >
      {loading ? (
        <span className="flex shrink-0 items-center">
          <Spinner size={spinnerSize} />
        </span>
      ) : (
        leadingIcon && <span className="flex shrink-0 items-center">{leadingIcon}</span>
      )}
      {children}
      {trailingIcon && <span className="flex shrink-0 items-center">{trailingIcon}</span>}
    </BaseButton>
  )
}
