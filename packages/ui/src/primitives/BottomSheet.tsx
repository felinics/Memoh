import { Drawer as BaseDrawer } from '@base-ui/react/drawer'
import { useEffect, useLayoutEffect, useRef, useState, type ReactNode } from 'react'
import { Button } from './Button'
import { cn } from './cn'
import { Input } from './Input'
import { touchFeedback } from './touch-feedback'
import { useUiLabels } from './ui-labels'

export interface BottomSheetProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly title?: ReactNode
  readonly ariaTitle?: string
  readonly description?: ReactNode
  readonly headerAction?: ReactNode
  readonly showHandle?: boolean
  /** Back is a traversal for this sheet, not a request to dismiss a local popup. */
  readonly historyBack?: boolean
  readonly initialFocus?: BaseDrawer.Popup.Props['initialFocus']
  readonly finalFocus?: BaseDrawer.Popup.Props['finalFocus']
  readonly backdropClassName?: string
  readonly className?: string
  readonly contentClassName?: string
  readonly children: ReactNode
}

/**
 * Mobile swipe-down bottom sheet built on `@base-ui/react/drawer`.
 * Uses a 48px bottom bleed and safe-area padding so over-dragging upward never exposes a gap,
 * and disables auto-focus on open by default so virtual keyboards stay dismissed until tapped.
 */
export function BottomSheet({
  open,
  onOpenChange,
  title,
  ariaTitle,
  description,
  headerAction,
  showHandle = true,
  historyBack = false,
  initialFocus = false,
  finalFocus = false,
  backdropClassName,
  className,
  contentClassName,
  children,
}: BottomSheetProps) {
  const resolvedAriaTitle =
    ariaTitle?.trim() || (typeof title === 'string' ? title.trim() : undefined)
  const [popupEl, setPopupEl] = useState<HTMLDivElement | null>(null)
  const onOpenChangeRef = useRef(onOpenChange)

  useLayoutEffect(() => {
    onOpenChangeRef.current = onOpenChange
  })

  useEffect(() => {
    if (!open || !popupEl) return
    const onMobileBackDismiss = (event: Event) => {
      event.preventDefault()
      onOpenChangeRef.current(false)
    }
    popupEl.addEventListener('memoh:mobile-back-dismiss', onMobileBackDismiss)
    return () => {
      popupEl.removeEventListener('memoh:mobile-back-dismiss', onMobileBackDismiss)
    }
  }, [open, popupEl])

  return (
    <BaseDrawer.Root
      open={open}
      onOpenChange={(nextOpen, eventDetails) => {
        if (
          !nextOpen
          && eventDetails?.reason === 'escape-key'
          && typeof document !== 'undefined'
          && document.documentElement.dataset.mobileBackTransientDismiss === 'true'
        ) {
          eventDetails.cancel()
          return
        }
        onOpenChange(nextOpen)
      }}
      swipeDirection="down"
    >
      <BaseDrawer.Portal>
        <BaseDrawer.Backdrop
          className={cn(
            'ui-drawer-backdrop fixed inset-0 z-50 bg-scrim',
            backdropClassName,
          )}
        />
        <BaseDrawer.Viewport className="fixed inset-x-0 bottom-0 top-[var(--app-viewport-top,0px)] z-50 flex h-[var(--app-viewport-height,100dvh)] items-end justify-center overflow-hidden">
          <BaseDrawer.Popup
            ref={setPopupEl}
            initialFocus={initialFocus}
            finalFocus={finalFocus}
            data-mobile-back-managed="true"
            data-mobile-back-dismissible="true"
            data-mobile-back-history={historyBack || undefined}
            className={cn(
              'surface-neutral-scope ui-bottom-sheet relative mb-[calc(-1*var(--bleed))] flex max-h-[calc(88%+var(--bleed))] w-full flex-col overflow-hidden rounded-t-[var(--phone-sheet-radius,22px)] border-t border-menu-border bg-dialog pb-[calc(var(--safe-bottom)+var(--bleed))] text-ink shadow-[var(--dialog-shadow)] outline-none',
              className,
            )}
          >
            {showHandle && (
              <div
                aria-hidden="true"
                className="mx-auto mt-2.5 mb-1.5 h-1 w-9 shrink-0 rounded-full bg-line-strong"
              />
            )}

            {title || headerAction ? (
              <div className="flex shrink-0 items-center justify-between gap-3 px-4 pt-1 pb-2">
                <div className="min-w-0 flex-1">
                  {title ? (
                    <BaseDrawer.Title className="truncate text-[16px] leading-snug font-semibold tracking-[-0.015em] text-ink">
                      {title}
                    </BaseDrawer.Title>
                  ) : resolvedAriaTitle ? (
                    <BaseDrawer.Title className="sr-only">{resolvedAriaTitle}</BaseDrawer.Title>
                  ) : null}
                  {description && (
                    <BaseDrawer.Description className="mt-0.5 text-[13.5px] leading-snug text-ink-3">
                      {description}
                    </BaseDrawer.Description>
                  )}
                </div>
                {headerAction && (
                  <div className="flex shrink-0 items-center">{headerAction}</div>
                )}
              </div>
            ) : resolvedAriaTitle ? (
              <BaseDrawer.Title className="sr-only">{resolvedAriaTitle}</BaseDrawer.Title>
            ) : null}

            <BaseDrawer.Content
              className={cn(
                'flex min-h-0 flex-1 flex-col overflow-y-auto overscroll-contain',
                contentClassName,
              )}
            >
              {children}
            </BaseDrawer.Content>
          </BaseDrawer.Popup>
        </BaseDrawer.Viewport>
      </BaseDrawer.Portal>
    </BaseDrawer.Root>
  )
}

