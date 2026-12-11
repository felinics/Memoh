import { Checkbox as BaseCheckbox } from '@base-ui/react/checkbox';
import { Check } from 'lucide-react';
import { cn } from '#shared/lib/cn';

export interface CheckboxProps {
  readonly id?: string;
  readonly checked: boolean;
  readonly onCheckedChange: (checked: boolean) => void;
  readonly disabled?: boolean;
  readonly required?: boolean;
  readonly ariaLabel?: string;
  readonly ariaLabelledBy?: string;
  readonly className?: string;
}

export function Checkbox({
  id,
  checked,
  onCheckedChange,
  disabled = false,
  required = false,
  ariaLabel,
  ariaLabelledBy,
  className,
}: CheckboxProps) {
  return (
    <BaseCheckbox.Root
      id={id}
      checked={checked}
      onCheckedChange={onCheckedChange}
      disabled={disabled}
      required={required}
      aria-label={ariaLabel}
      aria-labelledby={ariaLabelledBy}
      className={cn(
        'inline-flex size-4 shrink-0 items-center justify-center rounded-[var(--radius-xs)] border transition-colors outline-none focus-visible:ring-2 focus-visible:ring-accent/40 disabled:cursor-not-allowed disabled:opacity-45 cursor-pointer',
        checked
          ? 'border-accent bg-accent text-accent-ink'
          : 'border-control-border bg-control text-transparent hover:border-control-border-hover',
        className,
      )}
    >
      <BaseCheckbox.Indicator className="inline-flex items-center justify-center text-current">
        <Check size={11} strokeWidth={2.75} aria-hidden="true" />
      </BaseCheckbox.Indicator>
    </BaseCheckbox.Root>
  );
}
