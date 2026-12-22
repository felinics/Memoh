import { CircleAlert } from 'lucide-react'
import type { ReactNode } from 'react'
import { cn } from './cn'

export type FormGap = 'card' | 'bare'

const FIELD_GAP_CLASS: Record<FormGap, string> = {
  card: 'space-y-1.5',
  bare: 'space-y-2.5',
}

const FORM_GAP_CLASS: Record<FormGap, string> = {
  card: 'space-y-4',
  bare: 'space-y-5',
}

export interface FieldStackProps {
  readonly label?: ReactNode
  /** Optional inline metadata or toggle aligned to the right edge of the label line. */
  readonly labelTrailing?: ReactNode
  readonly htmlFor?: string
  readonly help?: ReactNode
  readonly error?: ReactNode
  /** Reserve vertical space for validation errors so dialog footers do not jump when errors appear. */
  readonly reserveError?: boolean
  readonly required?: boolean
  /** `'card'` for fields inside a card/dialog; `'bare'` for standalone fields on a plain surface. */
  readonly gap?: FormGap
  readonly className?: string
  readonly children: ReactNode
}

export function FieldStack({
  label,
  labelTrailing,
  htmlFor,
  help,
  error,
  reserveError = false,
  required = false,
  gap = 'card',
  className,
  children,
}: FieldStackProps) {
  const hasError = Boolean(error)

  const errorLine = hasError ? (
    <p
      role="alert"
      className="flex items-center gap-1.5 text-[12.5px] leading-snug text-danger"
    >
      <CircleAlert size={13.5} strokeWidth={1.75} className="shrink-0" aria-hidden="true" />
      <span>{error}</span>
    </p>
  ) : null

  return (
    <div data-slot="field-stack" className={cn(FIELD_GAP_CLASS[gap], className)}>
      {(label || labelTrailing) && (
        <div className="flex items-center justify-between gap-2">
          {label ? (
            <label
              htmlFor={htmlFor}
              data-error={hasError ? 'true' : undefined}
              className={cn(
                'inline-flex items-center gap-1 text-[13px] leading-snug font-medium text-ink select-none',
                hasError && 'text-danger',
              )}
            >
              <span>{label}</span>
              {required && (
                <span aria-hidden="true" className="text-danger">
                  *
                </span>
              )}
            </label>
          ) : (
            <span />
          )}
          {labelTrailing}
        </div>
      )}

      {children}

      {help && <p className="text-[12.5px] leading-relaxed text-ink-3">{help}</p>}

      {reserveError ? <div className="min-h-5">{errorLine}</div> : errorLine}
    </div>
  )
}

export interface FormStackProps {
  /** `'card'` (`space-y-4`) inside cards/dialogs; `'bare'` (`space-y-5`) on open pages. */
  readonly gap?: FormGap
  readonly className?: string
  readonly children: ReactNode
}

export function FormStack({ gap = 'card', className, children }: FormStackProps) {
  return (
    <div data-slot="form-stack" className={cn(FORM_GAP_CLASS[gap], className)}>
      {children}
    </div>
  )
}
