import { OTPField as BaseOTPField } from '@base-ui/react/otp-field'
import type { ComponentPropsWithRef, ReactNode, Ref } from 'react'
import { cn } from './cn'

export interface InputOTPProps
  extends Omit<
    BaseOTPField.Root.Props,
    'className' | 'children' | 'length' | 'onValueChange' | 'onValueComplete'
  > {
  /** Number of OTP character slots. Defaults to `6`. */
  readonly length?: number
  readonly onValueChange?: (value: string) => void
  readonly onComplete?: (value: string) => void
  /** Optional visual separator index when rendering default slots (e.g. `3` renders `XXX - XXX`). */
  readonly separatorAfter?: number
  readonly invalid?: boolean
  readonly className?: string
  /** Optional custom slot layout (`InputOTPGroup`, `InputOTPSlot`, `InputOTPSeparator`). */
  readonly children?: ReactNode
  readonly ref?: Ref<HTMLDivElement>
}

/**
 * Segmented one-time code input built on Base UI `OTPField`.
 * Supports full 6-digit paste, Backspace retreat, ArrowLeft/ArrowRight navigation, and `one-time-code` autofill.
 */
export function InputOTP({
  length = 6,
  value,
  defaultValue,
  onValueChange,
  onComplete,
  separatorAfter,
  invalid = false,
  disabled = false,
  validationType = 'numeric',
  className,
  children,
  ref,
  ...rest
}: InputOTPProps) {
  const slotInputMode = validationType === 'numeric' ? 'numeric' : undefined

  function renderDefaultSlots() {
    if (separatorAfter && separatorAfter > 0 && separatorAfter < length) {
      return (
        <>
          <InputOTPGroup>
            {Array.from({ length: separatorAfter }, (_, idx) => (
              <InputOTPSlot
                key={idx}
                invalid={invalid}
                inputMode={slotInputMode}
                autoComplete={idx === 0 ? 'one-time-code' : 'off'}
              />
            ))}
          </InputOTPGroup>
          <InputOTPSeparator />
          <InputOTPGroup>
            {Array.from({ length: length - separatorAfter }, (_, idx) => (
              <InputOTPSlot
                key={separatorAfter + idx}
                invalid={invalid}
                inputMode={slotInputMode}
                autoComplete="off"
              />
            ))}
          </InputOTPGroup>
        </>
      )
    }

    return (
      <InputOTPGroup>
        {Array.from({ length }, (_, idx) => (
          <InputOTPSlot
            key={idx}
            invalid={invalid}
            inputMode={slotInputMode}
            autoComplete={idx === 0 ? 'one-time-code' : 'off'}
          />
        ))}
      </InputOTPGroup>
    )
  }

  return (
    <BaseOTPField.Root
      ref={ref}
      length={length}
      value={value}
      defaultValue={defaultValue}
      disabled={disabled}
      validationType={validationType}
      onValueChange={(nextValue) => onValueChange?.(nextValue)}
      onValueComplete={(completeValue) => onComplete?.(completeValue)}
      data-slot="input-otp"
      className={cn('inline-flex items-center gap-2 select-none', className)}
      {...rest}
    >
      {children ?? renderDefaultSlots()}
    </BaseOTPField.Root>
  )
}

export type InputOTPGroupProps = ComponentPropsWithRef<'div'>

export function InputOTPGroup({ className, ref, ...rest }: InputOTPGroupProps) {
  return (
    <div
      ref={ref}
      data-slot="input-otp-group"
      className={cn('inline-flex items-center gap-1.5', className)}
      {...rest}
    />
  )
}

export interface InputOTPSlotProps extends Omit<BaseOTPField.Input.Props, 'className'> {
  readonly invalid?: boolean
  readonly className?: string
  readonly ref?: Ref<HTMLInputElement>
}

export function InputOTPSlot({ invalid = false, className, ref, ...rest }: InputOTPSlotProps) {
  return (
    <BaseOTPField.Input
      ref={ref}
      aria-invalid={invalid || undefined}
      data-slot="input-otp-slot"
      className={cn(
        'h-11 w-10 rounded-control border border-control-border bg-control text-center font-mono text-[16px] font-medium text-ink tabular-nums outline-none hover:border-control-border-hover focus:border-control-border-focus focus:ring-2 focus:ring-accent/25 disabled:pointer-events-none disabled:opacity-45',
        invalid && 'border-danger focus:border-danger focus:ring-danger/25',
        className,
      )}
      {...rest}
    />
  )
}

export type InputOTPSeparatorProps = ComponentPropsWithRef<'span'>

export function InputOTPSeparator({ className, ref, ...rest }: InputOTPSeparatorProps) {
  return (
    <span
      ref={ref}
      role="separator"
      aria-hidden="true"
      data-slot="input-otp-separator"
      className={cn('h-0.5 w-2 rounded-full bg-line-strong', className)}
      {...rest}
    />
  )
}
