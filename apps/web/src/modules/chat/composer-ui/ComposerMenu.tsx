import { createContext, type ReactNode, type RefObject } from 'react'
import { PopoverContent, PopoverTrigger, cn, touchFeedback } from '@memohai/ui'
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
