import { cva, type VariantProps } from 'class-variance-authority';
import { ChevronRight } from 'lucide-react';
import type { ReactNode } from 'react';
import { cn } from './cn';

export const calloutBannerVariants = cva(
  'flex w-full gap-3 rounded-card border border-card-border bg-surface px-4 text-left text-ink outline-none',
  {
    variants: {
      tone: {
        neutral: '',
        info: '',
        ok: '',
        warning: '',
        danger: '',
      },
      clickable: {
        true: 'flex-row items-center hover:bg-hover-layer active:bg-press-layer focus-visible:ring-2 focus-visible:ring-accent',
        false: '',
      },
    },
    defaultVariants: {
      tone: 'neutral',
      clickable: false,
    },
  },
);

export type CalloutBannerTone = NonNullable<VariantProps<typeof calloutBannerVariants>['tone']>;

const ICON_TONE_CLASS: Record<CalloutBannerTone, string> = {
  neutral: 'text-ink-2',
  info: 'text-accent',
  ok: 'text-status-ok',
  warning: 'text-status-warning',
  danger: 'text-danger',
};

/** Filled alert triangle matching solid warning semantics without noisy outline rings. */
export function SolidWarningIcon({ className }: { readonly className?: string }) {
  return (
    <svg
      viewBox="0 0 20 20"
      fill="none"
      aria-hidden="true"
      className={cn('size-[17px] shrink-0 text-status-warning', className)}
    >
      <path
        fill="currentColor"
        fillRule="evenodd"
        clipRule="evenodd"
        d="M8.485 2.495c.673-1.167 2.357-1.167 3.03 0l6.28 10.875c.673 1.167-.17 2.625-1.516 2.625H3.72c-1.347 0-2.189-1.458-1.515-2.625L8.485 2.495ZM10 6.5a.85.85 0 0 1 .85.85v3.15a.85.85 0 1 1-1.7 0V7.35A.85.85 0 0 1 10 6.5Zm0 7.75a1 1 0 1 0 0-2 1 1 0 0 0 0 2Z"
      />
    </svg>
  );
}

/** Filled alert circle matching solid error semantics without noisy outline rings. */
export function SolidDangerIcon({ className }: { readonly className?: string }) {
  return (
    <svg
      viewBox="0 0 20 20"
      fill="none"
      aria-hidden="true"
      className={cn('size-[17px] shrink-0 text-danger', className)}
    >
      <path
        fill="currentColor"
        fillRule="evenodd"
        clipRule="evenodd"
        d="M10 18a8 8 0 1 0 0-16 8 8 0 0 0 0 16Zm0-12a.85.85 0 0 1 .85.85v3.65a.85.85 0 1 1-1.7 0V6.85A.85.85 0 0 1 10 6Zm0 8.25a1 1 0 1 0 0-2 1 1 0 0 0 0 2Z"
      />
    </svg>
  );
}

/** Filled check circle matching solid success semantics without noisy outline rings. */
export function SolidOkIcon({ className }: { readonly className?: string }) {
  return (
    <svg
      viewBox="0 0 20 20"
      fill="none"
      aria-hidden="true"
      className={cn('size-[17px] shrink-0 text-status-ok', className)}
    >
      <path
        fill="currentColor"
        fillRule="evenodd"
        clipRule="evenodd"
        d="M10 18a8 8 0 1 0 0-16 8 8 0 0 0 0 16Zm3.857-9.809a.75.75 0 0 0-1.214-.882l-3.483 4.79-1.88-1.88a.75.75 0 1 0-1.06 1.061l2.5 2.5a.75.75 0 0 0 1.137-.089l4-5.5Z"
      />
    </svg>
  );
}

function renderDefaultIcon(tone: CalloutBannerTone): ReactNode {
  switch (tone) {
    case 'warning':
      return <SolidWarningIcon />;
    case 'danger':
      return <SolidDangerIcon />;
    case 'ok':
      return <SolidOkIcon />;
    case 'info':
    case 'neutral':
    default:
      return null;
  }
}

