import type { SessionGroupBy, SessionSortBy, SessionViewPrefs } from '@memohai/core/sidebar'
import {
  ActionMenu,
  IconButton,
  Menu,
  MenuCheckboxItem,
  MenuContent,
  MenuRadioGroup,
  MenuRadioItem,
  MenuSeparator,
  MenuSubmenu,
  MenuSubmenuContent,
  MenuSubmenuTrigger,
  MenuTrigger,
  Tooltip,
  cn,
} from '@memohai/ui'
import { SlidersHorizontal } from 'lucide-react'
import { Fragment, useState } from 'react'
import { useMessages } from '@/infra/i18n'
import {
  hasCustomSessionViewPrefs,
  resolveGroupByLabel,
  resolveSortByLabel,
} from './session-list-model'

export interface SessionListMenuProps {
  readonly viewPrefs: SessionViewPrefs
  readonly includeArchived: boolean
  readonly onIncludeArchivedChange: (include: boolean) => void
  readonly onGroupByChange: (groupBy: SessionGroupBy) => void
  readonly onSortByChange: (sortBy: SessionSortBy) => void
  readonly onCompactListChange: (compactList: boolean) => void
}

const GROUP_OPTIONS: readonly SessionGroupBy[] = ['state', 'off']
const SORT_OPTIONS: readonly SessionSortBy[] = ['updated_at', 'manual']

export function SessionListMenu({
  viewPrefs,
  includeArchived,
  onIncludeArchivedChange,
  onGroupByChange,
  onSortByChange,
  onCompactListChange,
}: SessionListMenuProps) {
  const m = useMessages()
  const [open, setOpen] = useState(false)
  const activeFilter = includeArchived || hasCustomSessionViewPrefs(viewPrefs)

  const groupLabel = m.v15_sessions_groupBy()
  const sortLabel = m.v15_sessions_sortBy()
  const groups = GROUP_OPTIONS.map(id => ({
    id,
    submenu: groupLabel,
    label: resolveGroupByLabel(id, m),
    checked: viewPrefs.groupBy === id,
    onSelect: () => onGroupByChange(id),
  }))
  const sorting = SORT_OPTIONS.map(id => ({
    id,
    submenu: sortLabel,
    label: resolveSortByLabel(id, m),
    checked: viewPrefs.sortBy === id,
    onSelect: () => onSortByChange(id),
  }))
  const toggles = [
    { id: 'compactList', label: m.v15_sessions_compactList(), checked: viewPrefs.compactList, onChange: onCompactListChange },
    { id: 'includeArchived', label: m.chat_session_showArchived(), checked: includeArchived, onChange: onIncludeArchivedChange },
  ].map(item => ({ ...item, toggle: true, onSelect: () => item.onChange(!item.checked) }))

  return (
    <ActionMenu
      trigger={
        <IconButton
          label={m.v15_sessions_groupAndSort()}
          size="sm"
          tip={false}
          className={cn('transition-none', activeFilter && 'text-ink')}
        >
          <SlidersHorizontal size={15} strokeWidth={1.65} />
        </IconButton>
      }
      items={[...groups, ...sorting, ...toggles]}
      renderWeb={trigger => (
        <Menu open={open} onOpenChange={setOpen}>
          <Tooltip label={m.v15_sessions_groupAndSort()} disabled={open} render={<MenuTrigger render={trigger} />} />
          <MenuContent side="bottom" align="start" sideOffset={6} width="w-[min(19rem,var(--available-width))]">
            {[groups, sorting].map(options => {
              const selected = options.find(item => item.checked)
              const label = options[0].submenu
              return (
                <MenuSubmenu key={label}>
                  <MenuSubmenuTrigger value={selected?.label}>{label}</MenuSubmenuTrigger>
                  <MenuSubmenuContent width="w-[172px]">
                    <MenuRadioGroup
                      value={selected?.id}
                      onValueChange={value => options.find(item => item.id === value)?.onSelect()}
                    >
                      {options.map(item => (
                        <Fragment key={item.id}>
                          {item.id === 'off' && <MenuSeparator />}
                          <MenuRadioItem value={item.id} closeOnClick={false}>{item.label}</MenuRadioItem>
                        </Fragment>
                      ))}
                    </MenuRadioGroup>
                  </MenuSubmenuContent>
                </MenuSubmenu>
              )
            })}
            <MenuSeparator />
            {toggles.map(item => (
              <MenuCheckboxItem
                key={item.id}
                variant="switch"
                checked={item.checked}
                closeOnClick={false}
                onCheckedChange={item.onChange}
              >
                {item.label}
              </MenuCheckboxItem>
            ))}
          </MenuContent>
        </Menu>
      )}
    />
  )
}
