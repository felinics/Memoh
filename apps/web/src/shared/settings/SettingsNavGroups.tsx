import { cn } from '@memohai/ui'
import type { LucideProps } from 'lucide-react'
import { Fragment, type ComponentType, type ReactNode } from 'react'

interface SettingsNavItem<Id extends string> {
  readonly id: Id
  readonly label: string
  readonly icon: ComponentType<LucideProps>
  readonly badge?: ReactNode
}

interface SettingsNavGroupsProps<Id extends string> {
  readonly groups: readonly { readonly id: string; readonly items: readonly SettingsNavItem<Id>[] }[]
  readonly activeSection: Id
  readonly onSelect: (id: Id) => void
  readonly onHover?: (id: Id) => void
}

export function SettingsNavGroups<Id extends string>({
  groups, activeSection, onSelect, onHover,
}: SettingsNavGroupsProps<Id>) {
  function renderNavButton(item: SettingsNavItem<Id>) {
    const Icon = item.icon
    const isActive = item.id === activeSection
    return (
      <button
        key={item.id}
        type="button"
        aria-current={isActive ? 'page' : undefined}
        onPointerEnter={onHover ? () => onHover(item.id) : undefined}
        onClick={() => onSelect(item.id)}
        className={cn(
          'group/nav flex h-9 w-full items-center gap-2.5 rounded-item px-2.5 text-left text-[14px] leading-5 font-normal outline-none select-none focus-visible:ring-2 focus-visible:ring-inset focus-visible:ring-accent enabled:active:bg-rail-selected',
          isActive
            ? 'bg-rail-selected text-ink'
            : 'text-sidebar-ink hover:bg-rail-hover hover:text-ink focus-visible:bg-rail-hover',
        )}
      >
        <Icon
          size={17}
          strokeWidth={1.75}
          className={cn(
            'shrink-0',
            isActive ? 'text-ink' : 'text-sidebar-ink group-hover/nav:text-ink',
          )}
          aria-hidden="true"
        />
        <span className="truncate">{item.label}</span>
        {item.badge}
      </button>
    )
  }

  return (
    <>
      {groups.map((group, idx) => (
        <Fragment key={group.id}>
          {idx > 0 && <div className="mx-2.5 my-2.5 h-px bg-line" role="separator" />}
          <div className="flex flex-col gap-0.5">
            {group.items.map(renderNavButton)}
          </div>
        </Fragment>
      ))}
    </>
  )
}
