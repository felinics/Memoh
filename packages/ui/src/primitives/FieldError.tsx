import type { ReactNode } from 'react';
import { cn } from './cn';

export interface FieldErrorProps {
  readonly id?: string;
  readonly message?: ReactNode;
  readonly children?: ReactNode;
  readonly className?: string;
}

export function FieldError({ id, message, children, className }: FieldErrorProps) {
  const content = message ?? children;
  if (content === undefined || content === null || content === false || content === '') {
    return null;
  }

  return (
    <p id={id} role="alert" className={cn('mt-1 text-[12px] leading-snug text-danger', className)}>
      {content}
    </p>
  );
}
