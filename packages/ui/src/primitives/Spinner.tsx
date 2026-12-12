import { Loader2 } from 'lucide-react';
import { useId } from 'react';
import { cn } from './cn';

export interface SpinnerProps {
  readonly size?: 'xs' | 'sm' | 'md';
  readonly label?: string;
  readonly className?: string;
}

export function Spinner({ size = 'md', label, className }: SpinnerProps) {
  const labelId = useId();
  const sizeClass = size === 'xs' ? 'size-3' : size === 'sm' ? 'size-3.5' : 'size-4';
  const accessibleLabel = label?.trim();

  if (accessibleLabel) {
    return (
      <output
        data-slot="spinner"
        aria-labelledby={labelId}
        className={cn('inline-flex shrink-0 items-center justify-center', sizeClass, className)}
      >
        <Loader2 className="ui-spinner size-full text-current" aria-hidden="true" />
        <span id={labelId} className="sr-only">
          {accessibleLabel}
        </span>
      </output>
    );
  }

  return (
    <Loader2
      data-slot="spinner"
      className={cn(sizeClass, 'ui-spinner shrink-0 text-current', className)}
      aria-hidden="true"
    />
  );
}
