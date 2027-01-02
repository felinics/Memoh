import { Check } from 'lucide-react'
import { createContext, useContext, useId, type ReactNode, type RefObject } from 'react'
import {
  Collapse, Menu, MenuContent, MenuItem, MenuTrigger, PopoverClose,
  PopoverContent, PopoverTrigger, SelectChevron, cn, toolbarSelectClass, touchFeedback,
} from '@memohai/ui'
import { ChatPickerPopover, keepEditorFocus, mobilePickerContent } from '../ChatPickerPopover'

const ComposerMenuContext = createContext(false)

export type ComposerAnchor = RefObject<HTMLDivElement | null>

interface ComposerMenuProps {
  anchor: ComposerAnchor
  open: boolean
  onOpenChange: (open: boolean) => void
  label: string
  disabled?: boolean
  trigger: ReactNode
  triggerClassName?: string
  align?: 'start' | 'end'
  side?: 'top' | 'bottom'
  children: ReactNode
}

export function ComposerMenu({
  anchor, open, onOpenChange, label, disabled, trigger, triggerClassName, align = 'start', side = 'top', children,
}: ComposerMenuProps) {
  return (
    <ChatPickerPopover open={open} onOpenChange={onOpenChange}>
      <PopoverTrigger
        {...touchFeedback}
        data-mobile-layer-trigger
        aria-label={label}
        disabled={disabled}
        onMouseDown={keepEditorFocus}
        className={cn(
          'inline-flex size-(--phone-hit-target) shrink-0 items-center justify-center rounded-full text-ink-2 outline-none pointer-fine:active:bg-press focus-visible:bg-press data-[popup-open]:bg-press disabled:opacity-40',
          triggerClassName,
        )}
      >
        {trigger}
      </PopoverTrigger>
      <PopoverContent
        {...mobilePickerContent}
        aria-label={label}
        anchor={anchor}
        align={align}
        side={side}
        sideOffset={6}
        initialFocus={kind => kind === 'keyboard'}
        className="composer-menu flex w-[min(20rem,var(--anchor-width))] flex-col overflow-y-auto overscroll-contain rounded-(--phone-menu-radius)"
      >
        <ComposerMenuContext.Provider value={true}>
          {children}
        </ComposerMenuContext.Provider>
      </PopoverContent>
    </ChatPickerPopover>
  )
}

interface ComposerToolProps {
  label: string
  value?: string
  title?: string
  icon: ReactNode
  open: boolean
  onOpenChange: (open: boolean) => void
  disabled?: boolean
  className?: string
  width: string
  children: ReactNode
}

// Desktop has room for separate selectors. In a narrow popup, disclose each
// list in place so long names and management actions stay in the same column.
export function ComposerTool({
  label, value, title, icon, open, onOpenChange, disabled, className, width, children,
}: ComposerToolProps) {
  const id = useId()
  const inMenu = useContext(ComposerMenuContext)
  const name = value ? `${label}: ${value}` : label
  if (inMenu) {
    const expanded = open && !disabled
    return (
      <div className="shrink-0">
        <button
          {...touchFeedback}
          type="button"
          disabled={disabled}
          title={title}
          aria-expanded={expanded}
          aria-controls={id}
          aria-label={name}
          onClick={() => onOpenChange(!open)}
          className="menu-item flex min-h-(--phone-row-min-height) w-full items-center gap-2.5 px-3 text-left text-[15px] text-ink outline-none focus-visible:bg-hover-soft pointer-fine:active:bg-press disabled:opacity-60"
        >
          {icon}
          <span className="shrink-0">{label}</span>
          <span className="ml-auto truncate text-[14px] text-ink-2">{value}</span>
          {!disabled && <SelectChevron className={cn('shrink-0 motion-safe:transition-transform', expanded && 'rotate-180')} />}
        </button>
        <Collapse id={id} open={expanded} contentClassName="rounded-(--menu-item-radius) bg-control">
          {children}
        </Collapse>
      </div>
    )
  }
  return (
    <Menu open={open} onOpenChange={onOpenChange}>
      <MenuTrigger
        disabled={disabled}
        render={<button {...touchFeedback} type="button" aria-label={name} title={title} className={cn(toolbarSelectClass(), className)} />}
      >
        {icon}
        <span className="truncate">{value || label}</span>
        <SelectChevron />
      </MenuTrigger>
      <MenuContent width={width} align="start" side="top" sideOffset={6}>
        {children}
      </MenuContent>
    </Menu>
  )
}

interface ToolItemProps {
  icon?: ReactNode
  trailing?: ReactNode
  checked?: boolean
  disabled?: boolean
  closeOnClick?: boolean
  onClick?: () => void
  className?: string
  children: ReactNode
}

export function ToolItem({ closeOnClick = true, ...props }: ToolItemProps) {
  const inMenu = useContext(ComposerMenuContext)
  if (!inMenu) return <MenuItem closeOnClick={closeOnClick} {...props} />
  const { children, icon, trailing, checked, disabled, onClick } = props
  const Row = closeOnClick ? PopoverClose : 'button'
  return (
    <Row
      {...touchFeedback}
      type="button"
      disabled={disabled}
      onClick={onClick}
      aria-pressed={checked}
      className="menu-item flex min-h-(--phone-hit-target) w-full items-center gap-2 px-3 py-2 text-left text-[14px] text-ink outline-none focus-visible:bg-press pointer-fine:active:bg-press disabled:opacity-45"
    >
      {icon}
      <span className="min-w-0 flex-1 truncate">{children}</span>
      {trailing && <span className="text-[12px] text-ink-3">{trailing}</span>}
      {checked && <Check className="shrink-0" size={17} aria-hidden />}
    </Row>
  )
}
