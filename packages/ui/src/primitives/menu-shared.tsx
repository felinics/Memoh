import { ContextMenu as BaseContextMenu } from '@base-ui/react/context-menu'
import { Menu as BaseMenu } from '@base-ui/react/menu'
import { Check, ChevronRight } from 'lucide-react'
import type { ReactNode, Ref } from 'react'
import { cn } from './cn'
import { returnFocusOnKeyboard } from './focus'
import { SwitchTrack } from './Switch'
import { touchFeedback } from './touch-feedback'

export const menuPanelClass = 'menu-panel surface-neutral-scope z-50 outline-none'

export const menuRowClass =
  'menu-item flex h-[34px] max-md:min-h-(--phone-menu-item-min-height) w-full items-center gap-2.5 px-2.5 text-left text-[14px] leading-5 text-ink outline-none select-none [&:active:not([data-disabled],:has(>.ui-touch-ripple))]:bg-press'

export const menuSeparatorClass = 'mx-2 my-[var(--menu-pad)] h-px bg-line'

export const menuLabelClass = 'px-2.5 pt-1.5 pb-1 text-[12.5px] text-ink-3 select-none'

const menuRowInteractiveClass =
  'data-[highlighted]:bg-hover-soft data-[disabled]:pointer-events-none data-[disabled]:opacity-45'

interface MenuRowBodyProps {
  readonly icon?: ReactNode
  readonly trailing?: ReactNode
  readonly danger?: boolean
  readonly indicator?: ReactNode
  readonly children: ReactNode
}

function MenuRowBody({ icon, trailing, danger = false, indicator, children }: MenuRowBodyProps) {
  return (
    <>
      {icon && (
        <span className={cn('flex shrink-0', danger ? 'text-danger' : 'text-ink/90')}>
          {icon}
        </span>
      )}
      <span className="min-w-0 flex-1 truncate">{children}</span>
      {trailing && (
        <span className="flex shrink-0 items-center text-[12.5px] text-ink-3 tabular-nums">
          {trailing}
        </span>
      )}
      {indicator}
    </>
  )
}

export interface SharedMenuContentProps
  extends Omit<BaseMenu.Popup.Props, 'className' | 'children'> {
  readonly side?: BaseMenu.Positioner.Props['side']
  readonly align?: BaseMenu.Positioner.Props['align']
  readonly sideOffset?: BaseMenu.Positioner.Props['sideOffset']
  readonly alignOffset?: BaseMenu.Positioner.Props['alignOffset']
  readonly collisionPadding?: BaseMenu.Positioner.Props['collisionPadding']
  readonly anchor?: BaseMenu.Positioner.Props['anchor']
  /** Optional width utility class (e.g. "w-60", "w-[220px]"). */
  readonly width?: string
  readonly className?: string
  readonly positionerClassName?: string
  readonly children: ReactNode
  readonly ref?: Ref<HTMLDivElement>
}

export interface SharedMenuSubmenuContentProps
  extends Omit<BaseMenu.Popup.Props, 'className' | 'children'> {
  readonly side?: BaseMenu.Positioner.Props['side']
  readonly align?: BaseMenu.Positioner.Props['align']
  readonly sideOffset?: BaseMenu.Positioner.Props['sideOffset']
  readonly alignOffset?: BaseMenu.Positioner.Props['alignOffset']
  readonly collisionPadding?: BaseMenu.Positioner.Props['collisionPadding']
  readonly width?: string
  readonly className?: string
  readonly positionerClassName?: string
  readonly children: ReactNode
  readonly ref?: Ref<HTMLDivElement>
}

export function SharedMenuPopup({
  mode,
  side,
  align,
  sideOffset,
  alignOffset,
  collisionPadding = 8,
  anchor,
  width,
  className,
  positionerClassName,
  finalFocus = returnFocusOnKeyboard,
  children,
  ref,
  ...rest
}: SharedMenuContentProps & { readonly mode: 'menu' | 'context' }) {
  const Positioner = mode === 'context' ? BaseContextMenu.Positioner : BaseMenu.Positioner
  return (
    <BaseMenu.Portal>
      <Positioner
        side={side}
        align={align}
        sideOffset={sideOffset}
        alignOffset={alignOffset}
        collisionPadding={collisionPadding}
        anchor={anchor}
        className={cn('z-50', positionerClassName)}
      >
        <BaseMenu.Popup
          ref={ref}
          finalFocus={finalFocus}
          className={cn(menuPanelClass, 'ui-popup', width, className)}
          {...rest}
        >
          {children}
        </BaseMenu.Popup>
      </Positioner>
    </BaseMenu.Portal>
  )
}

