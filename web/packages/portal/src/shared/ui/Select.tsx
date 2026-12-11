import { ChevronDown } from 'lucide-react';
import type { SelectHTMLAttributes } from 'react';
import { cn } from '#shared/lib/cn';

export interface SelectOption {
  readonly value: string;
  readonly label: string;
  readonly disabled?: boolean;
}

export interface SelectProps extends Omit<SelectHTMLAttributes<HTMLSelectElement>, 'children'> {
  readonly options: readonly SelectOption[];
  readonly wrapperClassName?: string;
}

export function Select({ options, className, wrapperClassName, ...rest }: SelectProps) {
  return (
    <div className={cn('relative inline-flex w-full items-center', wrapperClassName)}>
      <select
        className={cn(
          'h-9 w-full appearance-none rounded-[var(--radius-control)] border border-control-border bg-control pr-8 pl-3 text-[13.5px] text-ink transition-colors outline-none hover:border-control-border-hover focus:border-accent focus:ring-2 focus:ring-accent/20 disabled:cursor-not-allowed disabled:opacity-45 cursor-pointer',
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
