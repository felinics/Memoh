import { Dialog as BaseDialog } from '@base-ui/react/dialog';
import { X } from 'lucide-react';
import type { ComponentPropsWithRef, ReactNode, Ref } from 'react';
import { cn } from './cn';
import { returnFocusOnKeyboard } from './focus';
import { IconButton } from './IconButton';
import { useUiLabels } from './ui-labels';

export const DialogRoot = BaseDialog.Root;
export const DialogTrigger = BaseDialog.Trigger;
export const DialogPortal = BaseDialog.Portal;
export const DialogBackdrop = BaseDialog.Backdrop;
export const DialogViewport = BaseDialog.Viewport;
export const DialogPopup = BaseDialog.Popup;
export const DialogClose = BaseDialog.Close;

export type DialogSize = 'sm' | 'md' | 'lg' | 'xl' | '2xl' | '3xl';
export type DialogMobilePresentation = 'center' | 'sheet' | 'fullscreen';

const DIALOG_SIZE_CLASS: Record<DialogSize, string> = {
  sm: 'max-w-[380px]',
  md: 'max-w-[440px]',
  lg: 'max-w-[560px]',
  xl: 'max-w-[680px]',
  '2xl': 'max-w-[820px]',
  '3xl': 'max-w-[960px]',
};

// Short viewports (<= 511px tall) lack vertical budget for a pinned header and footer
// around an inner scrollable body; fall back to outer viewport scrolling.
const SHORT_VIEWPORT_VIEWPORT_CLASS = '[@media(max-height:511px)]:items-start [@media(max-height:511px)]:py-3';
const MD_SHORT_VIEWPORT_VIEWPORT_CLASS = 'md:[@media(max-height:511px)]:items-start md:[@media(max-height:511px)]:py-3';
const SHORT_VIEWPORT_POPUP_CLASS =
  '[@media(max-height:511px)]:my-auto [@media(max-height:511px)]:max-h-none [@media(max-height:511px)]:overflow-visible [@media(max-height:511px)]:has-[[data-slot=dialog-body]]:max-h-none [@media(max-height:511px)]:has-[[data-slot=dialog-body]]:overflow-visible [@media(max-height:511px)]:[&_[data-slot=dialog-body]]:flex-none [@media(max-height:511px)]:[&_[data-slot=dialog-body]]:overflow-visible [@media(max-height:511px)]:[&_[data-slot=dialog-body]_[data-slot=scroll-area-viewport]]:overflow-visible!';
const MD_SHORT_VIEWPORT_POPUP_CLASS =
  'md:[@media(max-height:511px)]:my-auto md:[@media(max-height:511px)]:max-h-none md:[@media(max-height:511px)]:overflow-visible md:[@media(max-height:511px)]:has-[[data-slot=dialog-body]]:max-h-none md:[@media(max-height:511px)]:has-[[data-slot=dialog-body]]:overflow-visible md:[@media(max-height:511px)]:[&_[data-slot=dialog-body]]:flex-none md:[@media(max-height:511px)]:[&_[data-slot=dialog-body]]:overflow-visible md:[@media(max-height:511px)]:[&_[data-slot=dialog-body]_[data-slot=scroll-area-viewport]]:overflow-visible!';

export interface DialogTitleProps extends Omit<BaseDialog.Title.Props, 'className'> {
  readonly className?: string;
  readonly ref?: Ref<HTMLHeadingElement>;
}

export function DialogTitle({ className, ref, ...rest }: DialogTitleProps) {
  return (
    <BaseDialog.Title
      ref={ref}
      className={cn(
        'text-[15.5px] leading-snug font-medium text-ink max-md:text-[16px] max-md:font-semibold',
        className,
      )}
      {...rest}
    />
  );
}

export interface DialogDescriptionProps extends Omit<BaseDialog.Description.Props, 'className'> {
  readonly className?: string;
  readonly ref?: Ref<HTMLParagraphElement>;
}

export function DialogDescription({ className, ref, ...rest }: DialogDescriptionProps) {
  return (
    <BaseDialog.Description ref={ref} className={cn('text-[13.5px] leading-relaxed text-ink-2', className)} {...rest} />
  );
}

export interface DialogHeaderProps extends ComponentPropsWithRef<'div'> {
  readonly ref?: Ref<HTMLDivElement>;
}

export function DialogHeader({ className, ref, ...rest }: DialogHeaderProps) {
  return (
    <div
      ref={ref}
      data-slot="dialog-header"
      className={cn('flex shrink-0 flex-col gap-1.5 pr-7', className)}
      {...rest}
    />
  );
}

