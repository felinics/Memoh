import { Eye, EyeOff } from 'lucide-react';
import { useState, type InputHTMLAttributes, type Ref } from 'react';
import { cn } from './cn';
import { useControlSurface } from './field-surface';
import { useUiLabels } from './ui-labels';

export interface SecretInputProps extends Omit<InputHTMLAttributes<HTMLInputElement>, 'type'> {
  readonly showLabel?: string;
  readonly hideLabel?: string;
  readonly inputClassName?: string;
  readonly ref?: Ref<HTMLInputElement>;
}

export function SecretInput({
  showLabel,
  hideLabel,
  className,
  inputClassName,
  disabled = false,
  spellCheck = false,
  'aria-invalid': ariaInvalid,
  ref,
  ...rest
}: SecretInputProps) {
  const [revealed, setRevealed] = useState(false);
  const labels = useUiLabels();
  const effectiveShowLabel = showLabel ?? labels.showSecret;
  const effectiveHideLabel = hideLabel ?? labels.hideSecret;
  const toggleLabel = revealed ? effectiveHideLabel : effectiveShowLabel;
  const isInvalid = ariaInvalid !== undefined && ariaInvalid !== false && ariaInvalid !== 'false';
  const borderlessClass = useControlSurface(isInvalid);

  return (
    <div
      data-slot="secret-input"
      className={cn(
        'flex h-9 w-full items-center gap-1 rounded-[var(--radius-control)] border border-control-border bg-control px-3 text-[13.5px] leading-5 text-ink transition-colors hover:border-control-border-hover focus-within:border-control-border-focus',
        isInvalid && 'border-danger focus-within:border-danger',
        borderlessClass,
        disabled && 'cursor-not-allowed opacity-50',
        className,
      )}
    >
      <input
        ref={ref}
        type={revealed ? 'text' : 'password'}
        disabled={disabled}
        spellCheck={spellCheck}
        aria-invalid={ariaInvalid}
        className={cn(
          'min-w-0 flex-1 bg-transparent text-[13.5px] leading-5 text-ellipsis text-ink outline-none placeholder:text-ink-3 disabled:cursor-not-allowed',
          inputClassName,
        )}
        {...rest}
      />
      <button
        type="button"
        disabled={disabled}
        aria-label={toggleLabel}
        aria-pressed={revealed}
        title={toggleLabel}
        onClick={() => setRevealed((prev) => !prev)}
        className="inline-flex size-6 shrink-0 cursor-pointer items-center justify-center rounded-full text-ink-3 outline-none hover:bg-hover hover:text-ink focus-visible:bg-hover focus-visible:text-ink disabled:pointer-events-none"
      >
        {revealed ? (
          <EyeOff className="size-3.5" strokeWidth={1.65} aria-hidden="true" />
        ) : (
          <Eye className="size-3.5" strokeWidth={1.65} aria-hidden="true" />
        )}
      </button>
    </div>
  );
}
