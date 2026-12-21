import { Menu as BaseMenu } from '@base-ui/react/menu';
import { Check, ChevronRight } from 'lucide-react';
import type { ReactElement, ReactNode, Ref } from 'react';
import { cn } from './cn';
import { returnFocusOnKeyboard } from './focus';

export const menuPanelClass =
  'menu-panel surface-neutral-scope z-50 rounded-[var(--menu-radius)] border border-menu-border bg-raised p-[var(--menu-pad)] text-ink shadow-[var(--menu-shadow)] outline-none';

export const menuRowClass =
  'menu-item flex h-[34px] max-md:min-h-[var(--phone-menu-item-min-height,44px)] w-full cursor-pointer items-center gap-2.5 px-2.5 text-left text-[14px] leading-5 text-ink outline-none select-none';

export const menuSeparatorClass = 'mx-2 my-[var(--menu-pad)] h-px bg-line';

export const menuLabelClass = 'px-2.5 pt-1.5 pb-1 text-[12.5px] text-ink-3 select-none';

export const Menu = BaseMenu.Root;
export const MenuSubmenu = BaseMenu.SubmenuRoot;

export interface MenuTriggerProps {
  readonly render: ReactElement;
  readonly className?: string;
  readonly children?: ReactNode;
}

export function MenuTrigger({ render, className, children }: MenuTriggerProps) {
  return (
    <BaseMenu.Trigger render={render} className={className}>
      {children}
    </BaseMenu.Trigger>
  );
}

export interface MenuContentProps extends Omit<BaseMenu.Popup.Props, 'className' | 'children'> {
  readonly side?: BaseMenu.Positioner.Props['side'];
  readonly align?: BaseMenu.Positioner.Props['align'];
  readonly sideOffset?: BaseMenu.Positioner.Props['sideOffset'];
  readonly alignOffset?: BaseMenu.Positioner.Props['alignOffset'];
  readonly collisionPadding?: BaseMenu.Positioner.Props['collisionPadding'];
  readonly className?: string;
  readonly positionerClassName?: string;
  readonly children: ReactNode;
  readonly ref?: Ref<HTMLDivElement>;
}

export function MenuContent({
  side = 'bottom',
  align = 'start',
  sideOffset = 6,
  alignOffset = 0,
  collisionPadding = 8,
  finalFocus = returnFocusOnKeyboard,
  className,
  positionerClassName,
  children,
  ref,
  ...rest
}: MenuContentProps) {
  return (
    <BaseMenu.Portal>
      <BaseMenu.Positioner
        side={side}
        align={align}
        sideOffset={sideOffset}
        alignOffset={alignOffset}
        collisionPadding={collisionPadding}
        className={cn('z-50 outline-none', positionerClassName)}
      >
        <BaseMenu.Popup
          ref={ref}
          finalFocus={finalFocus}
          className={cn(menuPanelClass, 'ui-popup min-w-52', className)}
          {...rest}
        >
          {children}
        </BaseMenu.Popup>
      </BaseMenu.Positioner>
    </BaseMenu.Portal>
  );
}

export interface MenuItemProps extends Omit<BaseMenu.Item.Props, 'className' | 'children'> {
  readonly icon?: ReactNode;
  readonly trailing?: ReactNode;
  readonly checked?: boolean;
  readonly danger?: boolean;
  readonly disabled?: boolean;
  readonly className?: string;
  readonly children: ReactNode;
  readonly ref?: Ref<HTMLDivElement>;
}

export function MenuItem({
  icon,
  trailing,
  checked = false,
  danger = false,
  disabled = false,
  className,
  children,
  ref,
  ...rest
}: MenuItemProps) {
  return (
    <BaseMenu.Item
      ref={ref}
      disabled={disabled}
      className={cn(
        menuRowClass,
        danger
          ? 'text-danger data-[highlighted]:bg-danger/10 [&:active:not([data-disabled])]:bg-danger/20'
          : 'text-ink data-[highlighted]:bg-hover-soft [&:active:not([data-disabled])]:bg-press',
        'data-[disabled]:pointer-events-none data-[disabled]:opacity-45',
        className,
      )}
      {...rest}
    >
      {icon && <span className={cn('flex shrink-0 items-center', danger ? 'text-danger' : 'text-ink/90')}>{icon}</span>}
      <span className="min-w-0 flex-1 truncate">{children}</span>
      {trailing && <span className="flex shrink-0 items-center text-[12.5px] text-ink-3 tabular-nums">{trailing}</span>}
      {checked && <Check size={14} strokeWidth={1.75} className="shrink-0 text-ink-2" aria-hidden="true" />}
    </BaseMenu.Item>
  );
}

