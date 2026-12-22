import { Popover as BasePopover } from '@base-ui/react/popover'
import type { ReactNode, Ref } from 'react'
import { cn } from './cn'
import { returnFocusOnKeyboard } from './focus'
import { menuPanelClass } from './Menu'

export const Popover = BasePopover.Root
export const PopoverTrigger = BasePopover.Trigger
export const PopoverClose = BasePopover.Close
export const PopoverTitle = BasePopover.Title
export const PopoverDescription = BasePopover.Description

export interface PopoverContentProps
  extends Omit<BasePopover.Popup.Props, 'className' | 'children'> {
  readonly side?: BasePopover.Positioner.Props['side']
  readonly align?: BasePopover.Positioner.Props['align']
  readonly sideOffset?: BasePopover.Positioner.Props['sideOffset']
  readonly alignOffset?: BasePopover.Positioner.Props['alignOffset']
  readonly collisionPadding?: BasePopover.Positioner.Props['collisionPadding']
  readonly anchor?: BasePopover.Positioner.Props['anchor']
  readonly width?: string
  readonly className?: string
  readonly positionerClassName?: string
  readonly children: ReactNode
  readonly ref?: Ref<HTMLDivElement>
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
  finalFocus = returnFocusOnKeyboard,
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
        className={cn('z-50', positionerClassName)}
      >
        <BasePopover.Popup
          ref={ref}
          finalFocus={finalFocus}
          className={cn(menuPanelClass, 'ui-popup', width, className)}
          {...rest}
        >
          {children}
        </BasePopover.Popup>
      </BasePopover.Positioner>
    </BasePopover.Portal>
  )
}
