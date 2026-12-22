import { Tooltip as BaseTooltip } from '@base-ui/react/tooltip'
import { isValidElement, type ReactElement, type ReactNode } from 'react'
import { cn } from './cn'

export const TOOLTIP_DELAY_DEFAULT = 450
export const TOOLTIP_TIMEOUT_DEFAULT = 300
export const TOOLTIP_DELAY_PASSIVE = 750

export interface TooltipProviderProps {
  readonly delay?: number
  readonly timeout?: number
  readonly closeDelay?: number
  readonly children: ReactNode
}

export function TooltipProvider({
  delay = TOOLTIP_DELAY_DEFAULT,
  timeout = TOOLTIP_TIMEOUT_DEFAULT,
  closeDelay,
  children,
}: TooltipProviderProps) {
  return (
    <BaseTooltip.Provider delay={delay} timeout={timeout} closeDelay={closeDelay}>
      {children}
    </BaseTooltip.Provider>
  )
}

export interface TooltipProps {
  readonly label: ReactNode
  readonly shortcut?: string
  readonly side?: 'top' | 'bottom' | 'left' | 'right'
  readonly align?: 'start' | 'center' | 'end'
  readonly sideOffset?: number
  readonly delay?: number
  readonly disabled?: boolean
  readonly className?: string
  readonly render?: ReactElement
  readonly children?: ReactNode
}

export function Tooltip({
  label,
  shortcut,
  side = 'bottom',
  align = 'center',
  sideOffset = 4,
  delay,
  disabled = false,
  className,
  render,
  children,
}: TooltipProps) {
  if (!label) {
    return <>{render ?? children}</>
  }

  const triggerRender = render ?? (isValidElement(children) ? children : undefined)

  return (
    <BaseTooltip.Root disabled={disabled}>
      <BaseTooltip.Trigger
        delay={delay}
        disabled={disabled}
        render={triggerRender}
      >
        {triggerRender ? undefined : children}
      </BaseTooltip.Trigger>
      <BaseTooltip.Portal>
        <BaseTooltip.Positioner
          side={side}
          align={align}
          sideOffset={sideOffset}
          collisionPadding={8}
          className="z-[60]"
        >
          <BaseTooltip.Popup
            className={cn(
              'surface-neutral-scope flex items-center gap-1.5 rounded-md bg-tooltip px-2 py-1 text-[12px] leading-4 font-medium text-tooltip-ink shadow-[var(--tooltip-shadow)] select-none',
              className,
            )}
          >
            <span>{label}</span>
            {shortcut && (
              <span className="text-tooltip-ink/55 tabular-nums">{shortcut}</span>
            )}
          </BaseTooltip.Popup>
        </BaseTooltip.Positioner>
      </BaseTooltip.Portal>
    </BaseTooltip.Root>
  )
}
