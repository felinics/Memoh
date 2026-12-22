import { Dialog as BaseDialog } from '@base-ui/react/dialog'
import { X } from 'lucide-react'
import type { ComponentPropsWithRef, ReactNode, Ref } from 'react'
import { cn } from './cn'
import { returnFocusOnKeyboard } from './focus'
import { IconButton } from './IconButton'
import { ScrollArea } from './ScrollArea'
import { useUiLabels } from './ui-labels'

export const Dialog = BaseDialog.Root
export const DialogTrigger = BaseDialog.Trigger
export const DialogPortal = BaseDialog.Portal
export const DialogClose = BaseDialog.Close

export type DialogSize = 'sm' | 'md' | 'lg' | 'xl' | '2xl' | '3xl'
export type DialogMobilePresentation = 'sheet' | 'fullscreen' | 'center'

const DIALOG_SIZE_CLASS: Record<DialogSize, string> = {
  sm: 'max-w-[380px]',
  md: 'max-w-[440px]',
  lg: 'max-w-[560px]',
  xl: 'max-w-[680px]',
  '2xl': 'max-w-[820px]',
  '3xl': 'max-w-[960px]',
}

// Short viewports (<= 511px tall) lack vertical budget for a pinned header +
// footer around an inner ScrollArea; fall back to outer viewport scrolling.
// Centered dialogs apply at all widths; fullscreen/sheet dialogs only apply at
// desktop widths (md:) where they render as centered modals.
const SHORT_VIEWPORT_VIEWPORT_CLASS =
  '[@media(max-height:511px)]:items-start [@media(max-height:511px)]:py-3'
const MD_SHORT_VIEWPORT_VIEWPORT_CLASS =
  'md:[@media(max-height:511px)]:items-start md:[@media(max-height:511px)]:py-3'
const SHORT_VIEWPORT_POPUP_CLASS =
  '[@media(max-height:511px)]:my-auto [@media(max-height:511px)]:has-[[data-slot=dialog-body]]:max-h-none [@media(max-height:511px)]:has-[[data-slot=dialog-body]]:data-[nested]:max-h-none [@media(max-height:511px)]:has-[[data-slot=dialog-body]]:overflow-visible [@media(max-height:511px)]:[&_[data-slot=dialog-body]]:flex-none [@media(max-height:511px)]:[&_[data-slot=dialog-body]]:overflow-visible [@media(max-height:511px)]:[&_[data-slot=dialog-body]_[data-slot=scroll-area-viewport]]:overflow-visible!'
const MD_SHORT_VIEWPORT_POPUP_CLASS =
  'md:[@media(max-height:511px)]:my-auto md:[@media(max-height:511px)]:has-[[data-slot=dialog-body]]:max-h-none md:[@media(max-height:511px)]:has-[[data-slot=dialog-body]]:data-[nested]:max-h-none md:[@media(max-height:511px)]:has-[[data-slot=dialog-body]]:overflow-visible md:[@media(max-height:511px)]:[&_[data-slot=dialog-body]]:flex-none md:[@media(max-height:511px)]:[&_[data-slot=dialog-body]]:overflow-visible md:[@media(max-height:511px)]:[&_[data-slot=dialog-body]_[data-slot=scroll-area-viewport]]:overflow-visible!'

export interface DialogBackdropProps extends Omit<BaseDialog.Backdrop.Props, 'className'> {
  readonly className?: string
  readonly ref?: Ref<HTMLDivElement>
}

export function DialogBackdrop({
  className,
  forceRender = true,
  ref,
  ...rest
}: DialogBackdropProps) {
  return (
    <BaseDialog.Backdrop
      ref={ref}
      forceRender={forceRender}
      className={cn('ui-dialog-backdrop fixed inset-0 z-50 bg-scrim', className)}
      {...rest}
    />
  )
}

