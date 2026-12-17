import { Button as BaseButton } from '@base-ui/react/button';
import type { ReactNode, Ref } from 'react';
import { cn } from './cn';
import { Spinner } from './Spinner';

export interface IconButtonProps extends Omit<BaseButton.Props, 'className' | 'children'> {
  readonly label: string;
  readonly size?: 'sm' | 'md';
  readonly loading?: boolean;
  readonly className?: string;
  readonly children: ReactNode;
  readonly ref?: Ref<HTMLButtonElement>;
}

export function IconButton({
  label,
  size = 'md',
  loading = false,
  disabled,
  className,
  type = 'button',
  children,
  ref,
  ...rest
}: IconButtonProps) {
  const effectiveDisabled = disabled || loading;

  return (
    <BaseButton
      ref={ref}
      type={type}
      disabled={effectiveDisabled}
      aria-label={label}
      title={label}
      aria-busy={loading || undefined}
      data-loading={loading ? 'true' : undefined}
      className={cn(
        'inline-flex shrink-0 cursor-pointer items-center justify-center rounded-[var(--radius-md)] text-ink-2 transition-colors outline-none hover:bg-hover hover:text-ink enabled:active:bg-press data-[popup-open]:bg-hover data-[popup-open]:text-ink focus-visible:ring-2 focus-visible:ring-accent/40 disabled:pointer-events-none disabled:opacity-45 data-[disabled]:pointer-events-none data-[disabled]:opacity-45',
        size === 'sm' ? 'size-7' : 'size-8',
        className,
      )}
      {...rest}
    >
      {loading ? <Spinner size="xs" /> : children}
    </BaseButton>
  );
}
