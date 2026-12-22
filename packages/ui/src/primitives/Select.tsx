import { Select as BaseSelect } from '@base-ui/react/select'
import { Check, ChevronDown, X } from 'lucide-react'
import type { ComponentPropsWithRef, ReactNode, Ref } from 'react'
import { cn } from './cn'
import { useFieldSurface, type FieldSize } from './field-surface'
import { returnFocusOnKeyboard } from './focus'
import { menuPanelClass, menuRowClass } from './Menu'
import { ScrollArea } from './ScrollArea'
import { touchFeedback } from './touch-feedback'

/**
 * Quiet pill trigger shared across selects and custom dropdown triggers:
 * transparent at rest, 0ms instant hover/open fill.
 */
const selectTriggerClass =
  'flex min-w-0 items-center gap-1 rounded-full pr-2 pl-2.5 text-[13.5px] leading-5 text-ink-2 outline-none select-none hover:bg-hover hover:text-ink focus-visible:bg-hover focus-visible:text-ink data-[popup-open]:bg-hover data-[popup-open]:text-ink disabled:pointer-events-none disabled:opacity-45 data-[disabled]:pointer-events-none data-[disabled]:opacity-45'

/**
 * Form-field select trigger matching `<Input>` & `<SearchableSelect variant="field">`.
 * Always lifts cleanly above modal, dialog, and card surfaces in both dark and light themes.
 */
const fieldSelectTriggerClass =
  'flex w-full min-w-0 items-center justify-between gap-2 text-left select-none hover:bg-control-hover data-[popup-open]:bg-control-hover disabled:pointer-events-none data-[disabled]:pointer-events-none data-[disabled]:opacity-50'

export const fieldSelectWidth = 'w-[var(--anchor-width)] min-w-[200px]'

export const quietSelectClass = cn(
  selectTriggerClass,
  'h-7 max-w-full gap-2 text-right max-md:h-9 max-md:text-[14px]',
)

/** Compact menus in the same toolbar use the same hit area, including on touch screens. */
export function toolbarSelectClass(compact = false) {
  return cn(selectTriggerClass, 'gap-1.5', compact ? 'h-7' : 'h-8 text-[13px] leading-5 max-md:h-10')
}

/** Field controls share their surface across native triggers, popovers and mobile sheets. */
function useFieldSelectClass(
  size: FieldSize,
  invalid: boolean,
  hasHint: boolean,
) {
  const surface = useFieldSurface(hasHint, invalid, size, 'auto')
  return cn(
    fieldSelectTriggerClass,
    surface,
    invalid ? 'data-[popup-open]:border-danger' : 'data-[popup-open]:border-control-border-focus',
  )
}

export function SelectChevron({ className }: { readonly className?: string }) {
  return (
    <ChevronDown
      size={14}
      strokeWidth={1.65}
      className={cn('shrink-0 text-ink-3', className)}
      aria-hidden="true"
    />
  )
}

export interface SelectButtonProps extends ComponentPropsWithRef<'button'> {
  readonly variant?: 'quiet' | 'field'
  readonly size?: FieldSize
  readonly invalid?: boolean
  readonly placeholder?: string
  readonly leading?: ReactNode
  readonly clearable?: boolean
  readonly sheet?: { open: boolean; onOpen: () => void }
}

/** A single visible control for listboxes, custom popovers and mobile sheets. */
export function SelectButton({
  variant = 'field',
  size = 'md',
  invalid = false,
  placeholder,
  leading,
  clearable,
  sheet,
  children,
  className,
  ...props
}: SelectButtonProps) {
  const empty = children == null || children === false || (typeof children === 'string' && !children.trim())
  const fieldClass = useFieldSelectClass(size, invalid, !empty || Boolean(placeholder?.trim()))
  return (
    <button
      {...touchFeedback}
      type="button"
      {...(sheet && {
        'aria-haspopup': 'listbox' as const,
        'aria-expanded': sheet.open && !props.disabled,
        'data-popup-open': sheet.open && !props.disabled ? '' : undefined,
        onClick: sheet.onOpen,
      })}
      className={cn(variant === 'field' ? fieldClass : quietSelectClass, className)}
      {...props}
      aria-invalid={invalid || props['aria-invalid'] || undefined}
    >
      {leading}
      <span
        data-placeholder={empty ? '' : undefined}
        className={cn('min-w-0 flex-1 truncate', empty && variant === 'field' && 'text-ink-3', clearable && 'pr-7')}
      >
        {empty ? placeholder : children}
      </span>
      <SelectChevron />
    </button>
  )
}

export function SelectClearButton({ label, onClear }: {
  readonly label: string
  readonly onClear: () => void
}) {
  return (
    <button
      {...touchFeedback}
      type="button"
      aria-label={label}
      onClick={(event) => {
        event.stopPropagation()
        onClear()
      }}
      className="absolute right-8 grid size-5 place-items-center rounded-full text-ink-3 outline-none hover:bg-hover hover:text-ink focus-visible:bg-hover focus-visible:text-ink max-md:size-6"
    >
      <X size={13} strokeWidth={1.75} aria-hidden="true" />
    </button>
  )
}

interface SelectContentProps
  extends Omit<BaseSelect.Popup.Props, 'className' | 'children'> {
  readonly side?: BaseSelect.Positioner.Props['side']
  readonly align?: BaseSelect.Positioner.Props['align']
  readonly sideOffset?: BaseSelect.Positioner.Props['sideOffset']
  readonly alignOffset?: BaseSelect.Positioner.Props['alignOffset']
  readonly collisionPadding?: BaseSelect.Positioner.Props['collisionPadding']
  readonly alignItemWithTrigger?: boolean
  readonly width?: string
  readonly className?: string
  readonly positionerClassName?: string
  readonly children: ReactNode
  readonly ref?: Ref<HTMLDivElement>
}

