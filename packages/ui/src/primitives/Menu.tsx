import { Menu as BaseMenu } from '@base-ui/react/menu';
import type { ReactElement, ReactNode } from 'react';
import { cn } from './cn';

export const Menu = BaseMenu.Root;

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

export interface MenuContentProps {
  readonly side?: 'top' | 'bottom' | 'left' | 'right';
  readonly align?: 'start' | 'center' | 'end';
  readonly sideOffset?: number;
  readonly className?: string;
  readonly children: ReactNode;
}

export function MenuContent({
  side = 'bottom',
  align = 'start',
  sideOffset = 6,
  className,
  children,
}: MenuContentProps) {
  return (
    <BaseMenu.Portal>
      <BaseMenu.Positioner side={side} align={align} sideOffset={sideOffset} className="z-50 outline-none">
        <BaseMenu.Popup
          className={cn(
            'surface-neutral-scope min-w-52 origin-[var(--transform-origin)] rounded-[var(--menu-radius)] border border-menu-border bg-raised p-1 text-ink shadow-[var(--menu-shadow)] outline-none transition-[transform,opacity] duration-150 data-[starting-style]:scale-96 data-[starting-style]:opacity-0 data-[ending-style]:scale-96 data-[ending-style]:opacity-0',
            className,
          )}
        >
          {children}
        </BaseMenu.Popup>
      </BaseMenu.Positioner>
    </BaseMenu.Portal>
  );
}

export interface MenuItemProps {
  readonly icon?: ReactNode;
  readonly trailing?: ReactNode;
  readonly danger?: boolean;
  readonly disabled?: boolean;
  readonly onClick?: () => void;
  readonly className?: string;
  readonly children: ReactNode;
}

export function MenuItem({
  icon,
  trailing,
  danger = false,
  disabled = false,
  onClick,
  className,
  children,
}: MenuItemProps) {
  return (
    <BaseMenu.Item
      disabled={disabled}
      onClick={onClick}
      className={cn(
        'flex min-h-8 w-full cursor-pointer items-center gap-2.5 rounded-[var(--radius-item)] px-2.5 py-1.5 text-left text-[13.5px] outline-none select-none data-[highlighted]:bg-hover data-[disabled]:pointer-events-none data-[disabled]:opacity-40',
        danger
          ? 'text-danger data-[highlighted]:bg-danger/10 [&:active:not([data-disabled])]:bg-danger/15'
          : 'text-ink [&:active:not([data-disabled])]:bg-press',
        className,
      )}
    >
      {icon && <span className="flex shrink-0 items-center text-ink-2">{icon}</span>}
      <span className="min-w-0 flex-1 truncate">{children}</span>
      {trailing && <span className="shrink-0 text-[12px] text-ink-3">{trailing}</span>}
    </BaseMenu.Item>
  );
}

export function MenuSeparator({ className }: { readonly className?: string }) {
  return <BaseMenu.Separator className={cn('mx-1.5 my-1 h-px bg-line', className)} />;
}

export function MenuGroupLabel({ children, className }: { readonly children: ReactNode; readonly className?: string }) {
  return (
    <div className={cn('px-2.5 py-1 text-[11.5px] font-medium text-ink-3 select-none', className)}>{children}</div>
  );
}