export function SharedMenuSubmenuPopup({
  mode,
  side = 'inline-end',
  align = 'start',
  sideOffset = 8,
  alignOffset = -5,
  collisionPadding = 8,
  width,
  className,
  positionerClassName,
  children,
  ref,
  ...rest
}: SharedMenuSubmenuContentProps & { readonly mode: 'menu' | 'context' }) {
  const Positioner = mode === 'context' ? BaseContextMenu.Positioner : BaseMenu.Positioner
  return (
    <BaseMenu.Portal>
      <Positioner
        side={side}
        align={align}
        sideOffset={sideOffset}
        alignOffset={alignOffset}
        collisionPadding={collisionPadding}
        collisionAvoidance={{ side: 'flip', align: 'shift' }}
        className={cn('z-50', positionerClassName)}
      >
        <BaseMenu.Popup
          ref={ref}
          className={cn(menuPanelClass, 'ui-submenu-popup', width, className)}
          {...rest}
        >
          {children}
        </BaseMenu.Popup>
      </Positioner>
    </BaseMenu.Portal>
  )
}

export interface SharedMenuItemProps
  extends Omit<BaseMenu.Item.Props, 'className' | 'children'> {
  readonly icon?: ReactNode
  readonly trailing?: ReactNode
  readonly checked?: boolean
  readonly danger?: boolean
  readonly className?: string
  readonly children: ReactNode
  readonly ref?: Ref<HTMLDivElement>
}

export function SharedMenuItem({
  icon,
  trailing,
  checked,
  danger = false,
  className,
  children,
  ref,
  ...rest
}: SharedMenuItemProps) {
  return (
    <BaseMenu.Item
      {...touchFeedback}
      ref={ref}
      className={cn(
        menuRowClass,
        danger
          ? 'text-danger data-[highlighted]:bg-danger/10 pointer-fine:[&:active:not([data-disabled])]:bg-danger/20'
          : 'text-ink data-[highlighted]:bg-hover-soft',
        'data-[disabled]:pointer-events-none data-[disabled]:opacity-45',
        className,
      )}
      {...rest}
    >
      <MenuRowBody
        icon={icon}
        trailing={trailing}
        danger={danger}
        indicator={
          checked ? (
            <Check size={14} strokeWidth={1.75} className="shrink-0 text-ink-2" aria-hidden="true" />
          ) : null
        }
      >
        {children}
      </MenuRowBody>
    </BaseMenu.Item>
  )
}

export interface SharedMenuCheckboxItemProps
  extends Omit<BaseMenu.CheckboxItem.Props, 'className' | 'children'> {
  readonly icon?: ReactNode
  readonly trailing?: ReactNode
  readonly variant?: 'check' | 'switch'
  readonly className?: string
  readonly children: ReactNode
  readonly ref?: Ref<HTMLDivElement>
}

export function SharedMenuCheckboxItem({
  icon,
  trailing,
  variant = 'check',
  checked,
  closeOnClick = false,
  className,
  children,
  ref,
  ...rest
}: SharedMenuCheckboxItemProps) {
  return (
    <BaseMenu.CheckboxItem
      {...touchFeedback}
      ref={ref}
      checked={checked}
      closeOnClick={closeOnClick}
      className={cn(menuRowClass, menuRowInteractiveClass, className)}
      {...rest}
    >
      <MenuRowBody
        icon={icon}
        trailing={trailing}
        indicator={
          variant === 'switch' ? (
            <SwitchTrack checked={Boolean(checked)} />
          ) : (
            <BaseMenu.CheckboxItemIndicator className="flex shrink-0 items-center text-ink-2">
              <Check size={14} strokeWidth={1.75} aria-hidden="true" />
            </BaseMenu.CheckboxItemIndicator>
          )
        }
      >
        {children}
      </MenuRowBody>
    </BaseMenu.CheckboxItem>
  )
}