export interface DialogContentProps extends Omit<BaseDialog.Popup.Props, 'className' | 'children'> {
  readonly placement?: 'center' | 'top';
  /** Dialog max-width rung. Defaults to `'md'` (`440px`). */
  readonly size?: DialogSize;
  readonly maxWidthClassName?: string;
  /** Mobile (`< 768px`) layout presentation: `'center'` (default), `'sheet'`, or `'fullscreen'`. */
  readonly mobilePresentation?: DialogMobilePresentation;
  /** Optional top-right close button. Defaults to `false` to support custom headers. */
  readonly showClose?: boolean;
  readonly closeLabel?: string;
  readonly backdropClassName?: string;
  readonly viewportClassName?: string;
  readonly className?: string;
  readonly children: ReactNode;
  readonly ref?: Ref<HTMLDivElement>;
}

/**
 * Composable modal dialog content container for `<DialogRoot>`.
 * Pair with `<DialogHeader>`, `<DialogTitle>`, `<DialogDescription>`, `<DialogBody>`, and `<DialogFooter>`.
 */
export function DialogContent({
  placement = 'center',
  size = 'md',
  maxWidthClassName,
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
  const labels = useUiLabels();
  const effectiveCloseLabel = closeLabel ?? labels.close;

  return (
    <BaseDialog.Portal>
      <BaseDialog.Backdrop
        forceRender
        className={cn('ui-dialog-backdrop fixed inset-0 z-50 bg-scrim', backdropClassName)}
      />
      <BaseDialog.Viewport
        data-slot="dialog-viewport"
        className={cn(
          'fixed inset-x-0 top-[var(--app-viewport-top,0px)] bottom-0 z-50 flex justify-center overflow-y-auto px-4 max-md:h-[var(--app-viewport-height,100dvh)] max-md:px-3',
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
            maxWidthClassName ?? DIALOG_SIZE_CLASS[size],
            mobilePresentation === 'center'
              ? [
                  'max-md:max-h-[calc(var(--app-viewport-height,100dvh)_-_24px_-_2_*_var(--desktop-modal-inset-y,0px))] max-md:rounded-[20px] max-md:p-4 max-md:data-[nested]:max-h-[calc(var(--app-viewport-height,100dvh)_-_40px_-_2_*_var(--desktop-modal-inset-y,0px))]',
                  SHORT_VIEWPORT_POPUP_CLASS,
                ]
              : MD_SHORT_VIEWPORT_POPUP_CLASS,
            mobilePresentation === 'sheet' &&
              'max-md:max-h-[92%] max-md:w-full max-md:max-w-none max-md:rounded-t-[var(--phone-sheet-radius,22px)] max-md:rounded-b-none max-md:border-x-0 max-md:border-b-0 max-md:px-4 max-md:pt-4 max-md:pb-[calc(max(var(--safe-bottom),16px))] max-md:data-[nested]:max-h-[88%]',
            mobilePresentation === 'fullscreen' &&
              'max-md:h-full max-md:max-h-full max-md:w-full max-md:max-w-none max-md:rounded-none max-md:border-0 max-md:bg-modal max-md:p-0 max-md:shadow-none',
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
  );
}

export interface DialogProps {
  readonly open: boolean;
  readonly onOpenChange: (open: boolean) => void;
  readonly title: ReactNode;
  readonly description?: ReactNode;
  /** Dialog max-width rung. Defaults to `'md'` (`440px`). Overridden by `maxWidthClassName` when provided. */
  readonly size?: DialogSize;
  readonly maxWidthClassName?: string;
  /** Mobile (`< 768px`) layout presentation: `'center'` (default), `'sheet'`, or `'fullscreen'`. */
  readonly mobilePresentation?: DialogMobilePresentation;
  readonly closeLabel?: string;
  /** When false, hides the corner close button and blocks backdrop/Escape dismissal (for mandatory confirmation dialogs). Defaults to `true`. */
  readonly dismissible?: boolean;
  readonly loading?: boolean;
  readonly backdropClassName?: string;
  readonly viewportClassName?: string;
  readonly initialFocus?: BaseDialog.Popup.Props['initialFocus'];
  readonly finalFocus?: BaseDialog.Popup.Props['finalFocus'];
  readonly className?: string;
  readonly children: ReactNode;
}

export function Dialog({
  open,
  onOpenChange,
  title,
  description,
  size = 'md',
  maxWidthClassName,
  mobilePresentation = 'center',
  closeLabel,
  dismissible = true,
  loading = false,
  backdropClassName,
  viewportClassName,
  initialFocus,
  finalFocus = returnFocusOnKeyboard,
  className,
  children,
}: DialogProps) {
  const labels = useUiLabels();
  const resolvedCloseLabel = closeLabel ?? labels.close;
  const closeBlocked = loading || !dismissible;

  const handleOpenChange: NonNullable<BaseDialog.Root.Props['onOpenChange']> = (nextOpen, eventDetails) => {
    if (!nextOpen && closeBlocked) {
      eventDetails.cancel();
      return;
    }
    onOpenChange(nextOpen);
  };

  return (
    <BaseDialog.Root open={open} onOpenChange={handleOpenChange} disablePointerDismissal={closeBlocked}>
      <BaseDialog.Portal>
        <BaseDialog.Backdrop
          forceRender
          className={cn('ui-dialog-backdrop fixed inset-0 z-50 bg-scrim', backdropClassName)}
        />
        <BaseDialog.Viewport
          data-slot="dialog-viewport"
          className={cn(
            'fixed inset-x-0 top-[var(--app-viewport-top,0px)] bottom-0 z-50 flex items-center justify-center overflow-y-auto p-4 max-md:h-[var(--app-viewport-height,100dvh)] max-md:p-3',
            mobilePresentation === 'center' ? SHORT_VIEWPORT_VIEWPORT_CLASS : MD_SHORT_VIEWPORT_VIEWPORT_CLASS,
            mobilePresentation === 'sheet' && 'max-md:items-end max-md:overflow-hidden max-md:p-0',
            mobilePresentation === 'fullscreen' && 'max-md:items-stretch max-md:overflow-hidden max-md:p-0',
            viewportClassName,
          )}
        >
          <BaseDialog.Popup
            initialFocus={initialFocus}
            finalFocus={finalFocus}
            data-size={size}
            data-mobile-presentation={mobilePresentation}
            className={cn(
              'surface-neutral-scope ui-dialog-popup relative flex max-h-[calc(100dvh-2rem)] w-full flex-col overflow-y-auto rounded-dialog border border-menu-border bg-dialog p-5 text-ink shadow-[var(--dialog-shadow)] outline-none data-[nested]:max-h-[min(680px,calc(100dvh-5rem))] data-[nested]:border-line-strong has-[[data-slot=dialog-body]]:overflow-hidden has-[[data-slot=dialog-body]]:[&>[data-slot=dialog-header]]:mb-0',
              maxWidthClassName ?? DIALOG_SIZE_CLASS[size],
              mobilePresentation === 'center'
                ? ['max-md:max-h-[calc(100dvh-1.5rem)] max-md:rounded-[20px] max-md:p-4', SHORT_VIEWPORT_POPUP_CLASS]
                : MD_SHORT_VIEWPORT_POPUP_CLASS,
              mobilePresentation === 'sheet' &&
                'max-md:max-h-[92%] max-md:w-full max-md:max-w-none max-md:rounded-t-[var(--phone-sheet-radius,22px)] max-md:rounded-b-none max-md:border-x-0 max-md:border-b-0 max-md:px-4 max-md:pt-4 max-md:pb-[calc(max(var(--safe-bottom),16px))] max-md:data-[nested]:max-h-[88%]',
              mobilePresentation === 'fullscreen' &&
                'max-md:h-full max-md:max-h-full max-md:w-full max-md:max-w-none max-md:rounded-none max-md:border-0 max-md:bg-modal max-md:p-0 max-md:shadow-none',
              className,
            )}
          >
            <div data-slot="dialog-header" className={cn('mb-4 flex shrink-0 flex-col gap-1.5', dismissible && 'pr-7')}>
              <DialogTitle>{title}</DialogTitle>
              {description && <DialogDescription>{description}</DialogDescription>}
            </div>
            {dismissible && (
              <IconButton
                label={resolvedCloseLabel}
                size="sm"
                disabled={loading}
                onClick={() => {
                  if (!loading) onOpenChange(false);
                }}
                className="absolute top-4 right-3.5 z-10 max-md:top-3 max-md:right-3 max-md:size-8"
              >
                <X className="size-4" strokeWidth={1.65} aria-hidden="true" />
              </IconButton>
            )}
            {children}
          </BaseDialog.Popup>
        </BaseDialog.Viewport>
      </BaseDialog.Portal>
    </BaseDialog.Root>
  );
}

export interface DialogBodyProps extends ComponentPropsWithRef<'div'> {
  /** Draw subtle top and bottom hairlines separating the scrollable body from header and footer. */
  readonly divided?: boolean;
  readonly ref?: Ref<HTMLDivElement>;
}

/**
 * Scrollable middle region inside `<Dialog>` or `<DialogContent>`. Locks the outer popup scroll
 * so the header and `<DialogFooter>` remain pinned while only body content scrolls independently.
 */
export function DialogBody({ divided = false, className, ref, children, ...rest }: DialogBodyProps) {
  return (
    <div
      ref={ref}
      data-slot="dialog-body"
      className={cn(
        '-mx-5 mt-4 min-h-0 flex-1 overflow-y-auto overscroll-y-contain px-5 pt-0.5 pb-2 max-md:-mx-4 max-md:px-4',
        divided && 'border-y border-line py-4',
        className,
      )}
      {...rest}
    >
      {children}
    </div>
  );
}

export interface DialogFooterProps extends ComponentPropsWithRef<'div'> {
  readonly ref?: Ref<HTMLDivElement>;
}

/**
 * Pinned action footer inside `<Dialog>` or `<DialogContent>`, matching mobile full-width button rhythm.
 */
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
  );
}
