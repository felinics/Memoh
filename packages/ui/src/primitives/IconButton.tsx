import { Button as BaseButton } from '@base-ui/react/button'
import { cva, type VariantProps } from 'class-variance-authority'
import type { ReactNode, Ref } from 'react'
import { cn } from './cn'
import { Tooltip } from './Tooltip'
import { touchFeedback } from './touch-feedback'

export const iconButtonVariants = cva(
  'grid shrink-0 place-items-center rounded-full outline-none select-none hover:bg-hover-layer hover:text-ink pointer-fine:enabled:active:bg-press-layer focus-visible:bg-hover-layer focus-visible:text-ink data-[popup-open]:bg-hover data-[popup-open]:text-ink disabled:pointer-events-none disabled:opacity-40 data-[disabled]:pointer-events-none data-[disabled]:opacity-40',
  {
    variants: {
      size: {
        xs: 'size-6',
        sm: 'size-7',
        md: 'size-8',
        lg: 'size-9',
      },
      quiet: {
        true: 'text-ink-3',
        false: 'text-ink-2',
      },
      active: {
        true: 'bg-hover text-ink',
        false: '',
      },
    },
    defaultVariants: {
      size: 'lg',
      quiet: false,
      active: false,
    },
  },
)

export interface IconButtonProps
  extends Omit<BaseButton.Props, 'className' | 'children'>,
    VariantProps<typeof iconButtonVariants> {
  /** Accessible name (aria-label), also shown as the tooltip when `tip` is enabled. */
  readonly label: string
  readonly shortcut?: string
  /** Show a hover tooltip. Set false when self-explanatory or wrapped by an external Tooltip. */
  readonly tip?: boolean
  readonly tipDisabled?: boolean
  readonly tipSide?: 'top' | 'bottom' | 'left' | 'right'
  readonly tipAlign?: 'start' | 'center' | 'end'
  readonly tipDelay?: number
  readonly className?: string
  readonly children: ReactNode
  readonly ref?: Ref<HTMLButtonElement>
}

export function IconButton({
  label,
  shortcut,
  size = 'lg',
  quiet = false,
  active = false,
  tip = true,
  tipDisabled = false,
  tipSide = 'bottom',
  tipAlign = 'center',
  tipDelay,
  className,
  children,
  type = 'button',
  ref,
  ...rest
}: IconButtonProps) {
  const button = (
    <BaseButton
      {...touchFeedback}
      ref={ref}
      type={type}
      aria-label={label}
      className={cn(iconButtonVariants({ size, quiet, active }), className)}
      {...rest}
    >
      {children}
    </BaseButton>
  )

  if (!tip) {
    return button
  }

  return (
    <Tooltip
      label={label}
      shortcut={shortcut}
      side={tipSide}
      align={tipAlign}
      delay={tipDelay}
      disabled={tipDisabled}
      render={button}
    />
  )
}
