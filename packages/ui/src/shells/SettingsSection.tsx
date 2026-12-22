import { Check, Link2 } from 'lucide-react'
import type { ReactNode } from 'react'
import { cn } from '../primitives/cn'
import { GroupedCard } from '../primitives/GroupedCard'
import { settingsRowDivider, settingsRowSize } from '../primitives/settings-row'
import { TOOLTIP_DELAY_PASSIVE, Tooltip } from '../primitives/Tooltip'
import { useUiLabels } from '../primitives/ui-labels'
import { useCopyFeedback } from '../primitives/useCopyFeedback'
import { useTargetHost, useUiTarget } from '../targets'
import { touchFeedback } from '../primitives/touch-feedback'

export interface SettingsSectionProps {
  readonly title?: string
  readonly description?: string
  readonly action?: ReactNode
  /** Optional inset-hairline footer rendered inside the bottom of the section card. */
  readonly footer?: ReactNode
  /** Keep a visible 1px border in dark mode when nested inside another surface/dialog. */
  readonly bordered?: boolean
  /** Omit the outer surface card wrapper when rendering standalone callouts or custom blocks. */
  readonly unframed?: boolean
  /** Short target key registered via useUiTarget (auto-prefixed by enclosing <TargetScope>). */
  readonly target?: string
  /** Explicit full target key used for copy-link when registration lives on a sibling wrapper. */
  readonly copyLinkTarget?: string
  /** Show the hover-revealed copy direct-link button next to the section title. Defaults to true when a title and target/link/handler are available. */
  readonly copyLink?: boolean
  /** Explicit URL to copy; if omitted, the host supplies the public target URL. */
  readonly linkUrl?: string
  /** Custom copy-link callback. Returning a string copies that URL; returning void delegates copy handling to the caller. */
  readonly onCopyLink?: (fullKey: string | undefined) => string | void
  readonly copyLinkLabel?: string
  readonly copiedLabel?: string
  readonly className?: string
  readonly cardClassName?: string
  /** Use automatic dividers for custom rows without SettingsRow. */
  readonly dividerInset?: string
  readonly footerClassName?: string
  readonly children: ReactNode
}

/**
 * Grouped settings section card with deep-link `useUiTarget` integration.
 * Dark mode renders a borderless color-block surface (#212121) unless `bordered` is set;
 * light mode adds a crisp 1px hairline.
 */
