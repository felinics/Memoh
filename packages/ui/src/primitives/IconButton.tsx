import { Button as BaseButton } from '@base-ui/react/button';
import type { ReactNode, Ref } from 'react';
import { cn } from './cn';
import { Spinner } from './Spinner';
import { Tooltip } from './Tooltip';

export type IconButtonSize = 'xs' | 'sm' | 'md' | 'lg';

const ICON_BUTTON_SIZE_CLASS: Record<IconButtonSize, string> = {
  xs: 'size-6',
  sm: 'size-7',
  md: 'size-8',
  lg: 'size-9',
};

export interface IconButtonProps extends Omit<BaseButton.Props, 'className' | 'children'> {
  readonly label: string;
  readonly size?: IconButtonSize;
  readonly quiet?: boolean;
  readonly active?: boolean;
  readonly loading?: boolean;
  /**
   * Controls tooltip presentation:
   * - `true`: wraps in `<Tooltip label={label}>` (omits native `title`)
   * - `false`: suppresses both `<Tooltip>` and native `title`
   * - `undefined`: preserves native `title={label}`
   */
  readonly tip?: boolean;
  readonly shortcut?: string;
  readonly tipDisabled?: boolean;
  readonly tipSide?: 'top' | 'bottom' | 'left' | 'right';
  readonly tipAlign?: 'start' | 'center' | 'end';
  readonly tipDelay?: number;
  readonly className?: string;
  readonly children: ReactNode;
  readonly ref?: Ref<HTMLButtonElement>;
}

export function IconButton({
  label,
  size = 'md',
  quiet = false,
  active = false,
  loading = false,
  tip,
  shortcut,
  tipDisabled = false,
  tipSide = 'bottom',
  tipAlign = 'center',
  tipDelay,
  disabled,
  className,
  type = 'button',
  children,
  ref,
  ...rest
}: IconButtonProps) {
  const effectiveDisabled = disabled || loading;

  const button = (
    <BaseButton
      ref={ref}
      type={type}
      disabled={effectiveDisabled}
      aria-label={label}
      title={tip === undefined ? label : undefined}
      aria-busy={loading || undefined}
      data-loading={loading ? 'true' : undefined}
      className={cn(
        'inline-flex shrink-0 cursor-pointer items-center justify-center rounded-[var(--radius-md)] transition-colors outline-none hover:bg-hover hover:text-ink enabled:active:bg-press data-[popup-open]:bg-hover data-[popup-open]:text-ink focus-visible:ring-2 focus-visible:ring-accent/40 disabled:pointer-events-none disabled:opacity-45 data-[disabled]:pointer-events-none data-[disabled]:opacity-45',
        quiet ? 'text-ink-3' : 'text-ink-2',
        active && 'bg-hover text-ink',
        ICON_BUTTON_SIZE_CLASS[size],
        className,
      )}
      {...rest}
    >
      {loading ? <Spinner size="xs" /> : children}
    </BaseButton>
  );

  if (tip === true) {
    return (
      <Tooltip
        label={label}
        shortcut={shortcut}
        side={tipSide}
        align={tipAlign}
        delay={tipDelay}
        disabled={tipDisabled}
        render={button}
      />
    );
  }

  return button;
}
