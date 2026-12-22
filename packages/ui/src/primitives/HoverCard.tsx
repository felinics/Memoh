import { PreviewCard as BasePreviewCard } from '@base-ui/react/preview-card'
import { isValidElement, type ReactElement, type ReactNode, type Ref } from 'react'
import { cn } from './cn'
import { menuPanelClass } from './Menu'

export const HoverCard = BasePreviewCard.Root

export interface HoverCardTriggerProps {
  readonly delay?: number
  readonly closeDelay?: number
  readonly render?: ReactElement
  readonly className?: string
  readonly children?: ReactNode
}

export function HoverCardTrigger({
  delay = 220,
  closeDelay = 120,
  render,
  className,
  children,
}: HoverCardTriggerProps) {
  const triggerRender = render ?? (isValidElement(children) ? children : <span className={className} />)

  return (
    <BasePreviewCard.Trigger
      delay={delay}
      closeDelay={closeDelay}
      render={triggerRender}
    >
      {render || isValidElement(children) ? undefined : children}
    </BasePreviewCard.Trigger>
  )
}

export interface HoverCardContentProps
  extends Omit<BasePreviewCard.Popup.Props, 'className' | 'children'> {
  readonly side?: BasePreviewCard.Positioner.Props['side']
  readonly align?: BasePreviewCard.Positioner.Props['align']
  readonly sideOffset?: BasePreviewCard.Positioner.Props['sideOffset']
  readonly alignOffset?: BasePreviewCard.Positioner.Props['alignOffset']
  readonly collisionPadding?: BasePreviewCard.Positioner.Props['collisionPadding']
  readonly width?: string
  readonly className?: string
  readonly positionerClassName?: string
  readonly children: ReactNode
  readonly ref?: Ref<HTMLDivElement>
}

export function HoverCardContent({
  side = 'top',
  align = 'center',
  sideOffset = 6,
  alignOffset = 0,
  collisionPadding = 8,
  width = 'w-72 max-w-[calc(100vw-2rem)]',
  className,
  positionerClassName,
  children,
  ref,
  ...rest
}: HoverCardContentProps) {
  return (
    <BasePreviewCard.Portal>
      <BasePreviewCard.Positioner
        side={side}
        align={align}
        sideOffset={sideOffset}
        alignOffset={alignOffset}
        collisionPadding={collisionPadding}
        className={cn('z-50', positionerClassName)}
      >
        <BasePreviewCard.Popup
          ref={ref}
          data-slot="hover-card-content"
          className={cn(
            menuPanelClass,
            'ui-popup p-3.5 text-[13px] leading-relaxed text-ink',
            width,
            className,
          )}
          {...rest}
        >
          {children}
        </BasePreviewCard.Popup>
      </BasePreviewCard.Positioner>
    </BasePreviewCard.Portal>
  )
}
