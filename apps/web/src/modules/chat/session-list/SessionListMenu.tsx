import type { SessionGroupBy, SessionSortBy, SessionViewPrefs } from '@memohai/core/sidebar'
import {
  ActionMenu,
  Collapse,
  IconButton,
  Menu,
  MenuCheckboxItem,
  MenuContent,
  MenuItem,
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
import { ChevronDown, SlidersHorizontal } from 'lucide-react'
import { Fragment, useState } from 'react'
import { useMessages } from '@/infra/i18n'
import {
  hasCustomSessionViewPrefs,
  resolveGroupByLabel,
  resolveSortByLabel,
} from './session-list-model'

export interface SessionListMenuProps {
  readonly viewPrefs: SessionViewPrefs
  readonly onGroupByChange: (groupBy: SessionGroupBy) => void
  readonly onSortByChange: (sortBy: SessionSortBy) => void
  readonly onUnreadOnlyChange: (unreadOnly: boolean) => void
  readonly onHideScheduledRunsChange: (hideScheduledRuns: boolean) => void
  readonly onCompactListChange: (compactList: boolean) => void
  readonly onShowBotAvatarChange: (showBotAvatar: boolean) => void
}

const GROUP_OPTIONS: readonly SessionGroupBy[] = ['project', 'state', 'type', 'bot', 'off']
const SORT_OPTIONS: readonly SessionSortBy[] = ['updated_at', 'last_prompted', 'manual']

export function SessionListMenu({
  viewPrefs,
  onGroupByChange,
  onSortByChange,
  onUnreadOnlyChange,
  onHideScheduledRunsChange,
  onCompactListChange,
  onShowBotAvatarChange,
}: SessionListMenuProps) {
  const m = useMessages()
  const [open, setOpen] = useState(false)
  const [advancedOpen, setAdvancedOpen] = useState(false)

  const activeFilter = hasCustomSessionViewPrefs(viewPrefs)

  const groupLabel = m.v15_sessions_groupBy()
  const sortLabel = m.v15_sessions_sortBy()
  const advancedLabel = m.common_advanced()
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
    { id: 'unreadOnly', label: m.v15_sessions_unreadOnly(), checked: viewPrefs.unreadOnly, onChange: onUnreadOnlyChange },
    { id: 'hideScheduledRuns', label: m.v15_sessions_hideScheduledRuns(), checked: viewPrefs.hideScheduledRuns, onChange: onHideScheduledRunsChange },
    { id: 'compactList', label: m.v15_sessions_compactList(), checked: viewPrefs.compactList, onChange: onCompactListChange },
    { id: 'showBotAvatar', label: m.v15_sessions_showBotAvatar(), checked: viewPrefs.showBotAvatar, onChange: onShowBotAvatarChange },
  ].map(item => ({ ...item, submenu: advancedLabel, toggle: true, onSelect: () => item.onChange(!item.checked) }))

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
          <MenuContent side="bottom" align="start" sideOffset={6} width="w-[232px]">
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
            <MenuItem
              closeOnClick={false}
              aria-expanded={advancedOpen}
              onClick={() => setAdvancedOpen(prev => !prev)}
              trailing={
                <ChevronDown
                  size={14}
                  strokeWidth={1.65}
                  aria-hidden="true"
                  className={cn(
                    '-mr-0.5 text-ink-3 transition-transform duration-150 motion-reduce:transition-none',
                    advancedOpen && 'rotate-180',
                  )}
                />
              }
            >
              {advancedLabel}
            </MenuItem>
            <Collapse open={advancedOpen} contentClassName="pt-0.5">
              {toggles.map(item => (
                <MenuCheckboxItem
                  key={item.id}
                  variant="switch"
                  checked={item.checked}
                  disabled={!advancedOpen}
                  onCheckedChange={item.onChange}
                >
                  {item.label}
                </MenuCheckboxItem>
              ))}
            </Collapse>
          </MenuContent>
        </Menu>
      )}
    />
  )
}
