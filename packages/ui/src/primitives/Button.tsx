import { Button as BaseButton } from '@base-ui/react/button';
import { cva, type VariantProps } from 'class-variance-authority';
import type { ReactNode, Ref } from 'react';
import { cn } from './cn';
import { Spinner } from './Spinner';

export const buttonVariants = cva(
  'inline-flex shrink-0 cursor-pointer items-center justify-center gap-2 font-medium whitespace-nowrap select-none outline-none transition-colors focus-visible:ring-2 focus-visible:ring-accent/40 disabled:pointer-events-none disabled:opacity-45 data-[disabled]:pointer-events-none data-[disabled]:opacity-45',
  {
    variants: {
      variant: {
        primary: 'bg-send-neutral text-send-neutral-ink hover:opacity-90 active:opacity-80',
        secondary:
          'border border-control-border bg-control text-ink hover:border-control-border-hover hover:bg-control-hover',
        ghost: 'text-ink-2 hover:bg-hover hover:text-ink active:bg-press',
        danger: 'bg-danger text-danger-ink hover:opacity-90 active:opacity-80',
        dangerGhost: 'text-danger hover:bg-danger/10 active:bg-danger/15',
      },
      size: {
        xs: 'h-7 gap-1 px-2.5 text-[12px]',
        sm: 'h-8 gap-1.5 px-3 text-[13px]',
        md: 'h-9 gap-2 px-3.5 text-[13.5px]',
        lg: 'h-10 gap-2 px-4 text-[14px]',
      },
      shape: {
        rounded: 'rounded-[var(--radius-control)]',
        pill: 'rounded-full',
      },
    },
    defaultVariants: {
      variant: 'secondary',
      size: 'md',
      shape: 'rounded',
    },
  },
);

export interface ButtonProps
  extends Omit<BaseButton.Props, 'className' | 'children'>, VariantProps<typeof buttonVariants> {
  readonly loading?: boolean;
  readonly leadingIcon?: ReactNode;
  readonly trailingIcon?: ReactNode;
  readonly className?: string;
  readonly children?: ReactNode;
  readonly ref?: Ref<HTMLButtonElement>;
}

export function Button({
  variant,
  size,
  shape,
  loading = false,
  disabled,
  leadingIcon,
  trailingIcon,
  className,
  children,
  type = 'button',
  ref,
  ...rest
}: ButtonProps) {
  const spinnerSize = size === 'xs' ? 'xs' : 'sm';
  const effectiveDisabled = disabled || loading;

  return (
    <BaseButton
      ref={ref}
      type={type}
      disabled={effectiveDisabled}
      aria-busy={loading || undefined}
      data-loading={loading ? 'true' : undefined}
      className={cn(buttonVariants({ variant, size, shape }), className)}
      {...rest}
    >
      {loading ? (
        <span className="flex shrink-0 items-center">
          <Spinner size={spinnerSize} />
        </span>
      ) : (
        leadingIcon && <span className="flex shrink-0 items-center">{leadingIcon}</span>
      )}
      {children}
      {trailingIcon && <span className="flex shrink-0 items-center">{trailingIcon}</span>}
    </BaseButton>
  );
}
