import { Select as BaseSelect } from '@base-ui/react/select';
import { Check, ChevronDown } from 'lucide-react';
import type { ReactNode, Ref } from 'react';
import { cn } from './cn';
import { useControlSurface } from './field-surface';
import { returnFocusOnKeyboard } from './focus';
import { menuPanelClass, menuRowClass } from './Menu';

export const selectQuietTriggerClass =
  'inline-flex h-7 max-w-full min-w-0 cursor-pointer items-center gap-2 rounded-full pr-2 pl-2.5 text-right text-[13.5px] leading-5 text-ink-2 outline-none select-none hover:bg-hover hover:text-ink focus-visible:bg-hover focus-visible:text-ink data-[popup-open]:bg-hover data-[popup-open]:text-ink disabled:pointer-events-none disabled:opacity-45 data-[disabled]:pointer-events-none data-[disabled]:opacity-45 max-md:h-9 max-md:text-[14px]';

const FIELD_TRIGGER_CLASS =
  'flex h-9 w-full min-w-0 cursor-pointer items-center justify-between gap-2 rounded-control border border-control-border bg-control px-3 text-left text-[13.5px] leading-5 text-ink outline-none select-none transition-colors hover:border-control-border-hover hover:bg-control-hover focus-visible:border-control-border-focus data-[popup-open]:border-control-border-focus data-[popup-open]:bg-control-hover disabled:pointer-events-none disabled:cursor-not-allowed disabled:opacity-50 data-[disabled]:pointer-events-none data-[disabled]:cursor-not-allowed data-[disabled]:opacity-50 max-md:h-[var(--mobile-field-height,2.75rem)] max-md:text-[16px] max-md:leading-6';

export interface SelectOption<T extends string = string> {
  readonly value: T;
  readonly label: ReactNode;
  readonly triggerLabel?: ReactNode;
  readonly icon?: ReactNode;
  readonly trailing?: ReactNode;
  readonly disabled?: boolean;
}

export type SelectVariant = 'quiet' | 'field';

export interface SelectProps<T extends string = string> {
  readonly value: T;
  readonly onValueChange: (value: T) => void;
  readonly options: readonly SelectOption<T>[];
  readonly variant?: SelectVariant;
  readonly placeholder?: string;
  readonly disabled?: boolean;
  readonly 'aria-label'?: string;
  readonly 'aria-invalid'?: boolean | 'true' | 'false' | 'grammar' | 'spelling';
  readonly 'aria-describedby'?: string;
  readonly 'aria-labelledby'?: string;
  readonly 'data-sentry-unmask'?: string;
  readonly id?: string;
  readonly name?: string;
  readonly className?: string;
  readonly triggerClassName?: string;
  readonly popupClassName?: string;
  readonly align?: BaseSelect.Positioner.Props['align'];
  readonly side?: BaseSelect.Positioner.Props['side'];
  readonly ref?: Ref<HTMLButtonElement>;
}

/**
 * Custom popover single-choice select built on Base UI `Select`.
 * Defaults to `'quiet'` transparent pill triggers; `'field'` applies form-field styling
 * (respecting `BorderlessFields`).
 */
