import { Button, CalloutBanner } from '@memoh/ui';
import { RotateCcw } from 'lucide-react';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { useMessages } from '#shared/i18n';

export interface InlineRefreshErrorBannerProps {
  readonly error: unknown;
  readonly onRetry?: () => void;
  readonly retrying?: boolean;
  readonly fallback?: string;
  readonly className?: string;
}

/**
 * Compact non-blocking alert banner displayed above previously loaded rows when a background
 * refresh fails, preserving existing data while offering an immediate retry control.
 */
export function InlineRefreshErrorBanner({
  error,
  onRetry,
  retrying = false,
  fallback,
  className,
}: InlineRefreshErrorBannerProps) {
  const m = useMessages();
  const { formatError } = usePortalErrorFormatter();
  const message = formatError(error, fallback);

  return (
    <CalloutBanner
      tone="danger"
      className={className}
      action={
        onRetry ? (
          <Button variant="secondary" size="xs" data-sentry-unmask="" loading={retrying} onClick={onRetry}>
            <RotateCcw size={12} aria-hidden="true" />
            {m.common_retry()}
          </Button>
        ) : undefined
      }
    >
      <span data-sentry-unmask="">{m.error_refreshFailedPrefix({ message })}</span>
    </CalloutBanner>
  );
}
