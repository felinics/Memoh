import { Popover as BasePopover } from '@base-ui/react/popover';
import type { ReactNode, Ref } from 'react';
import { cn } from './cn';

export const Popover = BasePopover.Root;
export const PopoverTrigger = BasePopover.Trigger;
export const PopoverClose = BasePopover.Close;
export const PopoverTitle = BasePopover.Title;
export const PopoverDescription = BasePopover.Description;

export interface PopoverContentProps extends Omit<BasePopover.Popup.Props, 'className' | 'children'> {
  readonly side?: BasePopover.Positioner.Props['side'];
  readonly align?: BasePopover.Positioner.Props['align'];
  readonly sideOffset?: BasePopover.Positioner.Props['sideOffset'];
  readonly alignOffset?: BasePopover.Positioner.Props['alignOffset'];
  readonly collisionPadding?: BasePopover.Positioner.Props['collisionPadding'];
  readonly anchor?: BasePopover.Positioner.Props['anchor'];
  readonly width?: string;
  readonly className?: string;
  readonly positionerClassName?: string;
  readonly children: ReactNode;
  readonly ref?: Ref<HTMLDivElement>;
}

export function PopoverContent({
  side = 'bottom',
  align = 'start',
  sideOffset = 6,
  alignOffset = 0,
  collisionPadding = 8,
  anchor,
  width,
  className,
  positionerClassName,
  children,
  ref,
  ...rest
}: PopoverContentProps) {
  return (
    <BasePopover.Portal>
      <BasePopover.Positioner
        side={side}
        align={align}
        sideOffset={sideOffset}
        alignOffset={alignOffset}
        collisionPadding={collisionPadding}
        anchor={anchor}
        className={cn('z-50 outline-none', positionerClassName)}
      >
        <BasePopover.Popup
          ref={ref}
          className={cn(
            'surface-neutral-scope ui-popup origin-[var(--transform-origin)] rounded-[var(--menu-radius)] border border-menu-border bg-raised p-2 text-ink shadow-[var(--menu-shadow)] outline-none',
            width,
            className,
          )}
          {...rest}
        >
          {children}
        </BasePopover.Popup>
      </BasePopover.Positioner>
    </BasePopover.Portal>
  );
}