export interface DialogContentProps
  extends Omit<BaseDialog.Popup.Props, 'className' | 'children'> {
  readonly placement?: 'center' | 'top'
  /** Dialog max-width rung. Defaults to `'md'` (`440px`) for backwards compatibility. */
  readonly size?: DialogSize
  /** Mobile (<768px) layout: `'sheet'` (default bottom sheet), `'fullscreen'`, or `'center'`. */
  readonly mobilePresentation?: DialogMobilePresentation
  /** Optional top-right close button. Defaults to `false` to preserve legacy custom headers. */
  readonly showClose?: boolean
  readonly closeLabel?: string
  readonly backdropClassName?: string
  readonly viewportClassName?: string
  readonly className?: string
  readonly children: ReactNode
  readonly ref?: Ref<HTMLDivElement>
}

/**
 * Modal dialog container built on Base UI Dialog (110ms entrance, Focus Trap, Esc close, scrim,
 * focus restoration, and .surface-neutral-scope isolation).
 *
 * Pair with `<DialogHeader>`, `<DialogBody>`, and `<DialogFooter>` for long forms/tables where
 * header and footer stay pinned while only `<DialogBody>` scrolls.
 */
export function DialogContent({
  placement = 'center',
  size = 'md',
  mobilePresentation = 'center',
  showClose = false,
  closeLabel,
  backdropClassName,
  viewportClassName,
  className,
  finalFocus = returnFocusOnKeyboard,
  children,
  ref,
  ...rest
}: DialogContentProps) {
  const labels = useUiLabels()
  const effectiveCloseLabel = closeLabel ?? labels.close

  return (
    <BaseDialog.Portal>
      <DialogBackdrop className={backdropClassName} />
      <BaseDialog.Viewport
        className={cn(
          'fixed inset-x-0 bottom-0 top-[var(--app-viewport-top,0px)] z-50 flex justify-center overflow-y-auto px-4 max-md:h-[var(--app-viewport-height,100dvh)] max-md:px-3',
          placement === 'top'
            ? 'ui-dialog-viewport-top items-start pb-[calc(1rem_+_var(--desktop-modal-inset-y,0px))] max-md:items-center max-md:py-[calc(0.75rem_+_var(--desktop-modal-inset-y,0px))]'
            : 'items-center py-[calc(1rem_+_var(--desktop-modal-inset-y,0px))] max-md:py-[calc(0.75rem_+_var(--desktop-modal-inset-y,0px))]',
          mobilePresentation === 'center' ? SHORT_VIEWPORT_VIEWPORT_CLASS : MD_SHORT_VIEWPORT_VIEWPORT_CLASS,
          mobilePresentation === 'sheet' && 'max-md:items-end max-md:overflow-hidden max-md:p-0',
          mobilePresentation === 'fullscreen' && 'max-md:items-stretch max-md:overflow-hidden max-md:p-0',
          viewportClassName,
        )}
      >
        <BaseDialog.Popup
          ref={ref}
          finalFocus={finalFocus}
          data-size={size}
          data-mobile-presentation={mobilePresentation}
          className={cn(
            'surface-neutral-scope ui-dialog-popup relative flex max-h-[calc(100dvh_-_2rem_-_2_*_var(--desktop-modal-inset-y,0px))] w-full flex-col overflow-y-auto rounded-dialog border border-menu-border bg-dialog p-5 text-ink shadow-[var(--dialog-shadow)] outline-none data-[nested]:max-h-[min(680px,calc(100dvh_-_5rem_-_2_*_var(--desktop-modal-inset-y,0px)))] data-[nested]:border-line-strong has-[[data-slot=dialog-body]]:overflow-hidden',
            DIALOG_SIZE_CLASS[size],
            mobilePresentation === 'center'
              ? [
                  'max-md:max-h-[calc(var(--app-viewport-height,100dvh)_-_24px_-_2_*_var(--desktop-modal-inset-y,0px))] max-md:rounded-[20px] max-md:p-4 max-md:data-[nested]:max-h-[calc(var(--app-viewport-height,100dvh)_-_40px_-_2_*_var(--desktop-modal-inset-y,0px))]',
                  SHORT_VIEWPORT_POPUP_CLASS,
                ]
              : MD_SHORT_VIEWPORT_POPUP_CLASS,
            mobilePresentation === 'sheet'
              && 'max-md:max-h-[92%] max-md:w-full max-md:max-w-none max-md:rounded-t-[var(--phone-sheet-radius,22px)] max-md:rounded-b-none max-md:border-x-0 max-md:border-b-0 max-md:px-4 max-md:pt-4 max-md:pb-[calc(max(var(--safe-bottom),16px))] max-md:data-[nested]:max-h-[88%]',
            mobilePresentation === 'fullscreen'
              && 'max-md:h-full max-md:max-h-full max-md:w-full max-md:max-w-none max-md:rounded-none max-md:border-0 max-md:bg-modal max-md:p-0 max-md:shadow-none',
            className,
          )}
          {...rest}
        >
          {showClose && (
            <BaseDialog.Close
              render={
                <IconButton
                  label={effectiveCloseLabel}
                  size="sm"
                  tip={false}
                  className="absolute top-4 right-3.5 z-10 max-md:top-3 max-md:right-3 max-md:size-8"
                >
                  <X size={16} strokeWidth={1.65} aria-hidden="true" />
                </IconButton>
              }
            />
          )}
          {children}
        </BaseDialog.Popup>
      </BaseDialog.Viewport>
    </BaseDialog.Portal>
  )
}

