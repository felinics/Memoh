import { Search, X } from 'lucide-react';
import { useRef, useState, type ChangeEvent, type InputHTMLAttributes, type ReactNode, type Ref } from 'react';
import { cn } from './cn';
import { BorderlessFields, fieldInput, useFieldSurface, type FieldShape, type FieldSize } from './field-surface';
import { IconButton } from './IconButton';
import { useUiLabels } from './ui-labels';

export type SearchInputVariant = 'field' | 'menu';

export interface SearchInputProps extends Omit<
  InputHTMLAttributes<HTMLInputElement>,
  'type' | 'value' | 'defaultValue' | 'size'
> {
  readonly value?: string;
  readonly defaultValue?: string;
  readonly onValueChange?: (value: string) => void;
  /** Invoked after the clear button empties the input and restores focus. */
  readonly onClear?: () => void;
  /** Accessible label for the clear button; falls back to UiLabels.clear. */
  readonly clearLabel?: string;
  /** Optional shortcut hint rendered on the trailing edge while the input is empty (e.g. a `/` keycap). */
  readonly shortcutHint?: ReactNode;
  readonly variant?: SearchInputVariant;
  readonly size?: Extract<FieldSize, 'sm' | 'md'>;
  readonly shape?: FieldShape;
  readonly invalid?: boolean;
  readonly inputClassName?: string;
  readonly ref?: Ref<HTMLInputElement>;
}

function SearchInputField({
  value,
  defaultValue = '',
  onValueChange,
  onChange,
  onClear,
  clearLabel,
  shortcutHint,
  placeholder,
  variant = 'field',
  size = 'md',
  shape = 'pill',
  invalid = false,
  disabled = false,
  readOnly = false,
  enterKeyHint = 'search',
  autoCapitalize = 'off',
  autoComplete = 'off',
  autoCorrect = 'off',
  spellCheck = false,
  'aria-invalid': ariaInvalid,
  className,
  inputClassName,
  ref,
  ...rest
}: SearchInputProps) {
  const labels = useUiLabels();
  const isControlled = value !== undefined;
  const [uncontrolledValue, setUncontrolledValue] = useState(defaultValue);
  const currentValue = isControlled ? value : uncontrolledValue;
  const localInputRef = useRef<HTMLInputElement | null>(null);

  const isInvalid = invalid || (ariaInvalid !== undefined && ariaInvalid !== false && ariaInvalid !== 'false');
  const resolvedShape: FieldShape = variant === 'menu' ? 'control' : shape;
  const surfaceClass = useFieldSurface(isInvalid, size, resolvedShape);
  const resolvedPlaceholder = placeholder ?? labels.searchPlaceholder;
  const resolvedClearLabel = clearLabel ?? labels.clear;
  const showClear = currentValue.length > 0 && !disabled && !readOnly;
  const showShortcutHint =
    currentValue.length === 0 && shortcutHint !== undefined && shortcutHint !== null && shortcutHint !== false;

  function setInputRef(node: HTMLInputElement | null) {
    localInputRef.current = node;
    if (typeof ref === 'function') {
      const cleanup = ref(node);
      if (typeof cleanup === 'function') {
        return () => {
          localInputRef.current = null;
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

  function handleChange(event: ChangeEvent<HTMLInputElement>) {
    const nextValue = event.target.value;
    if (!isControlled) {
      setUncontrolledValue(nextValue);
    }
    onValueChange?.(nextValue);
    onChange?.(event);
  }

  function handleClear() {
    if (disabled || readOnly) return;
    if (!isControlled) {
      setUncontrolledValue('');
    }
    onValueChange?.('');
    onClear?.();
    localInputRef.current?.focus();
  }

  return (
    <div
      data-slot="search-input"
      className={cn(
        'flex w-full items-center gap-2 transition-colors',
        surfaceClass,
        variant === 'menu' && 'rounded-none border-0 bg-transparent px-2.5',
        disabled && 'cursor-not-allowed opacity-50',
        className,
      )}
    >
      <Search size={size === 'sm' ? 14 : 15} strokeWidth={1.75} className="shrink-0 text-ink-3" aria-hidden="true" />
      <input
        ref={setInputRef}
        type="search"
        value={currentValue}
        onChange={handleChange}
        disabled={disabled}
        readOnly={readOnly}
        placeholder={resolvedPlaceholder}
        enterKeyHint={enterKeyHint}
        autoCapitalize={autoCapitalize}
        autoComplete={autoComplete}
        autoCorrect={autoCorrect}
        spellCheck={spellCheck}
        aria-invalid={ariaInvalid ?? (invalid ? true : undefined)}
        className={cn(
          fieldInput,
          'flex-1 [&::-webkit-search-cancel-button]:hidden [&::-webkit-search-decoration]:hidden',
          inputClassName,
        )}
        {...rest}
      />
      {showClear ? (
        <IconButton
          label={resolvedClearLabel}
          size="xs"
          quiet
          tip={false}
          className="-mr-1 rounded-full"
          onClick={handleClear}
        >
          <X size={13.5} strokeWidth={1.9} aria-hidden="true" />
        </IconButton>
      ) : showShortcutHint ? (
        <span aria-hidden="true" className="pointer-events-none shrink-0 select-none">
          {shortcutHint}
        </span>
      ) : null}
    </div>
  );
}

/**
 * Search field primitive supporting a borderless pill field surface or transparent menu surface,
 * clear-and-refocus action, optional empty-state shortcut hint, and suppressed WebKit native cancel chrome.
 */
export function SearchInput(props: SearchInputProps) {
  return (
    <BorderlessFields value={props.variant !== 'menu'}>
      <SearchInputField {...props} />
    </BorderlessFields>
  );
}