export function SettingsSection({
  title,
  description,
  action,
  footer,
  bordered = false,
  unframed = false,
  target,
  copyLinkTarget,
  copyLink,
  linkUrl,
  onCopyLink,
  copyLinkLabel,
  copiedLabel,
  className,
  cardClassName,
  dividerInset,
  footerClassName,
  children,
}: SettingsSectionProps) {
  const { fullKey, ref, targetProps } = useUiTarget<HTMLElement>(target)
  const { copied, copy, markCopied } = useCopyFeedback(1400)
  const labels = useUiLabels()

  const host = useTargetHost()
  const resolvedCopyTarget = fullKey ?? copyLinkTarget
  const canCopy = copyLink ?? Boolean(title && ((resolvedCopyTarget && host?.targetHref) || linkUrl || onCopyLink))
  const effectiveCopyLabel = copyLinkLabel ?? labels.copyLink
  const effectiveCopiedLabel = copiedLabel ?? labels.linkCopied ?? labels.copied

  function handleCopyLink() {
    let urlToCopy: string | null | undefined = linkUrl
    if (onCopyLink) {
      const custom = onCopyLink(fullKey)
      if (typeof custom === 'string') {
        urlToCopy = custom
      } else {
        markCopied()
        return
      }
    } else if (!urlToCopy && resolvedCopyTarget) {
      urlToCopy = host?.targetHref?.(resolvedCopyTarget)
    }

    if (urlToCopy) {
      void copy(urlToCopy)
    }
  }

  return (
    <section ref={ref} {...targetProps} className={cn('rounded-card', className)}>
      {(title || action) && (
        <div className="mb-1.5 flex min-h-5 md:mb-2 flex-wrap items-center justify-between gap-x-2 gap-y-1 px-3.5">
          {title ? (
            <div className="group/sec inline-flex min-w-0 items-center gap-1">
              <h3 className="cursor-default truncate text-[12.5px] font-medium text-ink-3 md:text-[13px] md:text-ink-2">
                {title}
              </h3>
              {canCopy && (
                <Tooltip
                  delay={TOOLTIP_DELAY_PASSIVE}
                  label={copied ? effectiveCopiedLabel : effectiveCopyLabel}
                  render={
                    <button
                      {...touchFeedback}
                      type="button"
                      onClick={handleCopyLink}
                      aria-label={effectiveCopyLabel}
                      className={cn(
                        'grid size-6 shrink-0 place-items-center rounded-md text-ink-3 outline-none transition-opacity duration-150 ease-out delay-0 hover:bg-hover hover:text-ink focus-visible:opacity-100 focus-visible:delay-0 motion-reduce:transition-none',
                        copied
                          ? 'text-ink opacity-100 delay-0'
                          : 'opacity-0 group-hover/sec:opacity-100 group-hover/sec:delay-300',
                      )}
                    >
                      {copied ? (
                        <Check size={13} strokeWidth={1.75} aria-hidden="true" />
                      ) : (
                        <Link2 size={13} strokeWidth={1.75} aria-hidden="true" />
                      )}
                    </button>
                  }
                />
              )}
            </div>
          ) : (
            <span />
          )}
          {action}
        </div>
      )}

      {description && (
        <p className="mb-2 px-3.5 text-[12.5px] leading-relaxed text-ink-3">{description}</p>
      )}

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
  )
}

export interface SettingsRowProps {
  /** Omit to automatically suppress the top hairline on :first-child; pass boolean to override explicitly. */
  readonly first?: boolean
  /** Whether to draw a hairline separating this row from the following row. Defaults to `true`. */
  readonly divider?: boolean
  /** Horizontal vs responsive/permanent vertical stacking for body + control. Defaults to `'never'`. */
  readonly stack?: 'never' | 'sm' | 'always'
  /** Cross-axis alignment of horizontal row columns. Defaults to `'center'`. */
  readonly align?: 'center' | 'start'
  /** Two-line list entries with a short summary and optional 36px icon. */
  readonly summary?: boolean
  /** Optional shorthand primary label (renders with RowLabel when provided). */
  readonly label?: ReactNode
  /** Optional shorthand muted subtitle shown beneath `label`. */
  readonly description?: ReactNode
  /** Optional leading media slot (icon/avatar) shown before `label`. */
  readonly leading?: ReactNode
  readonly onClick?: () => void
  readonly active?: boolean
  readonly disabled?: boolean
  /** Left inset utility for the hairline divider (e.g. "left-3.5" or "left-12" after an icon). */
  readonly inset?: string
  /** Short target key registered via useUiTarget. */
  readonly target?: string
  readonly className?: string
  readonly children?: ReactNode
}