export interface CalloutBannerProps {
  readonly tone?: CalloutBannerTone;
  readonly title?: ReactNode;
  readonly description?: ReactNode;
  /** Optional trailing controls (e.g. Retry button). */
  readonly action?: ReactNode;
  /** Optional detail block rendered beneath description (e.g. request_id correlation). */
  readonly details?: ReactNode;
  /** Custom leading icon; omit to use the tone default (`warning`/`danger`/`ok` solid icon, none for `info`/`neutral`), or pass `null` to omit. */
  readonly icon?: ReactNode | null;
  readonly onClick?: () => void;
  readonly disabled?: boolean;
  readonly className?: string;
  readonly children?: ReactNode;
  readonly [dataAttr: `data-${string}`]: string | number | boolean | undefined;
}

export function CalloutBanner({
  tone = 'neutral',
  title,
  description,
  action,
  details,
  icon,
  onClick,
  disabled = false,
  className,
  children,
  ...rest
}: CalloutBannerProps) {
  const clickable = Boolean(onClick);
  const bodyBlockCount = (title ? 1 : 0) + (description ? 1 : 0) + (children ? 1 : 0);
  const singleLine = bodyBlockCount === 1 && !details;
  const resolvedIcon = icon === null ? null : icon !== undefined ? icon : renderDefaultIcon(tone);

  const leadingMarker = resolvedIcon ? (
    <span
      className={cn(
        'flex shrink-0 items-center',
        !singleLine && 'mt-[2px]',
        icon !== undefined && ICON_TONE_CLASS[tone],
      )}
    >
      {resolvedIcon}
    </span>
  ) : null;

  const textBody = (
    <div className="min-w-0 flex-1">
      {title && <p className="text-[13.5px] leading-snug font-semibold text-ink">{title}</p>}
      {description && (
        <p className={cn('leading-relaxed', title ? 'mt-1 text-[13px] text-ink-2' : 'text-[13.5px] text-ink')}>
          {description}
        </p>
      )}
      {children && (
        <div
          className={cn(
            'leading-relaxed',
            title && !description
              ? 'mt-1 text-[13px] text-ink-2'
              : title || description
                ? 'mt-2 text-[13px] text-ink-2'
                : 'text-[13.5px] text-ink',
          )}
        >
          {children}
        </div>
      )}
      {details && <div className={cn((title || description || children) && 'mt-2.5')}>{details}</div>}
    </div>
  );

  const verticalPad = singleLine ? 'py-3' : 'py-3.5';

  if (onClick) {
    return (
      <button
        {...rest}
        type="button"
        disabled={disabled}
        onClick={onClick}
        data-slot="callout-banner"
        data-tone={tone}
        className={cn(
          calloutBannerVariants({ tone, clickable: true }),
          verticalPad,
          disabled && 'pointer-events-none opacity-45',
          className,
        )}
      >
        <div className={cn('flex min-w-0 flex-1 gap-3', singleLine ? 'items-center' : 'items-start')}>
          {leadingMarker}
          {textBody}
        </div>

        {(action || clickable) && (
          <div className="flex shrink-0 items-center gap-2">
            {action}
            {clickable && !action && (
              <ChevronRight size={16} strokeWidth={1.65} className="text-ink-3" aria-hidden="true" />
            )}
          </div>
        )}
      </button>
    );
  }

  return (
    <div className={cn('@container/callout w-full', className)}>
      <div
        {...rest}
        role={tone === 'danger' ? 'alert' : 'status'}
        data-slot="callout-banner"
        data-tone={tone}
        className={cn(
          calloutBannerVariants({ tone, clickable: false }),
          verticalPad,
          singleLine ? 'items-center' : 'items-start',
        )}
      >
        <div className={cn('flex min-w-0 flex-1 gap-3', singleLine ? 'items-center' : 'items-start')}>
          {leadingMarker}
          <div className="flex min-w-0 flex-1 flex-col @[420px]/callout:flex-row @[420px]/callout:items-center @[420px]/callout:gap-3">
            {textBody}
            {action && (
              <div className="mt-2.5 flex shrink-0 flex-wrap items-center gap-2 @[420px]/callout:mt-0">{action}</div>
            )}
          </div>
        </div>
      </div>
    </div>
  );
}