export function Select<T extends string = string>({
  value,
  onValueChange,
  options,
  variant = 'quiet',
  placeholder,
  disabled = false,
  'aria-label': ariaLabel,
  'aria-invalid': ariaInvalid,
  'aria-describedby': ariaDescribedBy,
  'aria-labelledby': ariaLabelledBy,
  'data-sentry-unmask': dataSentryUnmask,
  id,
  name,
  className,
  triggerClassName,
  popupClassName,
  align,
  side = 'bottom',
  ref,
}: SelectProps<T>) {
  const isInvalid = ariaInvalid !== undefined && ariaInvalid !== false && ariaInvalid !== 'false';
  const borderlessClass = useControlSurface(isInvalid);

  const selectedOption = options.find((opt) => opt.value === value);
  const triggerContent = selectedOption?.triggerLabel ?? selectedOption?.label;
  const isEmpty =
    triggerContent === undefined ||
    triggerContent === null ||
    triggerContent === false ||
    (typeof triggerContent === 'string' && triggerContent.trim() === '');

  const resolvedAlign = align ?? (variant === 'quiet' ? 'end' : 'start');
  const resolvedValue: T | null = selectedOption ? value : null;

  const triggerClasses = cn(
    variant === 'quiet'
      ? selectQuietTriggerClass
      : [
          FIELD_TRIGGER_CLASS,
          isInvalid && 'border-danger hover:border-danger focus-visible:border-danger data-[popup-open]:border-danger',
          borderlessClass,
        ],
    className,
    triggerClassName,
  );

  return (
    <BaseSelect.Root<T>
      value={resolvedValue}
      name={name}
      disabled={disabled}
      onValueChange={(nextValue) => {
        if (nextValue !== null && nextValue !== value) {
          onValueChange(nextValue);
        }
      }}
    >
      <BaseSelect.Trigger
        id={id}
        disabled={disabled}
        aria-label={ariaLabel}
        aria-invalid={ariaInvalid}
        aria-describedby={ariaDescribedBy}
        aria-labelledby={ariaLabelledBy}
        className={triggerClasses}
        render={
          <button
            ref={ref}
            type="button"
            aria-label={ariaLabel}
            aria-labelledby={ariaLabelledBy}
            data-slot="select"
            data-variant={variant}
            data-sentry-unmask={dataSentryUnmask}
          >
            <span
              data-placeholder={isEmpty ? '' : undefined}
              className={cn('min-w-0 flex-1 truncate', isEmpty && variant === 'field' && 'text-ink-3')}
            >
              {isEmpty ? placeholder : triggerContent}
            </span>
            <ChevronDown size={14} strokeWidth={1.65} className="shrink-0 text-ink-3" aria-hidden="true" />
          </button>
        }
      />

      <BaseSelect.Portal>
        <BaseSelect.Positioner
          side={side}
          align={resolvedAlign}
          sideOffset={6}
          collisionPadding={8}
          alignItemWithTrigger={false}
          className="z-50 outline-none"
        >
          <BaseSelect.Popup
            finalFocus={returnFocusOnKeyboard}
            className={cn(
              menuPanelClass,
              'ui-popup max-w-[calc(100vw-24px)]',
              variant === 'field' ? 'w-[var(--anchor-width)] min-w-[200px]' : 'min-w-[180px]',
              popupClassName,
            )}
          >
            <BaseSelect.List className="max-h-[min(320px,var(--available-height,320px))] overflow-y-auto overscroll-y-contain outline-none">
              {options.map((option) => (
                <BaseSelect.Item
                  key={option.value}
                  value={option.value}
                  disabled={option.disabled}
                  className={cn(
                    menuRowClass,
                    'hover:bg-hover-soft focus-visible:bg-hover-soft data-[disabled]:pointer-events-none data-[disabled]:opacity-45 data-[highlighted]:bg-hover-soft [&:active:not([data-disabled])]:bg-press',
                  )}
                >
                  {option.icon && <span className="flex shrink-0 items-center text-ink/90">{option.icon}</span>}
                  <BaseSelect.ItemText className="min-w-0 flex-1 truncate">{option.label}</BaseSelect.ItemText>
                  {option.trailing && (
                    <span className="flex shrink-0 items-center text-[12.5px] text-ink-3 tabular-nums">
                      {option.trailing}
                    </span>
                  )}
                  <BaseSelect.ItemIndicator className="flex shrink-0 items-center text-ink-2">
                    <Check size={14} strokeWidth={1.75} aria-hidden="true" />
                  </BaseSelect.ItemIndicator>
                </BaseSelect.Item>
              ))}
            </BaseSelect.List>
          </BaseSelect.Popup>
        </BaseSelect.Positioner>
      </BaseSelect.Portal>
    </BaseSelect.Root>
  );
}
