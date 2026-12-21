import type { ComponentPropsWithRef, ReactNode } from 'react';
import { cn } from '../primitives/cn';
import { GroupedCard } from '../primitives/GroupedCard';
import { settingsRowDivider, settingsRowSize } from '../primitives/settings-row';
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
  /** Use automatic dividers for custom rows without SettingsRow. */
  readonly dividerInset?: string;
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
  dividerInset,
  footerClassName,
  children,
}: SettingsSectionProps) {
  return (
    <section className={cn('rounded-card', className)}>
      {(title || action) && (
        <div className="mb-1.5 flex min-h-5 flex-wrap items-center justify-between gap-x-2 gap-y-1 px-3.5 md:mb-2">
          {title ? (
            <h3 className="cursor-default truncate text-[12.5px] font-medium text-ink-3 md:text-[13px] md:text-ink-2">
              {title}
            </h3>
          ) : (
            <span />
          )}
          {action}
        </div>
      )}

      {description && <p className="mb-2 px-3.5 text-[12.5px] leading-relaxed text-ink-3">{description}</p>}

      {unframed ? (
        children
      ) : (
        <GroupedCard
          data-slot="settings-section-card"
          bordered={bordered}
          dividerInset={dividerInset}
          className={cn('@container/settings-card', bordered && 'bg-transparent', cardClassName)}
        >
          {children}
          {footer !== undefined && footer !== null && (
            <>
              <div aria-hidden="true" className="settings-footer-divider mx-3.5 h-px bg-line" />
              <div
                data-slot="settings-section-footer"
                className={cn('flex flex-wrap items-center justify-end gap-2 px-3.5 py-2.5', footerClassName)}
              >
                {footer}
              </div>
            </>
          )}
        </GroupedCard>
      )}
    </section>
  );
}

export interface SettingsRowProps {
  readonly first?: boolean;
  readonly divider?: boolean;
  readonly stack?: 'never' | 'sm' | 'always';
  readonly align?: 'center' | 'start';
  /** Two-line list entries with a short summary and optional 36px icon. */
  readonly summary?: boolean;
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
  summary = false,
  label,
  description,
  leading,
  onClick,
  active = false,
  disabled = false,
  inset = 'left-3.5',
  pad,
  className,
  children,
}: SettingsRowProps) {
  const hasStructuredHeader = label !== undefined || description !== undefined || leading !== undefined;

  const baseClass = cn(
    'group/row relative flex w-full text-left text-[14px] text-ink',
    resolveRowLayoutClass(stack, align),
    settingsRowSize(summary ? 'summary' : stack === 'always' ? 'stacked' : 'standard'),
    align === 'start' && !summary && 'md:py-3.5',
    pad,
    active && 'settings-row-active',
    disabled && 'pointer-events-none opacity-45',
    className,
  );

  const hairline =
    first === true ? null : (
      <span
        aria-hidden="true"
        className={cn(settingsRowDivider, first === undefined && 'group-first/row:hidden', inset)}
      />
    );

  const content = hasStructuredHeader ? (
    <>
      <div className={cn('flex min-w-0 flex-1 gap-3', align === 'start' ? 'items-start' : 'items-center')}>
        {leading && <span className="flex shrink-0 items-center">{leading}</span>}
        <RowLabel text={label} sub={description} />
      </div>
      {children !== undefined && children !== null && typeof children !== 'boolean' && (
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
        data-row-summary={summary ? '' : undefined}
        onClick={onClick}
        className={cn(baseClass, 'settings-row-action cursor-pointer outline-none')}
      >
        {hairline}
        {content}
      </button>
    );
  }

  return (
    <div
      data-settings-divider={divider ? undefined : 'false'}
      data-row-summary={summary ? '' : undefined}
      className={baseClass}
    >
      {hairline}
      {content}
    </div>
  );
}

export interface SettingsRowLinkProps {
  readonly label: string;
  readonly onClick: () => void;
  readonly children: ReactNode;
}

/** A full-row detail link with independent sibling controls, without nesting buttons. */
export function SettingsRowLink({ label, onClick, children }: SettingsRowLinkProps) {
  return (
    <>
      <button
        type="button"
        aria-label={label}
        onClick={onClick}
        className="settings-row-action absolute inset-0 cursor-pointer outline-none"
      />
      <div className="pointer-events-none relative flex min-w-0 flex-1 items-center gap-3">{children}</div>
    </>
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
    <span className={cn('block min-w-0 flex-1', sub && 'settings-row-caption', className)}>
      <span className={cn('block leading-[1.35] text-ink', truncate && 'truncate')}>{text}</span>
      {sub && (
        <span
          className={cn(
            'mt-0.5 block text-[12px] leading-[1.4] text-ink-3 group-data-[row-summary]/row:mt-0 md:text-[13px] md:leading-[1.4] md:text-ink-2',
            truncate && 'truncate',
          )}
        >
          {sub}
        </span>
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
        'flex shrink-0 cursor-pointer items-center gap-1 rounded-full px-2 py-0.5 text-[12px] leading-4 text-ink-3 outline-none hover:bg-hover hover:text-ink focus-visible:bg-hover focus-visible:text-ink disabled:pointer-events-none disabled:opacity-40',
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