export interface SharedMenuRadioItemProps
  extends Omit<BaseMenu.RadioItem.Props, 'className' | 'children'> {
  readonly icon?: ReactNode
  readonly trailing?: ReactNode
  readonly className?: string
  readonly children: ReactNode
  readonly ref?: Ref<HTMLDivElement>
}

export function SharedMenuRadioItem({
  icon,
  trailing,
  closeOnClick = true,
  className,
  children,
  ref,
  ...rest
}: SharedMenuRadioItemProps) {
  return (
    <BaseMenu.RadioItem
      {...touchFeedback}
      ref={ref}
      closeOnClick={closeOnClick}
      className={cn(menuRowClass, menuRowInteractiveClass, className)}
      {...rest}
    >
      <MenuRowBody
        icon={icon}
        trailing={trailing}
        indicator={
          <BaseMenu.RadioItemIndicator className="flex shrink-0 items-center text-ink-2">
            <Check size={14} strokeWidth={1.75} aria-hidden="true" />
          </BaseMenu.RadioItemIndicator>
        }
      >
        {children}
      </MenuRowBody>
    </BaseMenu.RadioItem>
  )
}

export interface SharedMenuSeparatorProps extends Omit<BaseMenu.Separator.Props, 'className'> {
  readonly className?: string
}

export function SharedMenuSeparator({ className, ...rest }: SharedMenuSeparatorProps) {
  return <BaseMenu.Separator className={cn(menuSeparatorClass, className)} {...rest} />
}

export interface SharedMenuLabelProps {
  readonly className?: string
  readonly children: ReactNode
}

/** Non-interactive section label usable anywhere inside a menu popup. */
export function SharedMenuLabel({ className, children }: SharedMenuLabelProps) {
  return <div className={cn(menuLabelClass, className)}>{children}</div>
}

export interface SharedMenuGroupLabelProps
  extends Omit<BaseMenu.GroupLabel.Props, 'className' | 'children'> {
  readonly className?: string
  readonly children: ReactNode
  readonly ref?: Ref<HTMLDivElement>
}

/** Accessible group label for use inside a menu group. */
export function SharedMenuGroupLabel({
  className,
  children,
  ref,
  ...rest
}: SharedMenuGroupLabelProps) {
  return (
    <BaseMenu.GroupLabel ref={ref} className={cn(menuLabelClass, className)} {...rest}>
      {children}
    </BaseMenu.GroupLabel>
  )
}

export interface SharedMenuSubmenuTriggerProps
  extends Omit<BaseMenu.SubmenuTrigger.Props, 'className' | 'children'> {
  readonly icon?: ReactNode
  readonly value?: ReactNode
  /** Renders a check instead of the submenu chevron in the trailing indicator column when selected. */
  readonly checked?: boolean
  readonly className?: string
  readonly children: ReactNode
  readonly ref?: Ref<HTMLDivElement>
}

export function SharedMenuSubmenuTrigger({
  icon,
  value,
  checked = false,
  openOnHover = true,
  delay = 0,
  className,
  children,
  ref,
  ...rest
}: SharedMenuSubmenuTriggerProps) {
  return (
    <BaseMenu.SubmenuTrigger
      {...touchFeedback}
      ref={ref}
      openOnHover={openOnHover}
      delay={delay}
      className={cn(
        menuRowClass,
        menuRowInteractiveClass,
        'data-[popup-open]:bg-hover-soft',
        className,
      )}
      {...rest}
    >
      {icon && <span className="flex shrink-0 text-ink/90">{icon}</span>}
      <span className="min-w-0 flex-1 truncate">{children}</span>
      {value && (
        <span className="max-w-[50%] truncate text-[13px] text-ink-3">{value}</span>
      )}
      <span className={cn('flex shrink-0 items-center', !checked && '-mr-0.5')}>
        {checked ? (
          <Check size={14} strokeWidth={1.75} className="shrink-0 text-ink-2" aria-hidden="true" />
        ) : (
          <ChevronRight size={14} strokeWidth={1.65} className="shrink-0 text-ink-3" aria-hidden="true" />
        )}
      </span>
    </BaseMenu.SubmenuTrigger>
  )
}
