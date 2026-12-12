import { Tooltip as BaseTooltip } from '@base-ui/react/tooltip';
import { isValidElement, type ReactElement, type ReactNode, type Ref } from 'react';
import { cn } from './cn';

export const TOOLTIP_DELAY_DEFAULT = 450;
export const TOOLTIP_TIMEOUT_DEFAULT = 300;
export const TOOLTIP_DELAY_PASSIVE = 750;

export interface TooltipProviderProps {
  readonly delay?: number;
  readonly timeout?: number;
  readonly closeDelay?: number;
  readonly children: ReactNode;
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
  );
}

export const TooltipTrigger = BaseTooltip.Trigger;

export interface TooltipContentProps extends Omit<BaseTooltip.Popup.Props, 'className' | 'children'> {
  readonly side?: BaseTooltip.Positioner.Props['side'];
  readonly align?: BaseTooltip.Positioner.Props['align'];
  readonly sideOffset?: BaseTooltip.Positioner.Props['sideOffset'];
  readonly collisionPadding?: BaseTooltip.Positioner.Props['collisionPadding'];
  readonly shortcut?: string;
  readonly className?: string;
  readonly children: ReactNode;
  readonly ref?: Ref<HTMLDivElement>;
}

export function TooltipContent({
  side = 'bottom',
  align = 'center',
  sideOffset = 4,
  collisionPadding = 8,
  shortcut,
  className,
  children,
  ref,
  ...rest
}: TooltipContentProps) {
  return (
    <BaseTooltip.Portal>
      <BaseTooltip.Positioner
        side={side}
        align={align}
        sideOffset={sideOffset}
        collisionPadding={collisionPadding}
        className="z-[60]"
      >
        <BaseTooltip.Popup
          ref={ref}
          className={cn(
            'surface-neutral-scope ui-popup flex items-center gap-1.5 rounded-md bg-tooltip px-2 py-1 text-[12px] leading-4 font-medium text-tooltip-ink shadow-[var(--tooltip-shadow)] select-none',
            className,
          )}
          {...rest}
        >
          <span>{children}</span>
          {shortcut && <span className="text-tooltip-ink/55 tabular-nums">{shortcut}</span>}
        </BaseTooltip.Popup>
      </BaseTooltip.Positioner>
    </BaseTooltip.Portal>
  );
}

export interface TooltipProps extends Omit<BaseTooltip.Root.Props, 'children'> {
  /** Shorthand tooltip text; omit when composing `<TooltipTrigger>` and `<TooltipContent>` directly. */
  readonly label?: ReactNode;
  readonly shortcut?: string;
  readonly side?: BaseTooltip.Positioner.Props['side'];
  readonly align?: BaseTooltip.Positioner.Props['align'];
  readonly sideOffset?: BaseTooltip.Positioner.Props['sideOffset'];
  readonly delay?: number;
  readonly className?: string;
  readonly render?: ReactElement;
  readonly children?: ReactNode;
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
  ...rootRest
}: TooltipProps) {
  if (label === undefined) {
    return (
      <BaseTooltip.Root disabled={disabled} {...rootRest}>
        {children}
      </BaseTooltip.Root>
    );
  }

  if (!label) {
    return <>{render ?? children}</>;
  }

  const triggerRender = render ?? (isValidElement(children) ? children : undefined);

  return (
    <BaseTooltip.Root disabled={disabled} {...rootRest}>
      <BaseTooltip.Trigger delay={delay} disabled={disabled} render={triggerRender}>
        {triggerRender ? undefined : children}
      </BaseTooltip.Trigger>
      <TooltipContent side={side} align={align} sideOffset={sideOffset} shortcut={shortcut} className={className}>
        {label}
      </TooltipContent>
    </BaseTooltip.Root>
  );
}
