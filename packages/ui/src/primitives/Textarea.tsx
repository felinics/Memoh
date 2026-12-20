import type { ComponentPropsWithRef } from 'react';
import { cn } from './cn';
import { useControlSurface } from './field-surface';

export type TextareaVariant = 'field' | 'composer';

export interface TextareaProps extends ComponentPropsWithRef<'textarea'> {
  /** Composers draw one surface around the editor and attachment controls. */
  readonly variant?: TextareaVariant;
  readonly autoResize?: boolean;
  readonly invalid?: boolean;
}

export function Textarea({
  variant = 'field',
  autoResize = false,
  invalid = false,
  className,
  'aria-invalid': ariaInvalid,
  ref,
  ...rest
}: TextareaProps) {
  const isInvalid = invalid || (ariaInvalid !== undefined && ariaInvalid !== false && ariaInvalid !== 'false');
  const borderlessClass = useControlSurface(isInvalid);

  return (
    <textarea
      ref={ref}
      aria-invalid={ariaInvalid ?? (invalid ? true : undefined)}
      className={cn(
        variant === 'composer'
          ? 'scroll-thin resize-none bg-transparent text-ink outline-none placeholder:text-ink-3 disabled:cursor-not-allowed disabled:opacity-50'
          : [
              'min-h-[88px] w-full rounded-[var(--radius-control)] border border-control-border bg-control px-3 py-2 text-[13.5px] leading-relaxed text-ink outline-none transition-colors placeholder:text-ink-3 hover:border-control-border-hover focus:border-control-border-focus aria-[invalid=true]:border-danger aria-[invalid=true]:focus:border-danger disabled:cursor-not-allowed disabled:opacity-50',
              isInvalid && 'border-danger hover:border-danger focus:border-danger',
              borderlessClass,
            ],
        autoResize && 'resize-none [field-sizing:content]',
        className,
      )}
      {...rest}
    />
  );
}
