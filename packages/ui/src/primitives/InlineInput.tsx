import { Check, X } from 'lucide-react';
import { useEffect, useRef, useState, type ComponentPropsWithRef, type FocusEvent, type KeyboardEvent } from 'react';
import { cn } from './cn';
import { useFieldSurface } from './field-surface';
import { IconButton } from './IconButton';
import { useUiLabels } from './ui-labels';

export interface InlineInputProps extends Omit<
  ComponentPropsWithRef<'input'>,
  'value' | 'defaultValue' | 'onChange' | 'onKeyDown'
> {
  readonly value?: string;
  readonly defaultValue?: string;
  readonly onValueChange?: (value: string) => void;
  readonly onCommit: (nextValue: string) => void;
  readonly onCancel?: () => void;
  /** Commits the current draft on blur when no explicit confirm/cancel buttons accompany the field. */
  readonly commitOnBlur?: boolean;
  /** Auto-select the text when focused on mount. */
  readonly selectOnMount?: boolean;
  readonly trim?: boolean;
  readonly allowEmpty?: boolean;
  readonly invalid?: boolean;
}

function resolveCommittedValue(raw: string, trim: boolean, allowEmpty: boolean): string | null {
  const next = trim ? raw.trim() : raw;
  if (!allowEmpty && next.length === 0) {
    return null;
  }
  return next;
}

/**
 * Inline text field primitive with IME-safe Enter/Escape handling and explicit opt-in blur commit.
 * Remains mounted across validation or save errors without locking subsequent submissions.
 */
export function InlineInput({
  value,
  defaultValue = '',
  onValueChange,
  onCommit,
  onCancel,
  commitOnBlur = false,
  selectOnMount = true,
  trim = true,
  allowEmpty = false,
  invalid = false,
  disabled = false,
  autoFocus = true,
  spellCheck = false,
  'aria-invalid': ariaInvalid,
  onBlur,
  onFocus,
  className,
  ref,
  ...rest
}: InlineInputProps) {
  const isControlled = value !== undefined;
  const [uncontrolledDraft, setUncontrolledDraft] = useState(defaultValue);
  const currentDraft = isControlled ? value : uncontrolledDraft;
  const localRef = useRef<HTMLInputElement | null>(null);
  const skipNextBlurRef = useRef(false);

  useEffect(() => {
    if (!autoFocus) return;
    const node = localRef.current;
    if (!node || node.disabled) return;
    node.focus();
    if (selectOnMount) {
      node.select();
    }
  }, [autoFocus, selectOnMount]);

  function setInputRef(node: HTMLInputElement | null) {
    localRef.current = node;
    if (typeof ref === 'function') {
      const cleanup = ref(node);
      if (typeof cleanup === 'function') {
        return () => {
          localRef.current = null;
          cleanup();
        };
      }
      return undefined;
    }
    if (ref) {
      ref.current = node;
    }
    return undefined;
  }

  function submitDraft() {
    if (disabled) return;
    const next = resolveCommittedValue(currentDraft, trim, allowEmpty);
    if (next === null) {
      onCancel?.();
      return;
    }
    onCommit(next);
  }

  function handleKeyDown(event: KeyboardEvent<HTMLInputElement>) {
    if (disabled) return;
    if (event.nativeEvent.isComposing || event.keyCode === 229 || event.nativeEvent.keyCode === 229) {
      return;
    }
    if (event.key === 'Enter') {
      event.preventDefault();
      skipNextBlurRef.current = true;
      submitDraft();
    } else if (event.key === 'Escape') {
      event.preventDefault();
      event.stopPropagation();
      event.nativeEvent.stopPropagation();
      skipNextBlurRef.current = true;
      onCancel?.();
    }
  }

  function handleBlur(event: FocusEvent<HTMLInputElement>) {
    onBlur?.(event);
    if (skipNextBlurRef.current) {
      skipNextBlurRef.current = false;
      return;
    }
    if (!commitOnBlur || disabled) {
      return;
    }
    submitDraft();
  }

  function handleFocus(event: FocusEvent<HTMLInputElement>) {
    skipNextBlurRef.current = false;
    onFocus?.(event);
  }

  const isInvalid = invalid || (ariaInvalid !== undefined && ariaInvalid !== false && ariaInvalid !== 'false');
  const surface = useFieldSurface(isInvalid, 'sm');

  return (
    <input
      ref={setInputRef}
      data-slot="inline-input"
      type="text"
      value={currentDraft}
      disabled={disabled}
      spellCheck={spellCheck}
      aria-invalid={ariaInvalid ?? (invalid ? true : undefined)}
      onChange={(event) => {
        const nextValue = event.target.value;
        if (!isControlled) {
          setUncontrolledDraft(nextValue);
        }
        onValueChange?.(nextValue);
      }}
      onBlur={handleBlur}
      onFocus={handleFocus}
      onKeyDown={handleKeyDown}
      className={cn('w-full min-w-0 caret-accent', surface, className)}
      {...rest}
    />
  );
}

export interface InlineEditFieldProps extends Omit<InlineInputProps, 'commitOnBlur'> {
  /** Disables the input and cancel button while displaying a spinner on the confirm button. */
  readonly pending?: boolean;
  readonly confirmLabel?: string;
  readonly cancelLabel?: string;
  readonly inputWrapperClassName?: string;
}

/**
 * Cohesive inline editor pairing an explicit-submit InlineInput with accessible Confirm and Cancel controls.
 * Keyboard Tab moves cleanly between input and action buttons without committing on blur or trapping focus.
 */
export function InlineEditField({
  value,
  defaultValue = '',
  onValueChange,
  onCommit,
  onCancel,
  trim = true,
  allowEmpty = false,
  pending = false,
  disabled = false,
  confirmLabel,
  cancelLabel,
  inputWrapperClassName,
  ...rest
}: InlineEditFieldProps) {
  const labels = useUiLabels();
  const isControlled = value !== undefined;
  const [uncontrolledDraft, setUncontrolledDraft] = useState(defaultValue);
  const currentDraft = isControlled ? value : uncontrolledDraft;
  const isDisabled = disabled || pending;

  function handleValueChange(nextValue: string) {
    if (!isControlled) {
      setUncontrolledDraft(nextValue);
    }
    onValueChange?.(nextValue);
  }

  function handleConfirmClick() {
    if (isDisabled) return;
    const next = resolveCommittedValue(currentDraft, trim, allowEmpty);
    if (next === null) {
      onCancel?.();
      return;
    }
    onCommit(next);
  }

  function handleCancelClick() {
    if (isDisabled) return;
    onCancel?.();
  }

  return (
    <>
      <div className={cn('flex max-w-64 min-w-0 flex-1 max-md:max-w-none', inputWrapperClassName)}>
        <InlineInput
          value={currentDraft}
          onValueChange={handleValueChange}
          onCommit={onCommit}
          onCancel={onCancel}
          commitOnBlur={false}
          trim={trim}
          allowEmpty={allowEmpty}
          disabled={isDisabled}
          {...rest}
        />
      </div>
      <IconButton
        label={confirmLabel ?? labels.confirm}
        size="sm"
        className="max-md:size-9"
        loading={pending}
        disabled={disabled}
        onClick={handleConfirmClick}
      >
        <Check size={14} strokeWidth={1.75} aria-hidden="true" />
      </IconButton>
      <IconButton
        label={cancelLabel ?? labels.cancel}
        size="sm"
        quiet
        className="max-md:size-9"
        disabled={isDisabled}
        onClick={handleCancelClick}
      >
        <X size={14} strokeWidth={1.75} aria-hidden="true" />
      </IconButton>
    </>
  );
}
