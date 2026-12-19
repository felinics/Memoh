import type { InputHTMLAttributes, Ref, TextareaHTMLAttributes } from 'react';
import { cn } from './cn';
import { useControlSurface } from './field-surface';

export interface InputProps extends InputHTMLAttributes<HTMLInputElement> {
  readonly ref?: Ref<HTMLInputElement>;
}

export function Input({ className, 'aria-invalid': ariaInvalid, ref, ...rest }: InputProps) {
  const isInvalid = ariaInvalid !== undefined && ariaInvalid !== false && ariaInvalid !== 'false';
  const borderlessClass = useControlSurface(isInvalid);
  return (
    <input
      ref={ref}
      aria-invalid={ariaInvalid}
      className={cn(
        'h-9 w-full rounded-[var(--radius-control)] border border-control-border bg-control px-3 text-[13.5px] text-ink outline-none transition-colors placeholder:text-ink-3 hover:border-control-border-hover focus:border-control-border-focus aria-[invalid=true]:border-danger aria-[invalid=true]:focus:border-danger disabled:cursor-not-allowed disabled:opacity-50',
        borderlessClass,
        className,
      )}
      {...rest}
    />
  );
}

export interface TextareaProps extends TextareaHTMLAttributes<HTMLTextAreaElement> {
  readonly ref?: Ref<HTMLTextAreaElement>;
}

export function Textarea({ className, 'aria-invalid': ariaInvalid, ref, ...rest }: TextareaProps) {
  const isInvalid = ariaInvalid !== undefined && ariaInvalid !== false && ariaInvalid !== 'false';
  const borderlessClass = useControlSurface(isInvalid);
  return (
    <textarea
      ref={ref}
      aria-invalid={ariaInvalid}
      className={cn(
        'min-h-[88px] w-full rounded-[var(--radius-control)] border border-control-border bg-control px-3 py-2 text-[13.5px] leading-relaxed text-ink outline-none transition-colors placeholder:text-ink-3 hover:border-control-border-hover focus:border-control-border-focus aria-[invalid=true]:border-danger aria-[invalid=true]:focus:border-danger disabled:cursor-not-allowed disabled:opacity-50',
        borderlessClass,
        className,
      )}
      {...rest}
    />
  );
}
