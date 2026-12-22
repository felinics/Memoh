import { ChevronLeft, ChevronRight, Download, X } from 'lucide-react'
import { useState, type KeyboardEvent } from 'react'
import { appKeyboardCommands, handleKeyboardShortcut, selectWebBindings } from '@memohai/core/commands'
import {
  Dialog,
  DialogClose,
  DialogContent,
  DialogTitle,
  IconButton,
  cn,
} from '@memohai/ui'
import { useMessages } from '@/infra/i18n'
import {
  activeKeyboardDialog,
  getSharedKeyboardShortcutsController,
  isImeComposingEvent,
  TEXT_INPUT_OWNER,
} from '@/infra/keyboard-context'
import { useRetainedValue } from './useRetainedValue'

export interface LightboxMediaItem {
  readonly src: string
  readonly title: string
  readonly downloadName?: string
  readonly kind?: 'image' | 'video'
}

export interface ImageLightboxDialogProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly src?: string | null
  readonly title?: string
  readonly downloadName?: string
  readonly items?: readonly LightboxMediaItem[]
  readonly activeIndex?: number
  readonly onActiveIndexChange?: (index: number) => void
}

export function ImageLightboxDialog({
  open,
  onOpenChange,
  src,
  title = '',
  downloadName,
  items,
  activeIndex,
  onActiveIndexChange,
}: ImageLightboxDialogProps) {
  const m = useMessages()
  const [uncontrolledIndex, setUncontrolledIndex] = useState(0)

  const galleryLength = items?.length ?? 0
  const isGallery = galleryLength > 1
  const rawIndex = activeIndex ?? uncontrolledIndex
  const clampedIndex =
    galleryLength > 0 ? Math.min(Math.max(0, rawIndex), galleryLength - 1) : 0
  const activeItem = galleryLength > 0 ? items?.[clampedIndex] : undefined

  const resolvedSrc = activeItem ? activeItem.src : src
  const resolvedTitle = activeItem ? activeItem.title : title
  const resolvedDownloadName = activeItem ? activeItem.downloadName : downloadName
  const resolvedKind = activeItem?.kind ?? 'image'

  const displaySrc = useRetainedValue(resolvedSrc, open)
  const displayTitle = useRetainedValue(resolvedTitle, open) ?? ''
  const displayDownloadName = useRetainedValue(resolvedDownloadName, open) ?? undefined
  const displayKind = useRetainedValue(resolvedKind, open) ?? 'image'
  const displayGalleryTotal = useRetainedValue(galleryLength, open) ?? 0
  const displayGalleryIndex = useRetainedValue(clampedIndex, open) ?? 0
  const showGalleryControls = displayGalleryTotal > 1

  function stepGallery(delta: -1 | 1) {
    if (galleryLength <= 1) return
    const nextIndex = (clampedIndex + delta + galleryLength) % galleryLength
    if (activeIndex === undefined) {
      setUncontrolledIndex(nextIndex)
    }
    onActiveIndexChange?.(nextIndex)
  }

  // React portals bubble through their parent dialogs. Claim shortcuts
  // only for the front gallery, before the dialog handles Escape (which
  // was also assignable to navigation in 1.0). Native controls keep playback.
  function handleMediaKey(event: KeyboardEvent<HTMLDivElement>) {
    if (!open || event.defaultPrevented || isImeComposingEvent(event.nativeEvent)) return
    if (event.target instanceof Element && event.target.closest(TEXT_INPUT_OWNER + ', video, audio')) return
    if (activeKeyboardDialog() !== event.currentTarget) return

    const controller = getSharedKeyboardShortcutsController()
    const bindings = selectWebBindings(controller.getEffectiveBindings())
      .filter(binding => binding.scope === 'mediaLightbox')
    const handled = handleKeyboardShortcut(event.nativeEvent, {
      dispatch(command) {
        if (command === appKeyboardCommands.closeMediaLightbox) handleOpenChange(false)
        else if (isGallery && command === appKeyboardCommands.mediaLightboxPrev) stepGallery(-1)
        else if (isGallery && command === appKeyboardCommands.mediaLightboxNext) stepGallery(1)
        else return false
        return true
      },
    }, bindings, controller.platform)
    if (handled) {
      event.preventDefault()
      event.stopPropagation()
    }
  }

  function handleOpenChange(nextOpen: boolean) {
    if (!nextOpen && activeIndex === undefined) {
      setUncontrolledIndex(0)
    }
    onOpenChange(nextOpen)
  }

  const control = 'size-10 rounded-full bg-(--black-base)/40 text-scrim-ink/90 hover:bg-(--black-base)/65 hover:text-scrim-ink focus-visible:ring-2 focus-visible:ring-scrim-ink focus-visible:text-scrim-ink max-md:size-11'

  return (
    <Dialog open={open} onOpenChange={handleOpenChange}>
      <DialogContent
        backdropClassName="bg-(--black-base)/90"
        viewportClassName="overflow-hidden p-0 max-md:p-0"
        className="h-full max-h-full max-w-none items-center justify-center overflow-hidden rounded-none border-0 bg-transparent p-0 shadow-none data-[nested]:max-h-full max-md:max-h-full max-md:rounded-none max-md:p-0 max-md:data-[nested]:max-h-full"
        data-keyboard-scope="mediaLightbox"
        onKeyDownCapture={handleMediaKey}
      >
        <DialogTitle className="sr-only">{displayTitle || m.common_preview()}</DialogTitle>
        <div className="absolute top-[max(12px,var(--safe-top,0px))] right-3 z-10 flex gap-2">
          {displayDownloadName && displaySrc && (
            <a
              href={displaySrc}
              download={displayDownloadName}
              aria-label={m.bots_files_download()}
              title={m.bots_files_download()}
              className={cn(control, 'grid place-items-center outline-none')}
            >
              <Download size={20} strokeWidth={1.75} aria-hidden="true" />
            </a>
          )}
          <DialogClose
            render={
              <IconButton label={m.common_close()} tip={false} className={control}>
                <X size={24} strokeWidth={1.75} aria-hidden="true" />
              </IconButton>
            }
          />
        </div>
        <DialogClose
          aria-label={m.common_close()}
          tabIndex={-1}
          className="absolute inset-0 flex cursor-zoom-out items-center justify-center outline-none"
        >
          {displayKind === 'image' && displaySrc && (
            <img
              key={displaySrc}
              src={displaySrc}
              alt={displayTitle}
              draggable={false}
              className="max-h-[90%] max-w-[90%] object-contain select-none max-md:max-w-full"
            />
          )}
        </DialogClose>
        {displayKind === 'video' && displaySrc && (
          <video key={displaySrc} controls src={displaySrc} className="relative max-h-[90%] max-w-[90%] object-contain max-md:max-w-full" />
        )}
        {showGalleryControls && (
          <>
            <IconButton
              label={m.settings_keyboard_commands_mediaLightboxPrev_label()}
              tip={false}
              onClick={() => stepGallery(-1)}
              className={cn(control, 'absolute top-1/2 left-3 -translate-y-1/2 max-md:left-1')}
            >
              <ChevronLeft size={24} strokeWidth={1.75} aria-hidden="true" />
            </IconButton>
            <IconButton
              label={m.settings_keyboard_commands_mediaLightboxNext_label()}
              tip={false}
              onClick={() => stepGallery(1)}
              className={cn(control, 'absolute top-1/2 right-3 -translate-y-1/2 max-md:right-1')}
            >
              <ChevronRight size={24} strokeWidth={1.75} aria-hidden="true" />
            </IconButton>
            <span
              aria-live="polite"
              className="pointer-events-none absolute bottom-[max(12px,var(--safe-bottom,0px))] rounded-full bg-(--black-base)/50 px-3 py-1 text-[13px] text-scrim-ink/90 tabular-nums"
            >
              {displayGalleryIndex + 1} / {displayGalleryTotal}
            </span>
          </>
        )}
      </DialogContent>
    </Dialog>
  )
}
