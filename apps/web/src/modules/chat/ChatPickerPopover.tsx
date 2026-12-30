import type { MouseEvent, ReactNode } from 'react'
import { Popover } from '@memohai/ui'

// A tap on a picker should not blur the draft. Real inputs (including search)
// and keyboard navigation still own their normal focus behavior.
export function keepEditorFocus(event: MouseEvent<HTMLElement>) {
  if (document.activeElement instanceof HTMLTextAreaElement
    && !(event.target as Element).closest('input, textarea, [contenteditable="true"]')) {
    event.preventDefault()
  }
}

// Android Back dismisses the top popup via Escape. Restore keyboard focus
// only if it left the editor, otherwise focusing the trigger closes the IME.
export const mobilePickerContent = {
  'data-mobile-back-history': true,
  onMouseDown: keepEditorFocus,
  finalFocus: (kind: string) => kind === 'keyboard' && !(document.activeElement instanceof HTMLTextAreaElement),
}

interface ChatPickerPopoverProps {
  open: boolean
  onOpenChange: (open: boolean) => void
  children: ReactNode
}

export function ChatPickerPopover({ open, onOpenChange, children }: ChatPickerPopoverProps) {
  return (
    <Popover
      modal={false}
      open={open}
      onOpenChange={(next, details) => {
        // Focus can leave the button before the sibling's click. Let that
        // trigger replace the same history entry without queuing a Back.
        const target = details.reason === 'focus-out' && details.event instanceof FocusEvent
          ? details.event.relatedTarget
          : details.reason === 'outside-press' ? details.event.target : null
        if (!next && target instanceof Element && target.closest('[data-mobile-layer-trigger]:enabled')) {
          details.cancel()
          return
        }
        onOpenChange(next)
      }}
    >
      {children}
    </Popover>
  )
}
