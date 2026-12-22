import { Menu as BaseMenu } from '@base-ui/react/menu'
import {
  menuLabelClass,
  menuPanelClass,
  menuRowClass,
  menuSeparatorClass,
  SharedMenuCheckboxItem,
  SharedMenuGroupLabel,
  SharedMenuItem,
  SharedMenuLabel,
  SharedMenuPopup,
  SharedMenuRadioItem,
  SharedMenuSeparator,
  SharedMenuSubmenuPopup,
  SharedMenuSubmenuTrigger,
  type SharedMenuCheckboxItemProps,
  type SharedMenuContentProps,
  type SharedMenuGroupLabelProps,
  type SharedMenuItemProps,
  type SharedMenuLabelProps,
  type SharedMenuRadioItemProps,
  type SharedMenuSeparatorProps,
  type SharedMenuSubmenuContentProps,
  type SharedMenuSubmenuTriggerProps,
} from './menu-shared'

export { menuLabelClass, menuPanelClass, menuRowClass, menuSeparatorClass }

export const Menu = BaseMenu.Root
export const MenuTrigger = BaseMenu.Trigger
export const MenuGroup = BaseMenu.Group
export const MenuRadioGroup = BaseMenu.RadioGroup
export const MenuSubmenu = BaseMenu.SubmenuRoot

export type MenuContentProps = SharedMenuContentProps

export function MenuContent({
  side = 'bottom',
  align = 'start',
  sideOffset = 6,
  alignOffset = 0,
  ...rest
}: MenuContentProps) {
  return (
    <SharedMenuPopup
      mode="menu"
      side={side}
      align={align}
      sideOffset={sideOffset}
      alignOffset={alignOffset}
      {...rest}
    />
  )
}

export type MenuItemProps = SharedMenuItemProps
export const MenuItem = SharedMenuItem

export type MenuCheckboxItemProps = SharedMenuCheckboxItemProps
export const MenuCheckboxItem = SharedMenuCheckboxItem

export type MenuRadioItemProps = SharedMenuRadioItemProps
export const MenuRadioItem = SharedMenuRadioItem

export type MenuSeparatorProps = SharedMenuSeparatorProps
export const MenuSeparator = SharedMenuSeparator

export type MenuLabelProps = SharedMenuLabelProps
export const MenuLabel = SharedMenuLabel

export type MenuGroupLabelProps = SharedMenuGroupLabelProps
export const MenuGroupLabel = SharedMenuGroupLabel

export type MenuSubmenuTriggerProps = SharedMenuSubmenuTriggerProps
export const MenuSubmenuTrigger = SharedMenuSubmenuTrigger

export type MenuSubmenuContentProps = SharedMenuSubmenuContentProps

export function MenuSubmenuContent(props: MenuSubmenuContentProps) {
  return <SharedMenuSubmenuPopup mode="menu" {...props} />
}
