import { useEffect, useRef, useState, type KeyboardEvent } from 'react'
import {
  Button,
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  Input,
} from '@memohai/ui'
import { useMessages } from '@/infra/i18n'
import { isImeComposing } from '../composer/useComposerFocusController'

export interface ChatForkDialogProps {
  readonly open: boolean
  readonly sessionTitle: string
  readonly pending?: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly onConfirm: (title: string | undefined) => void | Promise<void>
}

async function runForkConfirm(
  action: () => void | Promise<void>,
  onFinally: () => void,
): Promise<void> {
  try {
    await action()
  } finally {
    onFinally()
  }
}

export function ChatForkDialog({
  open,
  sessionTitle,
  pending = false,
  onOpenChange,
  onConfirm,
}: ChatForkDialogProps) {
  const m = useMessages()
  const inputRef = useRef<HTMLInputElement>(null)
  const submittingRef = useRef(false)

  const resolvedSession = sessionTitle.trim() || m.chat_untitledSession()
  const defaultTitle: string = m.chat_forkDialog_defaultTitle({ session: resolvedSession })

  const [draftState, setDraftState] = useState<{
    readonly wasOpen: boolean
    readonly title: string
  }>(() => ({
    wasOpen: open,
    title: defaultTitle,
  }))

  if (open && !draftState.wasOpen) {
    setDraftState({ wasOpen: true, title: defaultTitle })
  } else if (!open && draftState.wasOpen) {
    setDraftState({ wasOpen: false, title: draftState.title })
  }

  const title = open && !draftState.wasOpen ? defaultTitle : draftState.title

  useEffect(() => {
    if (!open) return
    const frame = requestAnimationFrame(() => {
      const el = inputRef.current
      if (!el) return
      el.focus()
      el.select()
    })
    return () => {
      cancelAnimationFrame(frame)
    }
  }, [open])

  function handleOpenChange(nextOpen: boolean) {
    if (!nextOpen && (pending || submittingRef.current)) return
    onOpenChange(nextOpen)
  }

  function handleSubmit() {
    if (pending || submittingRef.current) return
    submittingRef.current = true
    const nextTitle = title.trim() || undefined
    void runForkConfirm(
      () => onConfirm(nextTitle),
      () => {
        submittingRef.current = false
      },
    )
  }

  function handleKeyDown(event: KeyboardEvent<HTMLInputElement>) {
    if (event.key !== 'Enter') return
    if (isImeComposing(event)) return
    event.preventDefault()
    handleSubmit()
  }

  return (
    <Dialog open={open} onOpenChange={handleOpenChange}>
      <DialogContent size="md" initialFocus={inputRef}>
        <DialogHeader>
          <DialogTitle>{m.chat_forkDialog_title()}</DialogTitle>
          <DialogDescription>{m.chat_forkDialog_description()}</DialogDescription>
        </DialogHeader>

        <div className="mt-4">
          <Input
            ref={inputRef}
            value={title}
            onChange={(event) => setDraftState({ wasOpen: true, title: event.target.value })}
            onKeyDown={handleKeyDown}
            placeholder={m.chat_forkDialog_namePlaceholder()}
            aria-label={m.chat_forkDialog_namePlaceholder()}
            disabled={pending}
            autoComplete="off"
          />
        </div>

        <DialogFooter>
          <Button
            type="button"
            variant="ghost"
            disabled={pending}
            onClick={() => handleOpenChange(false)}
          >
            {m.common_cancel()}
          </Button>
          <Button
            type="button"
            variant="primary"
            disabled={pending}
            loading={pending}
            onClick={handleSubmit}
          >
            {m.common_create()}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
