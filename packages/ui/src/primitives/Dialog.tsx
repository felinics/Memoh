import { Dialog as BaseDialog } from '@base-ui/react/dialog';
import { X } from 'lucide-react';
import type { ComponentPropsWithRef, ReactNode, Ref } from 'react';
import { cn } from './cn';
import { returnFocusOnKeyboard } from './focus';
import { IconButton } from './IconButton';
import { useUiLabels } from './ui-labels';

export const DialogRoot = BaseDialog.Root;
export const DialogPortal = BaseDialog.Portal;
export const DialogBackdrop = BaseDialog.Backdrop;
export const DialogViewport = BaseDialog.Viewport;
export const DialogPopup = BaseDialog.Popup;
export const DialogTitle = BaseDialog.Title;
export const DialogDescription = BaseDialog.Description;
export const DialogClose = BaseDialog.Close;

export type DialogSize = 'sm' | 'md' | 'lg' | 'xl' | '2xl' | '3xl';
export type DialogMobilePresentation = 'center' | 'sheet';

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
  '[@media(max-height:511px)]:my-auto [@media(max-height:511px)]:max-h-none [@media(max-height:511px)]:overflow-visible [@media(max-height:511px)]:has-[[data-slot=dialog-body]]:max-h-none [@media(max-height:511px)]:has-[[data-slot=dialog-body]]:overflow-visible [@media(max-height:511px)]:[&_[data-slot=dialog-body]]:flex-none [@media(max-height:511px)]:[&_[data-slot=dialog-body]]:overflow-visible';
const MD_SHORT_VIEWPORT_POPUP_CLASS =
  'md:[@media(max-height:511px)]:my-auto md:[@media(max-height:511px)]:max-h-none md:[@media(max-height:511px)]:overflow-visible md:[@media(max-height:511px)]:has-[[data-slot=dialog-body]]:max-h-none md:[@media(max-height:511px)]:has-[[data-slot=dialog-body]]:overflow-visible md:[@media(max-height:511px)]:[&_[data-slot=dialog-body]]:flex-none md:[@media(max-height:511px)]:[&_[data-slot=dialog-body]]:overflow-visible';

export interface DialogProps {
  readonly open: boolean;
  readonly onOpenChange: (open: boolean) => void;
  readonly title: ReactNode;
  readonly description?: ReactNode;
  /** Dialog max-width rung. Defaults to `'md'` (`440px`). Overridden by `maxWidthClassName` when provided. */
  readonly size?: DialogSize;
  readonly maxWidthClassName?: string;
  /** Mobile (`< 768px`) layout presentation: `'center'` (default) or `'sheet'` bottom sheet. */
  readonly mobilePresentation?: DialogMobilePresentation;
  readonly closeLabel?: string;
  /** When false, hides the corner close button and blocks backdrop/Escape dismissal (for mandatory confirmation dialogs). Defaults to `true`. */
  readonly dismissible?: boolean;
  readonly loading?: boolean;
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
        <BaseDialog.Backdrop forceRender className="ui-dialog-backdrop fixed inset-0 z-50 bg-scrim" />
        <BaseDialog.Viewport
          data-slot="dialog-viewport"
          className={cn(
            'fixed inset-x-0 top-[var(--app-viewport-top,0px)] bottom-0 z-50 flex items-center justify-center overflow-y-auto p-4 max-md:h-[var(--app-viewport-height,100dvh)] max-md:p-3',
            mobilePresentation === 'center' ? SHORT_VIEWPORT_VIEWPORT_CLASS : MD_SHORT_VIEWPORT_VIEWPORT_CLASS,
            mobilePresentation === 'sheet' && 'max-md:items-end max-md:overflow-hidden max-md:p-0',
          )}
        >
          <BaseDialog.Popup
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
              className,
            )}
          >
            <div data-slot="dialog-header" className={cn('mb-4 flex shrink-0 flex-col gap-1.5', dismissible && 'pr-7')}>
              <BaseDialog.Title className="text-[15.5px] leading-snug font-medium text-ink max-md:text-[16px] max-md:font-semibold">
                {title}
              </BaseDialog.Title>
              {description && (
                <BaseDialog.Description className="text-[13.5px] leading-relaxed text-ink-2">
                  {description}
                </BaseDialog.Description>
              )}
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
 * Scrollable middle region inside `<Dialog>`. Locks the outer popup scroll so the header and
 * `<DialogFooter>` remain pinned while only body content scrolls independently.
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
 * Pinned action footer inside `<Dialog>`, matching mobile full-width button rhythm.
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