function resolveRowLayoutClass(stack: 'never' | 'sm' | 'always', align: 'center' | 'start'): string {
  if (stack === 'always') {
    return 'flex-col items-stretch gap-2'
  }
  if (stack === 'sm') {
    return align === 'start'
      ? 'flex-col items-stretch gap-2 @[420px]/settings-card:flex-row @[420px]/settings-card:items-start @[420px]/settings-card:justify-between @[420px]/settings-card:gap-3'
      : 'flex-col items-stretch gap-2 @[420px]/settings-card:flex-row @[420px]/settings-card:items-center @[420px]/settings-card:justify-between @[420px]/settings-card:gap-3'
  }
  return align === 'start'
    ? 'flex-row items-start justify-between gap-3'
    : 'flex-row items-center justify-between gap-3'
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
  target,
  className,
  children,
}: SettingsRowProps) {
  const { ref, targetProps } = useUiTarget<HTMLElement>(target)

  const hasStructuredHeader =
    label !== undefined || description !== undefined || leading !== undefined

  const baseClass = cn(
    'group/row relative flex w-full text-left text-[14px] text-ink',
    resolveRowLayoutClass(stack, align),
    settingsRowSize(summary ? 'summary' : stack === 'always' ? 'stacked' : 'standard'),
    active && 'settings-row-active',
    disabled && 'pointer-events-none opacity-45',
    className,
  )

  const hairline =
    first === true ? null : (
      <span
        aria-hidden="true"
        className={cn(
          settingsRowDivider,
          first === undefined && 'group-first/row:hidden',
          inset,
        )}
      />
    )

  const content = hasStructuredHeader ? (
    <>
      <div className={cn('flex min-w-0 flex-1 gap-3', align === 'start' ? 'items-start' : 'items-center')}>
        {leading && <span className="flex shrink-0 items-center">{leading}</span>}
        <RowLabel text={label} sub={description} />
      </div>
      {children !== undefined && children !== null && typeof children !== 'boolean' && (
        <div
          className={cn(
            stack === 'always'
              ? 'w-full'
              : stack === 'sm'
                ? 'w-full @[420px]/settings-card:w-auto @[420px]/settings-card:shrink-0'
                : 'shrink-0',
          )}
        >
          {children}
        </div>
      )}
    </>
  ) : (
    children
  )

  if (onClick) {
    return (
      <button
        {...touchFeedback}
        ref={ref as (node: HTMLButtonElement | null) => void}
        {...targetProps}
        data-settings-divider={divider ? undefined : 'false'}
        data-row-summary={summary ? '' : undefined}
        type="button"
        disabled={disabled}
        onClick={onClick}
        className={cn(baseClass, 'settings-row-action outline-none')}
      >
        {hairline}
        {content}
      </button>
    )
  }

  return (
    <div
      ref={ref as (node: HTMLDivElement | null) => void}
      {...targetProps}
      data-settings-divider={divider ? undefined : 'false'}
      data-row-summary={summary ? '' : undefined}
      className={baseClass}
    >
      {hairline}
      {content}
    </div>
  )
}

/** A full-row detail link with independent sibling controls, without nesting buttons. */
export function SettingsRowLink({
  label, onClick, children,
}: {
  readonly label: string
  readonly onClick: () => void
  readonly children: ReactNode
}) {
  return (
    <>
      <button
        {...touchFeedback}
        type="button"
        aria-label={label}
        onClick={onClick}
        className="settings-row-action absolute inset-0 outline-none"
      />
      <div className="pointer-events-none relative flex min-w-0 flex-1 items-center gap-3">
        {children}
      </div>
    </>
  )
}

export interface RowLabelProps {
  readonly text: ReactNode
  readonly sub?: ReactNode
  readonly truncate?: boolean
  readonly className?: string
}

/** Primary row label with optional muted subtitle. */
export function RowLabel({ text, sub, truncate = false, className }: RowLabelProps) {
  return (
    <span className={cn('block min-w-0 flex-1', sub && 'settings-row-caption', className)}>
      <span className={cn('block leading-[1.35]', truncate && 'truncate')}>{text}</span>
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
  )
}

export interface SectionActionProps {
  readonly onClick?: () => void
  readonly disabled?: boolean
  readonly className?: string
  readonly children: ReactNode
}

/** Compact pill action rendered beside a SettingsSection title. */
export function SectionAction({
  onClick,
  disabled = false,
  className,
  children,
}: SectionActionProps) {
  return (
    <button
      {...touchFeedback}
      type="button"
      disabled={disabled}
      onClick={onClick}
      className={cn(
        'flex shrink-0 items-center gap-1 rounded-full px-2 py-0.5 text-[12px] leading-4 text-ink-3 outline-none hover:bg-hover hover:text-ink focus-visible:bg-hover focus-visible:text-ink disabled:pointer-events-none disabled:opacity-40',
        className,
      )}
    >
      {children}
    </button>
  )
}
