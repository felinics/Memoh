import { Check, ChevronLeft } from 'lucide-react'
import { Fragment, type ReactElement, type ReactNode } from 'react'
import { BottomSheet, BottomSheetActionItem, BottomSheetSeparator } from './BottomSheet'
import { Menu, MenuContent, MenuItem, MenuLabel, MenuSeparator, MenuTrigger, type MenuContentProps } from './Menu'
import { useUiLabels } from './ui-labels'

export interface MenuAction {
  readonly id: string
  readonly label: string
  readonly checked?: boolean
  /** A checked option is exclusive unless it switches an independent preference. */
  readonly toggle?: boolean
  readonly disabled?: boolean
  readonly destructive?: boolean
  readonly submenu?: string
  readonly icon?: ReactNode
  readonly separate?: boolean
  readonly trailing?: ReactNode
  readonly onSelect: () => void
}

type Actions = readonly (MenuAction | false | null | undefined)[]

function visibleActions(items: Actions) {
  return items.filter((item): item is MenuAction => Boolean(item))
}

export interface ActionMenuProps {
  readonly items: Actions
  readonly trigger: ReactElement
  readonly onOpenChange?: (open: boolean) => void
  readonly disabled?: boolean
  readonly title?: string
  readonly renderWeb?: (trigger: ReactElement, items: readonly MenuAction[]) => ReactNode
  readonly content?: Omit<MenuContentProps, 'children'>
}

export function ActionMenu({ items, trigger, onOpenChange, disabled, title, content, renderWeb }: ActionMenuProps) {
  const actions = visibleActions(items)
  if (renderWeb) return renderWeb(trigger, actions)
  return (
    <Menu onOpenChange={onOpenChange}>
      <MenuTrigger disabled={disabled} render={trigger} />
      <MenuContent {...content}>
        {title && <MenuLabel>{title}</MenuLabel>}
        {actions.map(item => (
          <Fragment key={item.id}>
            {item.separate && <MenuSeparator />}
            <MenuItem
              icon={item.icon}
              danger={item.destructive}
              checked={item.checked}
              disabled={item.disabled}
              onClick={item.onSelect}
            >
              {item.label}
            </MenuItem>
          </Fragment>
        ))}
      </MenuContent>
    </Menu>
  )
}

export function ActionSheet({ open, onOpenChange, title, items, onBack }: {
  open: boolean
  onOpenChange: (open: boolean) => void
  title?: string
  items: Actions
  onBack?: () => void
  presentationKey?: string
}) {
  const { back } = useUiLabels()
  const actions = visibleActions(items)
  function choose(item: MenuAction) {
    onOpenChange(false)
    item.onSelect()
  }
  return (
    <BottomSheet
      open={open}
      onOpenChange={onOpenChange}
      title={onBack ? (
        <span className="inline-flex items-center gap-1.5">
          <button type="button" aria-label={back} onClick={onBack} className="-ml-2 inline-flex size-9 items-center justify-center rounded-full text-ink-2 active:bg-hover">
            <ChevronLeft size={20} strokeWidth={1.9} aria-hidden />
          </button>
          {title}
        </span>
      ) : title}
    >
      <div className="pb-2">
        {actions.map(item => (
          <Fragment key={item.id}>
            {item.separate && <BottomSheetSeparator />}
            <BottomSheetActionItem
              icon={item.icon}
              danger={item.destructive}
              trailing={item.trailing ?? (item.checked && <Check size={18} strokeWidth={2} className="text-ink" />)}
              disabled={item.disabled}
              onClick={() => choose(item)}
            >
              {item.label}
            </BottomSheetActionItem>
          </Fragment>
        ))}
      </div>
    </BottomSheet>
  )
}
