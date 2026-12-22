import { useState, type ChangeEvent, type Ref } from 'react'
import { Eye, EyeOff, KeyRound, X } from 'lucide-react'
import { useUiTarget } from '../targets'
import { cn } from './cn'
import { fieldInput, useFieldSurface, type FieldShape, type FieldSize } from './field-surface'
import { useUiLabels } from './ui-labels'

export interface SecretInputRefValue {
  readonly kind: 'secret_ref'
  readonly ref: string
  readonly label?: string
}

export type SecretInputValue = string | SecretInputRefValue

function isSecretRef(value: SecretInputValue): value is SecretInputRefValue {
  return (
    typeof value === 'object' &&
    value !== null &&
    value.kind === 'secret_ref' &&
    typeof value.ref === 'string'
  )
}

export interface SecretInputProps {
  readonly value: SecretInputValue
  readonly onChange: (nextValue: string) => void
  readonly onClearRef?: () => void
  readonly maskedPreview?: string
  readonly placeholder?: string
  readonly clearLabel?: string
  readonly showLabel?: string
  readonly hideLabel?: string
  readonly target?: string
  readonly id?: string
  readonly name?: string
  readonly size?: FieldSize
  readonly shape?: FieldShape
  readonly invalid?: boolean
  readonly disabled?: boolean
  readonly readOnly?: boolean
  readonly required?: boolean
  readonly autoComplete?: string
  readonly enterKeyHint?: 'enter' | 'done' | 'go' | 'next' | 'previous' | 'search' | 'send'
  readonly inputRef?: Ref<HTMLInputElement>
  readonly className?: string
  readonly 'aria-label'?: string
}

export function SecretInput({
  value,
  onChange,
  onClearRef,
  maskedPreview = '••••••••',
  placeholder,
  clearLabel,
  showLabel,
  hideLabel,
  target,
  id,
  name,
  size = 'md',
  shape = 'auto',
  invalid = false,
  disabled = false,
  readOnly = false,
  required,
  autoComplete = 'off',
  enterKeyHint,
  inputRef,
  className,
  'aria-label': ariaLabel,
}: SecretInputProps) {
  const surface = useFieldSurface(isSecretRef(value) ? maskedPreview : placeholder, invalid, size, shape)
  const [revealed, setRevealed] = useState(false)
  const { ref, targetProps } = useUiTarget<HTMLDivElement>(target)
  const labels = useUiLabels()
  const effectiveClearLabel = clearLabel ?? labels.clear
  const effectiveShowLabel = showLabel ?? labels.showSecret
  const effectiveHideLabel = hideLabel ?? labels.hideSecret

  if (isSecretRef(value)) {
    const displayLabel = value.label?.trim() || maskedPreview
    return (
      <div
        ref={ref}
        {...targetProps}
        data-slot="secret-input"
        data-secret-state="ref"
        className={cn(
          'flex w-full items-center justify-between gap-2',
          surface,
          disabled && 'cursor-not-allowed opacity-50',
          className,
        )}
      >
        <span className="flex min-w-0 items-center gap-2 truncate">
          <KeyRound className="size-3.5 shrink-0 text-ink-3" strokeWidth={1.65} aria-hidden="true" />
          <span className="truncate font-mono text-ink-2">
            {displayLabel}
          </span>
        </span>
        {!readOnly && (
          <button
            type="button"
            disabled={disabled}
            aria-label={effectiveClearLabel}
            onClick={() => {
              onClearRef?.()
              onChange('')
            }}
            className="inline-flex items-center gap-1 rounded-full px-2 py-0.5 text-[12px] text-ink-2 outline-none hover:bg-hover hover:text-ink focus-visible:bg-hover disabled:pointer-events-none"
          >
            <X className="size-3.5" strokeWidth={1.65} aria-hidden="true" />
            <span>{effectiveClearLabel}</span>
          </button>
        )}
      </div>
    )
  }

  function handleInputChange(event: ChangeEvent<HTMLInputElement>) {
    onChange(event.target.value)
  }

  return (
    <div
      ref={ref}
      {...targetProps}
      data-slot="secret-input"
      data-secret-state="plain"
      className={cn('flex w-full items-center gap-2', surface, className)}
    >
      <input
        ref={inputRef}
        id={id}
        name={name}
        type={revealed ? 'text' : 'password'}
        value={value}
        onChange={handleInputChange}
        placeholder={placeholder}
        disabled={disabled}
        readOnly={readOnly}
        required={required}
        autoComplete={autoComplete}
        enterKeyHint={enterKeyHint}
        spellCheck={false}
        aria-label={ariaLabel}
        aria-invalid={invalid || undefined}
        className={cn(fieldInput, 'flex-1 text-ellipsis')}
      />
      <button
        type="button"
        disabled={disabled}
        aria-label={revealed ? effectiveHideLabel : effectiveShowLabel}
        onClick={() => setRevealed((prev) => !prev)}
        className="inline-flex size-6 items-center justify-center rounded-full text-ink-3 outline-none hover:bg-hover hover:text-ink focus-visible:bg-hover disabled:pointer-events-none max-md:size-9"
      >
        {revealed ? (
          <EyeOff className="size-3.5 max-md:size-4" strokeWidth={1.65} aria-hidden="true" />
        ) : (
          <Eye className="size-3.5 max-md:size-4" strokeWidth={1.65} aria-hidden="true" />
        )}
      </button>
    </div>
  )
}
