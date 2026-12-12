import type { InputHTMLAttributes, TextareaHTMLAttributes } from 'react';
import { cn } from '#shared/lib/cn';

export interface InputProps extends InputHTMLAttributes<HTMLInputElement> {}

export function Input({ className, ...rest }: InputProps) {
  return (
    <input
      className={cn(
        'h-9 w-full rounded-[var(--radius-control)] border border-control-border bg-control px-3 text-[13.5px] text-ink placeholder:text-ink-3 outline-none transition-colors hover:border-control-border-hover focus:border-control-border-focus disabled:cursor-not-allowed disabled:opacity-50',
        className,
      )}
      {...rest}
    />
  );
}

export interface TextareaProps extends TextareaHTMLAttributes<HTMLTextAreaElement> {}

export function Textarea({ className, ...rest }: TextareaProps) {
  return (
    <textarea
      className={cn(
        'min-h-[88px] w-full rounded-[var(--radius-control)] border border-control-border bg-control px-3 py-2 text-[13.5px] leading-relaxed text-ink placeholder:text-ink-3 outline-none transition-colors hover:border-control-border-hover focus:border-control-border-focus disabled:cursor-not-allowed disabled:opacity-50',
        className,
      )}
      {...rest}
    />
  );
}
