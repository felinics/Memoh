import { Loader2 } from 'lucide-react';
import { cn } from './cn';

export interface SpinnerProps {
  readonly size?: 'xs' | 'sm' | 'md';
  readonly className?: string;
}

export function Spinner({ size = 'md', className }: SpinnerProps) {
  const sizeClass = size === 'xs' ? 'size-3' : size === 'sm' ? 'size-3.5' : 'size-4';
  return <Loader2 className={cn(sizeClass, 'animate-spin text-current', className)} aria-hidden="true" />;
}
