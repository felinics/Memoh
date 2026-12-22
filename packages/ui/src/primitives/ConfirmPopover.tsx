import { useState, type ReactElement, type ReactNode } from 'react'
import { Button } from './Button'
import { cn } from './cn'
import { Popover, PopoverContent, PopoverTrigger, type PopoverContentProps } from './Popover'
import { useUiLabels } from './ui-labels'

export interface ConfirmPopoverProps {
  readonly title: ReactNode
  readonly description?: ReactNode
  readonly icon?: ReactNode
  readonly confirmLabel?: string
  readonly cancelLabel?: string
  readonly destructive?: boolean
  readonly loading?: boolean
  readonly disabled?: boolean
  readonly onConfirm: () => void | Promise<void>
  readonly open?: boolean
  readonly onOpenChange?: (open: boolean) => void
  readonly side?: PopoverContentProps['side']
  readonly align?: PopoverContentProps['align']
  readonly sideOffset?: PopoverContentProps['sideOffset']
  readonly className?: string
  /** Trigger element attached via Base UI `render` (never `asChild`). */
  readonly trigger?: ReactElement
  readonly children?: ReactElement
}

/**
 * Lightweight anchored confirmation bubble built on `Popover` + `Button`.
 * Prefer this over a full `AlertDialog` for inline destructive row actions (delete, revoke, disconnect).
 */
export function ConfirmPopover({
  title,
  description,
  icon,
  confirmLabel,
  cancelLabel,
  destructive = false,
  loading = false,
  disabled = false,
  onConfirm,
  open: controlledOpen,
  onOpenChange,
  side = 'bottom',
  align = 'end',
  sideOffset = 6,
  className,
  trigger,
  children,
}: ConfirmPopoverProps) {
  const labels = useUiLabels()
  const [uncontrolledOpen, setUncontrolledOpen] = useState(false)
  const [submitting, setSubmitting] = useState(false)

  const isControlled = controlledOpen !== undefined
  const open = isControlled ? controlledOpen : uncontrolledOpen
  const isBusy = loading || submitting

  function setOpen(nextOpen: boolean) {
    if (!nextOpen && isBusy) return
    if (!isControlled) {
      setUncontrolledOpen(nextOpen)
    }
    onOpenChange?.(nextOpen)
  }

  async function handleConfirm() {
    if (isBusy) return
    try {
      const result = onConfirm()
      if (result && typeof (result as PromiseLike<void>).then === 'function') {
        setSubmitting(true)
        await result
      }
      if (!isControlled) {
        setUncontrolledOpen(false)
      }
      onOpenChange?.(false)
    } finally {
      setSubmitting(false)
    }
  }

  const triggerElement = trigger ?? children

  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger disabled={disabled} render={triggerElement} />
      <PopoverContent
        side={side}
        align={align}
        sideOffset={sideOffset}
        className={cn('w-72 max-w-[calc(100vw-2rem)] p-4', className)}
      >
        <div className="space-y-3">
          <div className="flex items-start gap-2">
            {icon && <span className="mt-0.5 flex shrink-0 items-center">{icon}</span>}
            <p className="min-w-0 text-[13.5px] leading-snug font-medium text-ink">{title}</p>
          </div>

          {description && (
            <p className="text-[12.5px] leading-relaxed text-ink-2">{description}</p>
          )}

          <div className="flex flex-wrap items-center justify-end gap-2 pt-0.5">
            <Button
              type="button"
              variant="ghost"
              size="sm"
              disabled={isBusy}
              onClick={() => setOpen(false)}
            >
              {cancelLabel ?? labels.cancel}
            </Button>
            <Button
              type="button"
              size="sm"
              variant={destructive ? 'danger' : 'primary'}
              loading={isBusy}
              onClick={() => {
                void handleConfirm()
              }}
            >
              {confirmLabel ?? labels.confirm}
            </Button>
          </div>
        </div>
      </PopoverContent>
    </Popover>
  )
}
