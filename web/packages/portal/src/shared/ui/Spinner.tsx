import { Loader2 } from 'lucide-react';
import { cn } from '#shared/lib/cn';

export function Spinner({ className }: { readonly className?: string }) {
  return <Loader2 className={cn('size-4 animate-spin text-current', className)} aria-hidden="true" />;
}
