import { Radio as BaseRadio } from '@base-ui/react/radio'
import { RadioGroup as BaseRadioGroup } from '@base-ui/react/radio-group'
import type { ReactNode, Ref } from 'react'
import { cn } from './cn'

export interface RadioGroupProps<T extends string = string>
  extends Omit<
    BaseRadioGroup.Props<T>,
    'className' | 'children' | 'value' | 'defaultValue' | 'onValueChange'
  > {
  readonly value?: T
  readonly defaultValue?: T
  readonly onValueChange?: (value: T) => void
  readonly orientation?: 'vertical' | 'horizontal'
  readonly className?: string
  readonly children: ReactNode
  readonly ref?: Ref<HTMLDivElement>
}

export function RadioGroup<T extends string = string>({
  value,
  defaultValue,
  onValueChange,
  orientation = 'vertical',
  className,
  children,
  ref,
  ...rest
}: RadioGroupProps<T>) {
  return (
    <BaseRadioGroup<T>
      ref={ref}
      value={value}
      defaultValue={defaultValue}
      onValueChange={(nextValue) => onValueChange?.(nextValue)}
      className={cn(
        'flex',
        orientation === 'horizontal' ? 'flex-row flex-wrap items-center gap-4' : 'flex-col gap-2.5',
        className,
      )}
      {...rest}
    >
      {children}
    </BaseRadioGroup>
  )
}

export interface RadioGroupItemProps<T extends string = string>
  extends Omit<BaseRadio.Root.Props<T>, 'className' | 'children'> {
  /** Optional inline label rendered beside the radio circle inside a clickable `<label>`. */
  readonly label?: ReactNode
  readonly description?: ReactNode
  readonly leading?: ReactNode
  readonly trailing?: ReactNode
  /** Render as a bordered selectable card row (ideal for Transfer Ownership / source pickers). */
  readonly card?: boolean
  readonly className?: string
  readonly labelClassName?: string
  readonly ref?: Ref<HTMLElement>
}

export function RadioGroupItem<T extends string = string>({
  label,
  description,
  leading,
  trailing,
  card = false,
  disabled,
  className,
  labelClassName,
  ref,
  ...rest
}: RadioGroupItemProps<T>) {
  const control = (
    <BaseRadio.Root<T>
      ref={ref}
      disabled={disabled}
      className={cn(
        'relative inline-flex size-4 shrink-0 items-center justify-center rounded-full border border-control-border-hover bg-control outline-none before:absolute before:-inset-2 before:content-[""] hover:border-ink-3 data-[checked]:border-[5px] data-[checked]:border-accent data-[checked]:bg-switch-thumb-on focus-visible:ring-2 focus-visible:ring-accent focus-visible:ring-offset-2 focus-visible:ring-offset-page disabled:pointer-events-none disabled:opacity-40 data-[disabled]:pointer-events-none data-[disabled]:opacity-40',
        className,
      )}
      {...rest}
    />
  )

  if (!label && !description && !leading && !trailing) {
    return control
  }

  return (
    <label
      className={cn(
        'flex cursor-pointer items-center gap-2.5 select-none',
        card &&
          'rounded-control border border-card-border bg-surface px-3.5 py-2.5 hover:bg-hover-layer has-[[data-checked]]:border-accent has-[[data-checked]]:bg-accent/6',
        disabled && 'pointer-events-none opacity-45',
        labelClassName,
      )}
    >
      <span className={cn('flex shrink-0', description && !card && 'self-start mt-0.5')}>
        {control}
      </span>
      {leading && <span className="flex shrink-0 items-center">{leading}</span>}
      <span className="min-w-0 flex-1">
        {label && (
          <span className="block truncate text-[13.5px] leading-snug font-medium text-ink">
            {label}
          </span>
        )}
        {description && (
          <span className="mt-0.5 block text-[12.5px] leading-relaxed text-ink-3">
            {description}
          </span>
        )}
      </span>
      {trailing && <span className="flex shrink-0 items-center">{trailing}</span>}
    </label>
  )
}
