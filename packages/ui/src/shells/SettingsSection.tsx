import type { ComponentPropsWithRef, ReactNode } from 'react';
import { cn } from '../primitives/cn';
import { Spinner } from '../primitives/Spinner';

export interface SettingsSectionProps {
  readonly title?: string;
  readonly description?: string;
  readonly action?: ReactNode;
  readonly footer?: ReactNode;
  readonly bordered?: boolean;
  readonly unframed?: boolean;
  readonly className?: string;
  readonly cardClassName?: string;
  readonly footerClassName?: string;
  readonly children: ReactNode;
}

export function SettingsSection({
  title,
  description,
  action,
  footer,
  bordered = false,
  unframed = false,
  className,
  cardClassName,
  footerClassName,
  children,
}: SettingsSectionProps) {
  return (
    <section className={cn('rounded-[var(--radius-card)]', className)}>
      {(title || action) && (
        <div className="mb-1.5 flex min-h-5 flex-wrap items-center justify-between gap-x-2 gap-y-1 px-3.5">
          {title ? <h3 className="cursor-default truncate text-[12.5px] font-medium text-ink-3">{title}</h3> : <span />}
          {action}
        </div>
      )}

      {description && <p className="mb-2 px-3.5 text-[12.5px] leading-relaxed text-ink-3">{description}</p>}

      {unframed ? (
        children
      ) : (
        <div
          className={cn(
            'overflow-hidden rounded-[var(--radius-card)] border',
            bordered ? 'border-line bg-transparent' : 'border-card-border bg-surface',
            cardClassName,
          )}
        >
          {children}
          {footer !== undefined && footer !== null && (
            <>
              <div aria-hidden="true" className="mx-3.5 h-px bg-line" />
              <div className={cn('flex flex-wrap items-center justify-end gap-2 px-3.5 py-2.5', footerClassName)}>
                {footer}
              </div>
            </>
          )}
        </div>
      )}
    </section>
  );
}

export interface SettingsRowProps {
  readonly first?: boolean;
  readonly divider?: boolean;
  readonly stack?: 'never' | 'sm' | 'always';
  readonly align?: 'center' | 'start';
  readonly label?: ReactNode;
  readonly description?: ReactNode;
  readonly leading?: ReactNode;
  readonly onClick?: () => void;
  readonly active?: boolean;
  readonly disabled?: boolean;
  readonly inset?: string;
  readonly pad?: string;
  readonly className?: string;
  readonly children?: ReactNode;
}

function resolveRowLayoutClass(stack: 'never' | 'sm' | 'always', align: 'center' | 'start'): string {
  if (stack === 'always') {
    return 'flex-col items-stretch gap-2';
  }
  if (stack === 'sm') {
    return align === 'start'
      ? 'flex-col items-stretch gap-2 sm:flex-row sm:items-start sm:justify-between sm:gap-3'
      : 'flex-col items-stretch gap-2 sm:flex-row sm:items-center sm:justify-between sm:gap-3';
  }
  return align === 'start'
    ? 'flex-row items-start justify-between gap-3'
    : 'flex-row items-center justify-between gap-3';
}

export function SettingsRow({
  first,
  divider = true,
  stack = 'never',
  align = 'center',
  label,
  description,
  leading,
  onClick,
  active = false,
  disabled = false,
  inset = 'left-3.5',
  pad = 'px-3.5 py-2.5',
  className,
  children,
}: SettingsRowProps) {
  const hasStructuredHeader = label !== undefined || description !== undefined || leading !== undefined;

  const baseClass = cn(
    'group/row relative flex min-h-11 w-full text-left text-[13.5px] text-ink',
    resolveRowLayoutClass(stack, align),
    pad,
    active && 'bg-hover-soft',
    disabled && 'pointer-events-none opacity-45',
    className,
  );

  const hairline =
    first === true ? null : (
      <span
        aria-hidden="true"
        className={cn(
          'pointer-events-none absolute top-0 right-3.5 h-px bg-line [[data-settings-divider=false]+_&]:hidden',
          first === undefined && 'group-first/row:hidden',
          inset,
        )}
      />
    );

  const content = hasStructuredHeader ? (
    <>
      <div className={cn('flex min-w-0 flex-1 gap-3', align === 'start' ? 'items-start' : 'items-center')}>
        {leading && <span className="flex shrink-0 items-center">{leading}</span>}
        <RowLabel text={label} sub={description} />
      </div>
      {children !== undefined && children !== null && (
        <div
          className={cn(stack === 'always' ? 'w-full' : stack === 'sm' ? 'w-full sm:w-auto sm:shrink-0' : 'shrink-0')}
        >
          {children}
        </div>
      )}
    </>
  ) : (
    children
  );

  if (onClick) {
    return (
      <button
        type="button"
        disabled={disabled}
        data-settings-divider={divider ? undefined : 'false'}
        onClick={onClick}
        className={cn(baseClass, 'cursor-pointer outline-none hover:bg-hover-soft focus-visible:bg-hover-soft')}
      >
        {hairline}
        {content}
      </button>
    );
  }

  return (
    <div data-settings-divider={divider ? undefined : 'false'} className={baseClass}>
      {hairline}
      {content}
    </div>
  );
}

export interface RowLabelProps {
  readonly text: ReactNode;
  readonly sub?: ReactNode;
  readonly truncate?: boolean;
  readonly className?: string;
}

export function RowLabel({ text, sub, truncate = false, className }: RowLabelProps) {
  return (
    <span className={cn('min-w-0 flex-1', className)}>
      <span className={cn('block leading-snug text-ink', truncate && 'truncate')}>{text}</span>
      {sub && (
        <span className={cn('mt-0.5 block text-[12px] leading-[1.45] text-ink-3', truncate && 'truncate')}>{sub}</span>
      )}
    </span>
  );
}

export interface SectionActionProps extends Omit<ComponentPropsWithRef<'button'>, 'children'> {
  readonly loading?: boolean;
  readonly leadingIcon?: ReactNode;
  readonly children: ReactNode;
}

export function SectionAction({
  loading = false,
  leadingIcon,
  disabled = false,
  type = 'button',
  className,
  children,
  ref,
  ...rest
}: SectionActionProps) {
  const effectiveDisabled = disabled || loading;

  return (
    <button
      ref={ref}
      type={type}
      disabled={effectiveDisabled}
      aria-busy={loading || undefined}
      data-loading={loading ? 'true' : undefined}
      className={cn(
        'flex shrink-0 cursor-pointer items-center gap-1 rounded-full px-2 py-0.5 text-[12px] text-ink-3 outline-none hover:bg-hover hover:text-ink focus-visible:bg-hover focus-visible:text-ink disabled:pointer-events-none disabled:opacity-40',
        className,
      )}
      {...rest}
    >
      {loading ? (
        <span className="flex shrink-0 items-center">
          <Spinner size="xs" />
        </span>
      ) : (
        leadingIcon && <span className="flex shrink-0 items-center">{leadingIcon}</span>
      )}
      {children}
    </button>
  );
}
