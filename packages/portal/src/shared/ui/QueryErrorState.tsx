import { Button, CopyButton, cn } from '@memoh/ui';
import { AlertCircle, RotateCcw } from 'lucide-react';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { useMessages } from '#shared/i18n';

export interface QueryErrorStateProps {
  readonly error: unknown;
  readonly onRetry?: () => void;
  readonly retrying?: boolean;
  /** Shown as a one-click recovery CTA when the error is pagination.invalid_page_token. */
  readonly onResetPage?: () => void;
  readonly fallback?: string;
  readonly alwaysShowReferenceId?: boolean;
  /** Compact inline layout suited for SettingsSection cards. */
  readonly compact?: boolean;
  readonly className?: string;
}

/**
 * Unified initial-load query failure surface for customer portal panels and cards.
 * Never leaks raw backend English messages; shows a copyable Reference ID only when the
 * error crosses the reference-ID threshold (5xx, internal, dependency, timeout, or forced).
 */
export function QueryErrorState({
  error,
  onRetry,
  retrying = false,
  onResetPage,
  fallback,
  alwaysShowReferenceId,
  compact = false,
  className,
}: QueryErrorStateProps) {
  const m = useMessages();
  const { describeError } = usePortalErrorFormatter();
  const described = describeError(error, { fallback, alwaysShowReferenceId });
  const showResetPage = described.isInvalidPageToken && Boolean(onResetPage);

  return (
    <div
      role="alert"
      className={cn(
        'flex flex-col items-center justify-center text-center',
        compact
          ? 'gap-2.5 px-4 py-5'
          : 'gap-3 rounded-[var(--radius-card)] border border-danger/25 bg-danger/5 px-6 py-8',
        className,
      )}
    >
      <div className="flex max-w-md items-start justify-center gap-2 text-[13px] leading-relaxed text-danger">
        <AlertCircle size={15} className="mt-0.5 shrink-0" aria-hidden="true" />
        <span data-sentry-unmask="">{described.title}</span>
      </div>

      {described.showReferenceId && described.requestId && (
        <div className="inline-flex items-center gap-1.5 rounded-[var(--radius-control)] border border-line bg-inset px-2.5 py-1 text-[11.5px] text-ink-3">
          <span data-sentry-unmask="">{m.error_referenceId()}:</span>
          <code className="font-mono text-ink-2 select-text">{described.requestId}</code>
          <CopyButton value={described.requestId} copyLabel={m.common_copy()} copiedLabel={m.common_copied()} />
        </div>
      )}

      {(showResetPage || onRetry) && (
        <div className="flex flex-wrap items-center justify-center gap-2 pt-0.5">
          {showResetPage && onResetPage && (
            <Button variant="primary" size="xs" data-sentry-unmask="" onClick={onResetPage}>
              {m.error_backToFirstPage()}
            </Button>
          )}
          {onRetry && (
            <Button variant="secondary" size="xs" data-sentry-unmask="" loading={retrying} onClick={onRetry}>
              <RotateCcw size={13} aria-hidden="true" />
              {m.common_retry()}
            </Button>
          )}
        </div>
      )}
    </div>
  );
}
