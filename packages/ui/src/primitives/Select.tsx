import { ChevronDown } from 'lucide-react';
import type { Ref, SelectHTMLAttributes } from 'react';
import { cn } from './cn';

export interface SelectOption {
  readonly value: string;
  readonly label: string;
  readonly disabled?: boolean;
}

export interface SelectProps extends Omit<SelectHTMLAttributes<HTMLSelectElement>, 'children'> {
  readonly options: readonly SelectOption[];
  readonly wrapperClassName?: string;
  readonly ref?: Ref<HTMLSelectElement>;
}

export function Select({ options, className, wrapperClassName, ref, ...rest }: SelectProps) {
  return (
    <div className={cn('relative inline-flex w-full items-center', wrapperClassName)}>
      <select
        ref={ref}
        data-slot="select"
        className={cn(
          'h-9 w-full cursor-pointer appearance-none rounded-[var(--radius-control)] border border-control-border bg-control bg-none py-1.5 pr-8 pl-3 text-[13.5px] leading-snug text-ink outline-none transition-colors hover:border-control-border-hover focus:border-accent focus:ring-2 focus:ring-accent/20 aria-[invalid=true]:border-danger aria-[invalid=true]:focus:border-danger aria-[invalid=true]:focus:ring-danger/20 disabled:cursor-not-allowed disabled:opacity-45',
          className,
        )}
        {...rest}
      >
        {options.map((opt) => (
          <option key={opt.value} value={opt.value} disabled={opt.disabled}>
            {opt.label}
          </option>
        ))}
      </select>
      <ChevronDown
        aria-hidden="true"
        className="pointer-events-none absolute right-2.5 size-4 text-ink-3"
        strokeWidth={1.75}
      />
    </div>
  );
}