export interface BottomSheetActionItemProps {
  readonly icon?: ReactNode
  readonly trailing?: ReactNode
  readonly danger?: boolean
  readonly active?: boolean
  readonly disabled?: boolean
  readonly onClick?: () => void
  readonly className?: string
  readonly children: ReactNode
}

/**
 * Touch-comfortable 48px action row for mobile bottom sheets.
 */
export function BottomSheetActionItem({
  icon,
  trailing,
  danger = false,
  active = false,
  disabled = false,
  onClick,
  className,
  children,
}: BottomSheetActionItemProps) {
  return (
    <button
      {...touchFeedback}
      type="button"
      disabled={disabled}
      onClick={onClick}
      className={cn(
        'flex min-h-[var(--phone-row-min-height,48px)] w-full items-center gap-3 px-4 py-2.5 text-left text-[15px] leading-snug font-normal outline-none select-none pointer-fine:active:bg-hover-soft focus-visible:bg-hover-soft disabled:pointer-events-none disabled:opacity-45',
        danger ? 'text-danger pointer-fine:active:bg-danger/20 focus-visible:bg-danger/10' : 'text-ink pointer-fine:active:bg-press',
        active && 'bg-hover-soft font-medium',
        className,
      )}
    >
      {icon && (
        <span
          aria-hidden="true"
          className={cn(
            'grid size-5 shrink-0 place-items-center',
            danger ? 'text-danger' : 'text-ink-2',
          )}
        >
          {icon}
        </span>
      )}
      <span className="min-w-0 flex-1 truncate">{children}</span>
      {trailing && (
        <span className="flex shrink-0 items-center text-[14px] text-ink-3">{trailing}</span>
      )}
    </button>
  )
}

export function BottomSheetSeparator({ className }: { readonly className?: string }) {
  return <div role="separator" className={cn('mx-4 my-1 h-px bg-line', className)} />
}

export interface TextEditBottomSheetProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly title: string
  readonly value: string
  readonly placeholder?: string
  readonly cancelLabel?: string
  readonly saveLabel?: string
  readonly onSave: (nextValue: string) => void
}

function TextEditBottomSheetBody({
  initialValue,
  placeholder,
  cancelLabel,
  saveLabel,
  inputRef,
  onCancel,
  onSave,
}: {
  readonly initialValue: string
  readonly placeholder?: string
  readonly cancelLabel: string
  readonly saveLabel: string
  readonly inputRef: React.RefObject<HTMLInputElement | null>
  readonly onCancel: () => void
  readonly onSave: (nextValue: string) => void
}) {
  const [draft, setDraft] = useState(initialValue)

  function handleSubmit() {
    const trimmed = draft.trim()
    if (!trimmed) return
    onSave(trimmed)
  }

  return (
    <form
      onSubmit={(event) => {
        event.preventDefault()
        handleSubmit()
      }}
      className="flex flex-col gap-4 px-4 pt-1 pb-5"
    >
      <Input
        ref={inputRef}
        size="lg"
        value={draft}
        placeholder={placeholder}
        aria-label={placeholder}
        enterKeyHint="done"
        onChange={(event) => setDraft(event.target.value)}
        onKeyDown={(event) => {
          if (event.nativeEvent.isComposing || event.keyCode === 229) return
          if (event.key === 'Enter') {
            event.preventDefault()
            handleSubmit()
          }
        }}
      />
      <div className="flex items-center justify-end gap-2">
        <Button type="button" variant="secondary" size="md" className="min-h-11 px-4" onClick={onCancel}>
          {cancelLabel}
        </Button>
        <Button
          type="submit"
          variant="primary"
          size="md"
          disabled={!draft.trim()}
          className="min-h-11 px-5"
        >
          {saveLabel}
        </Button>
      </div>
    </form>
  )
}

/**
 * Dedicated mobile bottom sheet for renaming bots, bot groups, and sessions without tiny inline inputs.
 */
export function TextEditBottomSheet({
  open,
  onOpenChange,
  title,
  value,
  placeholder,
  cancelLabel,
  saveLabel,
  onSave,
}: TextEditBottomSheetProps) {
  const labels = useUiLabels()
  const inputRef = useRef<HTMLInputElement | null>(null)
  const [prevOpen, setPrevOpen] = useState(open)
  const [openKey, setOpenKey] = useState(0)

  if (open !== prevOpen) {
    setPrevOpen(open)
    if (open) {
      setOpenKey((k) => k + 1)
    }
  }

  return (
    <BottomSheet
      open={open}
      onOpenChange={onOpenChange}
      title={title}
      initialFocus={inputRef}
    >
      <TextEditBottomSheetBody
        key={openKey}
        initialValue={value}
        placeholder={placeholder}
        cancelLabel={cancelLabel ?? labels.cancel}
        saveLabel={saveLabel ?? labels.confirm}
        inputRef={inputRef}
        onCancel={() => onOpenChange(false)}
        onSave={(nextValue) => {
          onOpenChange(false)
          onSave(nextValue)
        }}
      />
    </BottomSheet>
  )
}