export type DialogHeaderProps = ComponentPropsWithRef<'div'>

export function DialogHeader({ className, ref, ...rest }: DialogHeaderProps) {
  return (
    <div
      ref={ref}
      data-slot="dialog-header"
      className={cn('flex shrink-0 flex-col gap-1.5 pr-7', className)}
      {...rest}
    />
  )
}

export interface DialogBodyProps extends ComponentPropsWithRef<'div'> {
  /** Draw subtle top/bottom hairlines separating the scrollable body from header/footer. */
  readonly divided?: boolean
  readonly viewportClassName?: string
}

/**
 * Scrollable middle region inside `<DialogContent>`. Locks the dialog popup's outer scroll so
 * `<DialogHeader>` and `<DialogFooter>` remain pinned while body content scrolls.
 */
export function DialogBody({
  divided = false,
  className,
  viewportClassName,
  ref,
  children,
  ...rest
}: DialogBodyProps) {
  return (
    <ScrollArea
      data-slot="dialog-body"
      overscroll="y"
      viewportRef={ref}
      className={cn('-mx-5 mt-4 min-h-0 flex-1 max-md:-mx-4', divided && 'border-y border-line')}
      viewportClassName={cn('px-5 pt-0.5 pb-2 max-md:px-4', divided && 'py-4', viewportClassName)}
    >
      <div className={cn('min-w-0', className)} {...rest}>
        {children}
      </div>
    </ScrollArea>
  )
}

export interface DialogTitleProps extends Omit<BaseDialog.Title.Props, 'className'> {
  readonly className?: string
  readonly ref?: Ref<HTMLHeadingElement>
}

export function DialogTitle({ className, ref, ...rest }: DialogTitleProps) {
  return (
    <BaseDialog.Title
      ref={ref}
      className={cn('text-[15.5px] leading-snug font-medium text-ink max-md:text-[16px] max-md:font-semibold', className)}
      {...rest}
    />
  )
}

export interface DialogDescriptionProps
  extends Omit<BaseDialog.Description.Props, 'className'> {
  readonly className?: string
  readonly ref?: Ref<HTMLParagraphElement>
}

export function DialogDescription({ className, ref, ...rest }: DialogDescriptionProps) {
  return (
    <BaseDialog.Description
      ref={ref}
      className={cn('text-[13.5px] leading-relaxed text-ink-2', className)}
      {...rest}
    />
  )
}

export type DialogFooterProps = ComponentPropsWithRef<'div'>

export function DialogFooter({ className, ref, ...rest }: DialogFooterProps) {
  return (
    <div
      ref={ref}
      data-slot="dialog-footer"
      className={cn(
        'mt-5 flex shrink-0 items-center justify-end gap-2 max-md:mt-4 max-md:gap-2 max-md:[&>button]:h-10 max-md:[&>button]:flex-1',
        className,
      )}
      {...rest}
    />
  )
}
