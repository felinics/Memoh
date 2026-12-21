import { NumberField as BaseNumberField } from '@base-ui/react/number-field';
import { Minus, Plus } from 'lucide-react';
import type { FocusEventHandler, ReactNode, Ref } from 'react';
import { cn } from './cn';
import { useControlSurface } from './field-surface';

const SHELL_SIZE_CLASS = {
  sm: 'h-8 text-[13px] leading-4',
  md: 'h-9 text-[13.5px] leading-5',
  lg: 'h-10 text-[14px] leading-5',
} as const;

const STEPPER_SIZE_CLASS = {
  sm: 'size-6',
  md: 'size-7',
  lg: 'size-8',
} as const;

export interface NumberFieldProps extends Omit<
  BaseNumberField.Root.Props,
  'className' | 'children' | 'allowWheelScrub' | 'onValueChange' | 'onValueCommitted' | 'onBlur' | 'prefix'
> {
  readonly onValueChange?: (value: number | null) => void;
  readonly onValueCommitted?: (value: number | null) => void;
  readonly onBlur?: FocusEventHandler<HTMLInputElement>;
  readonly prefix?: ReactNode;
  readonly suffix?: ReactNode;
  readonly placeholder?: string;
  readonly size?: 'sm' | 'md' | 'lg';
  readonly invalid?: boolean;
  readonly showSteppers?: boolean;
  readonly 'aria-label'?: string;
  readonly 'aria-describedby'?: string;
  readonly className?: string;
  readonly inputClassName?: string;
  readonly ref?: Ref<HTMLInputElement>;
  readonly rootRef?: Ref<HTMLDivElement>;
}

/**
 * Numeric stepper input built on Base UI `NumberField`.
 * Strictly disables mouse-wheel scrubbing (`allowWheelScrub={false}`) so page scrolling
 * never accidentally alters numeric inputs.
 */
export function NumberField({
  value,
  defaultValue,
  onValueChange,
  onValueCommitted,
  onBlur,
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
  'aria-describedby': ariaDescribedBy,
  'aria-invalid': ariaInvalid,
  className,
  inputClassName,
  ref,
  rootRef,
  ...rest
}: NumberFieldProps) {
  const isInvalid = invalid || (ariaInvalid !== undefined && ariaInvalid !== false && ariaInvalid !== 'false');
  const borderlessClass = useControlSurface(isInvalid);
  const stepButtonClass = cn(
    'grid shrink-0 cursor-pointer place-items-center rounded-lg text-ink-3 outline-none hover:bg-hover hover:text-ink active:bg-press disabled:pointer-events-none disabled:opacity-35 data-[disabled]:pointer-events-none data-[disabled]:opacity-35',
    STEPPER_SIZE_CLASS[size],
  );

  return (
    <BaseNumberField.Root
      ref={rootRef}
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
      className={cn('w-full', className)}
      {...rest}
    >
      <BaseNumberField.Group
        data-slot="number-field"
        className={cn(
          'flex w-full items-center rounded-[var(--radius-control)] border border-control-border bg-control text-ink outline-none hover:border-control-border-hover focus-within:border-control-border-focus data-[disabled]:pointer-events-none data-[disabled]:opacity-50',
          SHELL_SIZE_CLASS[size],
          isInvalid && 'border-danger focus-within:border-danger',
          borderlessClass,
          showSteppers ? 'px-1' : 'px-3',
        )}
      >
        {showSteppers && (
          <BaseNumberField.Decrement tabIndex={-1} className={stepButtonClass}>
            <Minus size={14} strokeWidth={1.75} aria-hidden="true" />
          </BaseNumberField.Decrement>
        )}

        <div className="flex min-w-0 flex-1 items-center justify-center gap-1 px-1">
          {prefix && (
            <span className="shrink-0 text-ink-3 select-none" aria-hidden="true">
              {prefix}
            </span>
          )}
          <BaseNumberField.Input
            ref={ref}
            onBlur={onBlur}
            aria-label={ariaLabel}
            aria-describedby={ariaDescribedBy}
            aria-invalid={isInvalid || undefined}
            placeholder={placeholder}
            className={cn(
              'min-w-0 bg-transparent text-ink tabular-nums outline-none placeholder:text-ink-3 disabled:pointer-events-none',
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
  );
}
