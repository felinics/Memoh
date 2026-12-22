import type { ComponentPropsWithRef } from 'react'
import { cn } from './cn'
import { useFieldSurface } from './field-surface'

export interface TextareaProps extends ComponentPropsWithRef<'textarea'> {
  /** Composers draw one surface around the editor and attachment controls. */
  readonly variant?: 'field' | 'composer'
  readonly autoResize?: boolean
  readonly invalid?: boolean
}

export function Textarea({
  variant = 'field',
  autoResize = false,
  invalid = false,
  className,
  ref,
  ...rest
}: TextareaProps) {
  const surface = useFieldSurface(rest.placeholder, invalid)
  return (
    <textarea
      ref={ref}
      aria-invalid={invalid || undefined}
      className={cn(
        variant === 'composer'
          ? 'scroll-thin resize-none bg-transparent text-ink outline-none placeholder:text-ink-3 disabled:cursor-not-allowed disabled:opacity-50'
          : [surface, 'h-auto w-full py-2 leading-relaxed max-md:h-auto'],
        autoResize && 'resize-none [field-sizing:content]',
        className,
      )}
      {...rest}
    />
  )
}