export function MenuSeparator({ className }: { readonly className?: string }) {
  return <BaseMenu.Separator className={cn(menuSeparatorClass, className)} />;
}

export function MenuGroupLabel({ children, className }: { readonly children: ReactNode; readonly className?: string }) {
  return <div className={cn(menuLabelClass, className)}>{children}</div>;
}

export interface MenuSubmenuTriggerProps extends Omit<BaseMenu.SubmenuTrigger.Props, 'className' | 'children'> {
  readonly icon?: ReactNode;
  readonly trailing?: ReactNode;
  readonly checked?: boolean;
  readonly disabled?: boolean;
  readonly openOnHover?: boolean;
  readonly delay?: number;
  readonly closeDelay?: number;
  readonly className?: string;
  readonly children: ReactNode;
  readonly ref?: Ref<HTMLDivElement>;
}

export function MenuSubmenuTrigger({
  icon,
  trailing,
  checked = false,
  disabled = false,
  openOnHover = true,
  delay = 0,
  closeDelay = 120,
  className,
  children,
  ref,
  ...rest
}: MenuSubmenuTriggerProps) {
  return (
    <BaseMenu.SubmenuTrigger
      ref={ref}
      disabled={disabled}
      openOnHover={openOnHover}
      delay={delay}
      closeDelay={closeDelay}
      className={cn(
        menuRowClass,
        'data-[disabled]:pointer-events-none data-[disabled]:opacity-45 data-[highlighted]:bg-hover-soft data-[popup-open]:bg-hover-soft [&:active:not([data-disabled])]:bg-press',
        className,
      )}
      {...rest}
    >
      {icon && <span className="flex shrink-0 items-center text-ink/90">{icon}</span>}
      <span className="min-w-0 flex-1 truncate">{children}</span>
      {trailing && <span className="flex shrink-0 items-center text-[12.5px] text-ink-3 tabular-nums">{trailing}</span>}
      <span className={cn('flex shrink-0 items-center', !checked && '-mr-0.5')}>
        {checked ? (
          <Check size={14} strokeWidth={1.75} className="shrink-0 text-ink-2" aria-hidden="true" />
        ) : (
          <ChevronRight size={14} strokeWidth={1.65} className="shrink-0 text-ink-3" aria-hidden="true" />
        )}
      </span>
    </BaseMenu.SubmenuTrigger>
  );
}

export interface MenuSubmenuContentProps extends Omit<BaseMenu.Popup.Props, 'className' | 'children'> {
  readonly side?: BaseMenu.Positioner.Props['side'];
  readonly align?: BaseMenu.Positioner.Props['align'];
  readonly sideOffset?: BaseMenu.Positioner.Props['sideOffset'];
  readonly alignOffset?: BaseMenu.Positioner.Props['alignOffset'];
  readonly collisionPadding?: BaseMenu.Positioner.Props['collisionPadding'];
  readonly className?: string;
  readonly positionerClassName?: string;
  readonly children: ReactNode;
  readonly ref?: Ref<HTMLDivElement>;
}

export function MenuSubmenuContent({
  side = 'right',
  align = 'start',
  sideOffset = 8,
  alignOffset,
  collisionPadding = 8,
  finalFocus = returnFocusOnKeyboard,
  className,
  positionerClassName,
  children,
  ref,
  ...rest
}: MenuSubmenuContentProps) {
  const resolvedAlignOffset = alignOffset ?? (align === 'start' ? -5 : 0);
  return (
    <BaseMenu.Portal>
      <BaseMenu.Positioner
        side={side}
        align={align}
        sideOffset={sideOffset}
        alignOffset={resolvedAlignOffset}
        collisionPadding={collisionPadding}
        collisionAvoidance={{ side: 'flip', align: 'shift' }}
        className={cn('z-50 outline-none', positionerClassName)}
      >
        <BaseMenu.Popup
          ref={ref}
          finalFocus={finalFocus}
          className={cn(menuPanelClass, 'ui-submenu-popup min-w-52', className)}
          {...rest}
        >
          {children}
        </BaseMenu.Popup>
      </BaseMenu.Positioner>
    </BaseMenu.Portal>
  );
}
