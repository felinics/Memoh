import { NumberField as BaseNumberField } from '@base-ui/react/number-field'
import { Minus, Plus } from 'lucide-react'
import type { Ref } from 'react'
import { cn } from './cn'
import { fieldInput, useFieldSurface, type FieldSize } from './field-surface'

const STEPPER_SIZE_CLASS = {
  sm: 'size-6',
  md: 'size-7',
  lg: 'size-8',
  xl: 'size-9',
} as const satisfies Record<FieldSize, string>

export interface NumberFieldProps
  extends Omit<
    BaseNumberField.Root.Props,
    'className' | 'children' | 'allowWheelScrub' | 'onValueChange' | 'onValueCommitted'
  > {
  readonly onValueChange?: (value: number | null) => void
  readonly onValueCommitted?: (value: number | null) => void
  readonly prefix?: string
  readonly suffix?: string
  readonly placeholder?: string
  readonly size?: FieldSize
  readonly invalid?: boolean
  readonly showSteppers?: boolean
  readonly 'aria-label'?: string
  readonly className?: string
  readonly inputClassName?: string
  readonly ref?: Ref<HTMLDivElement>
}

/**
 * Numeric stepper input built on Base UI `NumberField`.
 * Strictly disables mouse-wheel value scrubbing (`allowWheelScrub={false}`) so page scrolling
 * never accidentally alters numeric settings.
 */
export function NumberField({
  value,
  defaultValue,
  onValueChange,
  onValueCommitted,
  min,
  max,
  step = 1,
  smallStep,
  largeStep,
  snapOnStep,
  format,
  locale,
  prefix,
  suffix,
  placeholder,
  size = 'md',
  invalid = false,
  disabled = false,
  readOnly = false,
  required = false,
  showSteppers = true,
  id,
  name,
  'aria-label': ariaLabel,
  className,
  inputClassName,
  ref,
  ...rest
}: NumberFieldProps) {
  const surface = useFieldSurface(placeholder, invalid, size)
  const stepButtonClass = cn(
    'grid shrink-0 place-items-center rounded-lg text-ink-3 outline-none hover:bg-hover hover:text-ink active:bg-press disabled:pointer-events-none disabled:opacity-35',
    STEPPER_SIZE_CLASS[size],
  )

  return (
    <BaseNumberField.Root
      ref={ref}
      id={id}
      name={name}
      value={value}
      defaultValue={defaultValue}
      min={min}
      max={max}
      step={step}
      smallStep={smallStep}
      largeStep={largeStep}
      snapOnStep={snapOnStep}
      format={format}
      locale={locale}
      disabled={disabled}
      readOnly={readOnly}
      required={required}
      allowWheelScrub={false}
      onValueChange={(nextValue) => onValueChange?.(nextValue)}
      onValueCommitted={(nextValue) => onValueCommitted?.(nextValue)}
      className={cn('w-full', surface, showSteppers && 'px-1', className)}
      {...rest}
    >
      <BaseNumberField.Group
        data-slot="number-field"
        className="flex h-full w-full items-center"
      >
        {showSteppers && (
          <BaseNumberField.Decrement tabIndex={-1} className={stepButtonClass}>
            <Minus size={14} strokeWidth={1.75} aria-hidden="true" />
          </BaseNumberField.Decrement>
        )}

        <div className={cn('flex min-w-0 flex-1 items-center justify-center gap-1', showSteppers && 'px-1')}>
          {prefix && (
            <span className="shrink-0 text-ink-3 select-none" aria-hidden="true">
              {prefix}
            </span>
          )}
          <BaseNumberField.Input
            aria-label={ariaLabel}
            aria-invalid={invalid || undefined}
            placeholder={placeholder}
            className={cn(
              fieldInput,
              'tabular-nums',
              suffix
                ? 'w-auto max-w-full [field-sizing:content] text-right'
                : showSteppers
                  ? 'w-full text-center'
                  : 'w-full text-left',
              inputClassName,
            )}
          />
          {suffix && (
            <span className="shrink-0 text-ink-3 select-none" aria-hidden="true">
              {suffix}
            </span>
          )}
        </div>

        {showSteppers && (
          <BaseNumberField.Increment tabIndex={-1} className={stepButtonClass}>
            <Plus size={14} strokeWidth={1.75} aria-hidden="true" />
          </BaseNumberField.Increment>
        )}
      </BaseNumberField.Group>
    </BaseNumberField.Root>
  )
}
