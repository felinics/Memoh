import { ContextMenu as BaseContextMenu } from '@base-ui/react/context-menu'
import {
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

export const ContextMenu = BaseContextMenu.Root
export const ContextMenuTrigger = BaseContextMenu.Trigger
export const ContextMenuGroup = BaseContextMenu.Group
export const ContextMenuRadioGroup = BaseContextMenu.RadioGroup
export const ContextMenuSubmenu = BaseContextMenu.SubmenuRoot

export type ContextMenuContentProps = SharedMenuContentProps

export function ContextMenuContent(props: ContextMenuContentProps) {
  return <SharedMenuPopup mode="context" {...props} />
}

export type ContextMenuItemProps = SharedMenuItemProps
export const ContextMenuItem = SharedMenuItem

export type ContextMenuCheckboxItemProps = SharedMenuCheckboxItemProps
export const ContextMenuCheckboxItem = SharedMenuCheckboxItem

export type ContextMenuRadioItemProps = SharedMenuRadioItemProps
export const ContextMenuRadioItem = SharedMenuRadioItem

export type ContextMenuSeparatorProps = SharedMenuSeparatorProps
export const ContextMenuSeparator = SharedMenuSeparator

export type ContextMenuLabelProps = SharedMenuLabelProps
export const ContextMenuLabel = SharedMenuLabel

export type ContextMenuGroupLabelProps = SharedMenuGroupLabelProps
export const ContextMenuGroupLabel = SharedMenuGroupLabel

export type ContextMenuSubmenuTriggerProps = SharedMenuSubmenuTriggerProps
export const ContextMenuSubmenuTrigger = SharedMenuSubmenuTrigger

export type ContextMenuSubmenuContentProps = SharedMenuSubmenuContentProps

export function ContextMenuSubmenuContent(props: ContextMenuSubmenuContentProps) {
  return <SharedMenuSubmenuPopup mode="context" {...props} />
}
