import type { ReactNode } from 'react';
import { cn } from './cn';
import { FieldError } from './FieldError';

export type FormGap = 'card' | 'bare';

const FIELD_GAP_CLASS: Record<FormGap, string> = {
  card: 'space-y-1.5',
  bare: 'space-y-2.5',
};

const FORM_GAP_CLASS: Record<FormGap, string> = {
  card: 'space-y-4',
  bare: 'space-y-5',
};

export interface FieldStackProps {
  readonly label?: ReactNode;
  readonly labelTrailing?: ReactNode;
  readonly htmlFor?: string;
  readonly description?: ReactNode;
  readonly hint?: ReactNode;
  readonly error?: ReactNode;
  readonly errorId?: string;
  readonly reserveError?: boolean;
  readonly required?: boolean;
  readonly gap?: FormGap;
  readonly className?: string;
  readonly children: ReactNode;
}

export function FieldStack({
  label,
  labelTrailing,
  htmlFor,
  description,
  hint,
  error,
  errorId,
  reserveError = false,
  required = false,
  gap = 'card',
  className,
  children,
}: FieldStackProps) {
  const hasError = error !== undefined && error !== null && error !== false && error !== '';
  const errorLine = <FieldError id={errorId} message={error} className="mt-0" />;

  return (
    <div data-slot="field-stack" className={cn(FIELD_GAP_CLASS[gap], className)}>
      {(label || labelTrailing) && (
        <div className="flex items-center justify-between gap-2">
          {label ? (
            <span className="inline-flex items-center gap-1">
              <label
                htmlFor={htmlFor}
                data-error={hasError ? 'true' : undefined}
                className={cn('text-[13px] leading-snug font-medium text-ink select-none', hasError && 'text-danger')}
              >
                {label}
              </label>
              {required && (
                <span aria-hidden="true" className="text-[13px] leading-snug font-medium text-danger select-none">
                  *
                </span>
              )}
            </span>
          ) : (
            <span />
          )}
          {labelTrailing}
        </div>
      )}

      {description && <p className="text-[12.5px] leading-relaxed text-ink-3">{description}</p>}

      {children}

      {hint && <p className="text-[12.5px] leading-relaxed text-ink-3">{hint}</p>}

      {reserveError ? <div className="min-h-5">{errorLine}</div> : errorLine}
    </div>
  );
}

export interface FormStackProps {
  readonly gap?: FormGap;
  readonly className?: string;
  readonly children: ReactNode;
}

export function FormStack({ gap = 'card', className, children }: FormStackProps) {
  return (
    <div data-slot="form-stack" className={cn(FORM_GAP_CLASS[gap], className)}>
      {children}
    </div>
  );
}
