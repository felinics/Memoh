import type { InputHTMLAttributes, Ref } from 'react';
import { cn } from './cn';
import { useControlSurface } from './field-surface';

export { Textarea, type TextareaProps, type TextareaVariant } from './Textarea';

export interface InputProps extends InputHTMLAttributes<HTMLInputElement> {
  readonly invalid?: boolean;
  readonly ref?: Ref<HTMLInputElement>;
}

export function Input({ className, invalid = false, 'aria-invalid': ariaInvalid, ref, ...rest }: InputProps) {
  const isInvalid = invalid || (ariaInvalid !== undefined && ariaInvalid !== false && ariaInvalid !== 'false');
  const borderlessClass = useControlSurface(isInvalid);
  return (
    <input
      ref={ref}
      aria-invalid={ariaInvalid ?? (invalid ? true : undefined)}
      className={cn(
        'h-9 w-full rounded-[var(--radius-control)] border border-control-border bg-control px-3 text-[13.5px] leading-5 text-ink outline-none transition-colors placeholder:text-ink-3 hover:border-control-border-hover focus:border-control-border-focus aria-[invalid=true]:border-danger aria-[invalid=true]:focus:border-danger disabled:cursor-not-allowed disabled:opacity-50',
        isInvalid && 'border-danger hover:border-danger focus:border-danger',
        borderlessClass,
        className,
      )}
      {...rest}
    />
  );
}
