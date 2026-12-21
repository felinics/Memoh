import { useEffect, useRef, useState, type ComponentPropsWithRef, type KeyboardEvent } from 'react';
import { cn } from './cn';
import { useFieldSurface } from './field-surface';

export interface InlineInputProps extends Omit<
  ComponentPropsWithRef<'input'>,
  'value' | 'defaultValue' | 'onChange' | 'onBlur' | 'onKeyDown'
> {
  readonly variant?: 'inline' | 'field';
  readonly defaultValue: string;
  readonly onCommit: (nextValue: string) => void;
  readonly onCancel?: () => void;
  /** Auto-select the text when focused on mount. */
  readonly selectOnMount?: boolean;
  /** Auto-size width to content (useful for centered inline headings). */
  readonly autoSize?: boolean;
  readonly trim?: boolean;
  readonly allowEmpty?: boolean;
  readonly invalid?: boolean;
  readonly wrapperClassName?: string;
}

/**
 * Standalone inline rename input rendered outside interactive button wrappers.
 * Handles IME composition strictly and settles at most once on Enter, Escape, or blur.
 */
export function InlineInput({
  variant = 'inline',
  defaultValue,
  onCommit,
  onCancel,
  selectOnMount = true,
  autoSize = false,
  trim = true,
  allowEmpty = false,
  invalid = false,
  autoFocus = true,
  spellCheck = false,
  'aria-invalid': ariaInvalid,
  className,
  wrapperClassName,
  ref,
  ...rest
}: InlineInputProps) {
  const [draft, setDraft] = useState(defaultValue);
  const localRef = useRef<HTMLInputElement | null>(null);
  const settledRef = useRef(false);

  useEffect(() => {
    if (!autoFocus) return;
    const node = localRef.current;
    if (!node) return;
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

  function commit() {
    if (settledRef.current) return;
    settledRef.current = true;
    const next = trim ? draft.trim() : draft;
    if (!allowEmpty && next.length === 0) {
      onCancel?.();
      return;
    }
    onCommit(next);
  }

  function cancel() {
    if (settledRef.current) return;
    settledRef.current = true;
    onCancel?.();
  }

  function handleKeyDown(event: KeyboardEvent<HTMLInputElement>) {
    if (event.nativeEvent.isComposing || event.keyCode === 229 || event.nativeEvent.keyCode === 229) {
      return;
    }
    if (event.key === 'Enter') {
      event.preventDefault();
      commit();
    } else if (event.key === 'Escape') {
      event.preventDefault();
      cancel();
    }
  }

  const isInvalid = invalid || (ariaInvalid !== undefined && ariaInvalid !== false && ariaInvalid !== 'false');
  const surface = useFieldSurface(isInvalid, 'sm');
  const input = (
    <input
      ref={setInputRef}
      data-slot="inline-input"
      type="text"
      value={draft}
      spellCheck={spellCheck}
      aria-invalid={ariaInvalid ?? (invalid ? true : undefined)}
      onChange={(event) => setDraft(event.target.value)}
      onBlur={commit}
      onKeyDown={handleKeyDown}
      className={cn(
        'w-full min-w-0 caret-accent',
        variant === 'field' ? surface : 'bg-transparent text-ink outline-none placeholder:text-ink-3',
        autoSize && 'col-start-1 row-start-1 p-0 text-center',
        className,
      )}
      {...rest}
    />
  );

  if (!autoSize) {
    return input;
  }

  return (
    <span className={cn('inline-grid max-w-full rounded-lg bg-hover px-2', wrapperClassName)}>
      <span
        aria-hidden="true"
        className={cn('invisible col-start-1 row-start-1 min-w-[2ch] overflow-hidden whitespace-pre', className)}
      >
        {draft || ' '}
      </span>
      {input}
    </span>
  );
}
