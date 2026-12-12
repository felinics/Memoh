import type { ComponentPropsWithRef } from 'react';
import { cn } from './cn';

export type SkeletonProps = ComponentPropsWithRef<'div'>;

export function Skeleton({ className, ref, ...rest }: SkeletonProps) {
  return (
    <div
      ref={ref}
      data-slot="skeleton"
      aria-hidden="true"
      className={cn('ui-skeleton rounded-lg', className)}
      {...rest}
    />
  );
}