function SelectContent({
  side = 'bottom',
  align = 'end',
  sideOffset = 6,
  alignOffset = 0,
  collisionPadding = 8,
  alignItemWithTrigger = false,
  width = 'w-[200px]',
  className,
  positionerClassName,
  finalFocus = returnFocusOnKeyboard,
  children,
  ref,
  ...rest
}: SelectContentProps) {
  return (
    <BaseSelect.Portal>
      <BaseSelect.Positioner
        side={side}
        align={align}
        sideOffset={sideOffset}
        alignOffset={alignOffset}
        collisionPadding={collisionPadding}
        alignItemWithTrigger={alignItemWithTrigger}
        className={cn('z-50', positionerClassName)}
      >
        <BaseSelect.Popup
          ref={ref}
          finalFocus={finalFocus}
          className={cn(menuPanelClass, 'ui-popup max-w-[calc(100vw-24px)]', width, className)}
          {...rest}
        >
          <ScrollArea overscroll="y" className="max-h-[min(320px,var(--available-height,320px))]">
            <BaseSelect.List className="outline-none">{children}</BaseSelect.List>
          </ScrollArea>
        </BaseSelect.Popup>
      </BaseSelect.Positioner>
    </BaseSelect.Portal>
  )
}

interface SelectItemProps
  extends Omit<BaseSelect.Item.Props, 'className' | 'children'> {
  readonly icon?: ReactNode
  readonly trailing?: ReactNode
  readonly className?: string
  readonly children: ReactNode
  readonly ref?: Ref<HTMLDivElement>
}

function SelectItem({
  icon,
  trailing,
  className,
  children,
  ref,
  ...rest
}: SelectItemProps) {
  return (
    <BaseSelect.Item
      {...touchFeedback}
      ref={ref}
      className={cn(
        menuRowClass,
        'max-md:min-h-12 hover:bg-hover-soft focus-visible:bg-hover-soft data-[disabled]:pointer-events-none data-[disabled]:opacity-45',
        className,
      )}
      {...rest}
    >
      {icon && <span className="flex shrink-0 text-ink-2">{icon}</span>}
      <BaseSelect.ItemText className="min-w-0 flex-1 truncate">{children}</BaseSelect.ItemText>
      {trailing && (
        <span className="flex shrink-0 items-center text-[12.5px] text-ink-3 tabular-nums">
          {trailing}
        </span>
      )}
      <BaseSelect.ItemIndicator className="flex shrink-0 items-center text-ink-2">
        <Check size={14} strokeWidth={1.75} aria-hidden="true" />
      </BaseSelect.ItemIndicator>
    </BaseSelect.Item>
  )
}

export interface SelectOption<T extends string = string> {
  readonly value: T
  readonly label: ReactNode
  readonly triggerLabel?: ReactNode
  readonly icon?: ReactNode
  readonly trailing?: ReactNode
  readonly disabled?: boolean
}

export interface SelectProps<T extends string = string> {
  readonly id?: string
  readonly label: string
  readonly value: T
  readonly options: readonly (T | SelectOption<T>)[]
  readonly onValueChange: (value: T) => void
  /** Shorter label shown on the trigger pill instead of the full option text. */
  readonly display?: ReactNode
  readonly placeholder?: string
  readonly variant?: 'quiet' | 'field'
  readonly size?: FieldSize
  readonly invalid?: boolean
  readonly width?: string
  readonly align?: BaseSelect.Positioner.Props['align']
  readonly side?: BaseSelect.Positioner.Props['side']
  readonly disabled?: boolean
  readonly className?: string
}

function normalizeOption<T extends string>(item: T | SelectOption<T>): SelectOption<T> {
  if (typeof item === 'string') {
    return { value: item, label: item }
  }
  return item
}

/** High-level single-choice select built on Base UI Select. */
export function Select<T extends string>({
  id,
  label,
  value,
  options,
  onValueChange,
  display,
  placeholder,
  variant = 'quiet',
  size = 'md',
  invalid = false,
  width,
  align,
  side = 'bottom',
  disabled = false,
  className,
}: SelectProps<T>) {
  const normalized = options.map(normalizeOption)
  const selectedOption = normalized.find((option) => option.value === value)
  const triggerText = display ?? selectedOption?.triggerLabel ?? selectedOption?.label
    ?? (placeholder ? undefined : value)
  const trigger = (
    <SelectButton
      variant={variant}
      size={size}
      invalid={invalid}
      placeholder={placeholder || (variant === 'quiet' ? label : undefined)}
      className={className}
      {...(id && { id })}
      disabled={disabled}
      aria-label={label}
    >
      {triggerText}
    </SelectButton>
  )

  const resolvedWidth = width ?? (variant === 'field' ? fieldSelectWidth : 'w-[200px]')
  const resolvedAlign = align ?? (variant === 'field' ? 'start' : 'end')

  return (
    <BaseSelect.Root<T>
      value={value}
      disabled={disabled}
      onValueChange={(nextValue) => {
        if (nextValue !== null && nextValue !== value) {
          onValueChange(nextValue)
        }
      }}
    >
      <BaseSelect.Trigger id={id} aria-label={label} render={trigger} />
      <SelectContent width={resolvedWidth} align={resolvedAlign} side={side}>
        {normalized.map((option) => (
          <SelectItem
            key={option.value}
            value={option.value}
            icon={option.icon}
            trailing={option.trailing}
            disabled={option.disabled}
          >
            {option.label}
          </SelectItem>
        ))}
      </SelectContent>
    </BaseSelect.Root>
  )
}
