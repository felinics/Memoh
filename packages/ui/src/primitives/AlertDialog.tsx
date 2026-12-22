import { AlertDialog as BaseAlertDialog } from '@base-ui/react/alert-dialog'
import type { ComponentPropsWithRef, ReactNode, Ref } from 'react'
import { Button, type ButtonProps } from './Button'
import { cn } from './cn'
import { returnFocusOnKeyboard } from './focus'

export const AlertDialog = BaseAlertDialog.Root
export const AlertDialogTrigger = BaseAlertDialog.Trigger
export const AlertDialogClose = BaseAlertDialog.Close

export interface AlertDialogContentProps
  extends Omit<BaseAlertDialog.Popup.Props, 'className' | 'children'> {
  readonly backdropClassName?: string
  readonly viewportClassName?: string
  readonly className?: string
  readonly children: ReactNode
  readonly ref?: Ref<HTMLDivElement>
}

/**
 * Alert confirmation dialog built on Base UI AlertDialog (110ms entrance).
 * Requires explicit confirmation or Cancel/Esc dismissal (ignores outside pointer clicks).
 */
export function AlertDialogContent({
  backdropClassName,
  viewportClassName,
  className,
  finalFocus = returnFocusOnKeyboard,
  children,
  ref,
  ...rest
}: AlertDialogContentProps) {
  return (
    <BaseAlertDialog.Portal>
      <BaseAlertDialog.Backdrop
        forceRender
        className={cn('ui-dialog-backdrop fixed inset-0 z-50 bg-scrim', backdropClassName)}
      />
      <BaseAlertDialog.Viewport
        className={cn(
          'fixed inset-x-0 bottom-0 top-[var(--app-viewport-top,0px)] z-50 flex items-center justify-center overflow-y-auto px-4 py-[calc(1rem_+_var(--desktop-modal-inset-y,0px))] max-md:h-[var(--app-viewport-height,100dvh)]',
          viewportClassName,
        )}
      >
        <BaseAlertDialog.Popup
          ref={ref}
          finalFocus={finalFocus}
          data-mobile-presentation="center"
          className={cn(
            'surface-neutral-scope ui-dialog-popup w-full max-w-[440px] rounded-dialog border border-menu-border bg-dialog p-5 text-ink shadow-[var(--dialog-shadow)] outline-none data-[nested]:border-line-strong max-md:max-w-[360px] max-md:rounded-[20px] max-md:p-5',
            className,
          )}
          {...rest}
        >
          {children}
        </BaseAlertDialog.Popup>
      </BaseAlertDialog.Viewport>
    </BaseAlertDialog.Portal>
  )
}

export type AlertDialogHeaderProps = ComponentPropsWithRef<'div'>

export function AlertDialogHeader({ className, ref, ...rest }: AlertDialogHeaderProps) {
  return <div ref={ref} className={cn('flex flex-col gap-1.5', className)} {...rest} />
}

export interface AlertDialogTitleProps extends Omit<BaseAlertDialog.Title.Props, 'className'> {
  readonly className?: string
  readonly ref?: Ref<HTMLHeadingElement>
}

export function AlertDialogTitle({ className, ref, ...rest }: AlertDialogTitleProps) {
  return (
    <BaseAlertDialog.Title
      ref={ref}
      className={cn('text-[15.5px] leading-snug font-medium text-ink max-md:text-[16px] max-md:font-semibold', className)}
      {...rest}
    />
  )
}

export interface AlertDialogDescriptionProps
  extends Omit<BaseAlertDialog.Description.Props, 'className'> {
  readonly className?: string
  readonly ref?: Ref<HTMLParagraphElement>
}

export function AlertDialogDescription({
  className,
  ref,
  ...rest
}: AlertDialogDescriptionProps) {
  return (
    <BaseAlertDialog.Description
      ref={ref}
      className={cn('text-[13.5px] leading-relaxed text-ink-2', className)}
      {...rest}
    />
  )
}

export type AlertDialogFooterProps = ComponentPropsWithRef<'div'>

export function AlertDialogFooter({ className, ref, ...rest }: AlertDialogFooterProps) {
  return (
    <div
      ref={ref}
      className={cn(
        'mt-5 flex items-center justify-end gap-2 max-md:mt-4 max-md:gap-2 max-md:[&>button]:h-10 max-md:[&>button]:flex-1',
        className,
      )}
      {...rest}
    />
  )
}

export type AlertDialogActionProps = ButtonProps

export function AlertDialogAction({
  variant = 'danger',
  ...rest
}: AlertDialogActionProps) {
  return <Button variant={variant} {...rest} />
}

export type AlertDialogCancelProps = ButtonProps

export function AlertDialogCancel({
  variant = 'ghost',
  children,
  ...rest
}: AlertDialogCancelProps) {
  return (
    <BaseAlertDialog.Close
      render={<Button variant={variant} {...rest}>{children}</Button>}
    />
  )
}

export interface ConfirmDialogProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly title: string
  readonly description: string
  readonly detail?: string
  readonly confirmLabel: string
  readonly cancelLabel: string
  readonly onConfirm: () => void
  readonly variant?: 'primary' | 'danger'
  readonly size?: 'sm' | 'md'
  readonly loading?: boolean
  readonly disabled?: boolean
  readonly cancelDisabled?: boolean
}

export function ConfirmDialog({
  open, onOpenChange, title, description, detail, confirmLabel, cancelLabel, onConfirm,
  variant = 'danger', size = 'md', loading, disabled, cancelDisabled,
}: ConfirmDialogProps) {
  return (
    <AlertDialog open={open} onOpenChange={next => onOpenChange(next)}>
      <AlertDialogContent>
        <AlertDialogHeader>
          <AlertDialogTitle className="break-words">{title}</AlertDialogTitle>
          <AlertDialogDescription className="break-words">{description}</AlertDialogDescription>
          {detail && <p className="mt-1 truncate text-[13px] font-medium text-ink">{detail}</p>}
        </AlertDialogHeader>
        <AlertDialogFooter className={detail ? '[&>button]:pb-0.5' : undefined}>
          <AlertDialogCancel size={size} disabled={cancelDisabled}>{cancelLabel}</AlertDialogCancel>
          <AlertDialogAction size={size} variant={variant} disabled={disabled} loading={loading} onClick={onConfirm}>
            {confirmLabel}
          </AlertDialogAction>
        </AlertDialogFooter>
      </AlertDialogContent>
    </AlertDialog>
  )
}
