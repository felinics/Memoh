import { Input as BaseInput } from '@base-ui/react/input'
import type { ReactNode, Ref } from 'react'
import { cn } from './cn'
import { fieldInput, useFieldSurface, type FieldShape, type FieldSize, type FieldSurface } from './field-surface'

export interface InputProps extends Omit<BaseInput.Props, 'size' | 'className'> {
  readonly size?: FieldSize
  readonly shape?: FieldShape
  readonly surface?: FieldSurface
  readonly invalid?: boolean
  readonly leading?: ReactNode
  readonly trailing?: ReactNode
  readonly className?: string
  readonly inputClassName?: string
  readonly ref?: Ref<HTMLInputElement>
}

export function Input({
  size = 'md',
  shape,
  surface = 'control',
  invalid = false,
  leading,
  trailing,
  className,
  inputClassName,
  ref,
  ...rest
}: InputProps) {
  const fieldClass = useFieldSurface(rest.placeholder, invalid, size, shape ?? (rest.type === 'file' ? 'control' : 'auto'), surface)
  const decorated = Boolean(leading || trailing)
  const shell = cn(
    'w-full',
    fieldClass,
    rest.type === 'file' && 'file:mr-3 file:rounded-item file:border-0 file:bg-surface file:px-2.5 file:py-1 file:text-[12.5px] file:font-medium file:text-ink',
    decorated && 'flex items-center gap-2',
    className,
  )
  const input = (
    <BaseInput
      ref={ref}
      aria-invalid={invalid || undefined}
      className={cn(decorated ? [fieldInput, 'flex-1'] : shell, 'text-ellipsis', inputClassName)}
      {...rest}
    />
  )
  if (!decorated) return input

  return (
    <div className={shell}>
      {leading && <span className="flex shrink-0 items-center text-ink-3">{leading}</span>}
      {input}
      {trailing && <span className="flex shrink-0 items-center gap-1 text-ink-3">{trailing}</span>}
    </div>
  )
}
