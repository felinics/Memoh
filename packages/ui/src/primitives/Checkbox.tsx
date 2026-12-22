import { Checkbox as BaseCheckbox } from '@base-ui/react/checkbox'
import { Check, Minus } from 'lucide-react'
import type { ReactNode, Ref } from 'react'
import { cn } from './cn'

export interface CheckboxProps
  extends Omit<BaseCheckbox.Root.Props, 'className' | 'children' | 'onCheckedChange'> {
  readonly onCheckedChange?: (checked: boolean) => void
  /** Optional inline label rendered beside the checkbox inside a clickable `<label>`. */
  readonly label?: ReactNode
  readonly description?: ReactNode
  readonly className?: string
  readonly labelClassName?: string
  readonly ref?: Ref<HTMLElement>
}

export function Checkbox({
  checked,
  defaultChecked,
  indeterminate = false,
  onCheckedChange,
  disabled,
  label,
  description,
  className,
  labelClassName,
  ref,
  ...rest
}: CheckboxProps) {
  const control = (
    <BaseCheckbox.Root
      ref={ref}
      checked={checked}
      defaultChecked={defaultChecked}
      indeterminate={indeterminate}
      disabled={disabled}
      onCheckedChange={(nextChecked) => onCheckedChange?.(nextChecked)}
      className={cn(
        'relative inline-flex size-4 shrink-0 items-center justify-center rounded-[5px] border border-control-border-hover bg-control text-accent-ink outline-none before:absolute before:-inset-2 before:content-[""] hover:border-ink-3 data-[checked]:border-accent data-[checked]:bg-accent data-[indeterminate]:border-accent data-[indeterminate]:bg-accent focus-visible:ring-2 focus-visible:ring-accent focus-visible:ring-offset-2 focus-visible:ring-offset-page disabled:pointer-events-none disabled:opacity-40 data-[disabled]:pointer-events-none data-[disabled]:opacity-40',
        className,
      )}
      {...rest}
    >
      <BaseCheckbox.Indicator className="flex items-center justify-center text-current">
        {indeterminate ? (
          <Minus size={11} strokeWidth={2.75} aria-hidden="true" />
        ) : (
          <Check size={11} strokeWidth={2.75} aria-hidden="true" />
        )}
      </BaseCheckbox.Indicator>
    </BaseCheckbox.Root>
  )

  if (!label && !description) {
    return control
  }

  return (
    <label
      className={cn(
        'inline-flex cursor-pointer items-start gap-2.5 select-none',
        disabled && 'pointer-events-none opacity-45',
        labelClassName,
      )}
    >
      <span className="mt-0.5 flex shrink-0">{control}</span>
      <span className="min-w-0 flex-1">
        {label && <span className="block text-[13.5px] leading-snug text-ink">{label}</span>}
        {description && (
          <span className="mt-0.5 block text-[12.5px] leading-relaxed text-ink-3">
            {description}
          </span>
        )}
      </span>
    </label>
  )
}
