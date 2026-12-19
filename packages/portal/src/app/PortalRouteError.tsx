import { extractApiError, isChunkLoadError } from '@memoh/api-sdk';
import { Button, InlineCopyText, SurfaceCard, cn } from '@memoh/ui';
import { AlertTriangle, Home, RefreshCw, RotateCcw } from 'lucide-react';
import { useEffect } from 'react';
import { usePortalErrorFormatter } from '#shared/api/errorContext';
import { useMessages } from '#shared/i18n';
import { resetFailedLazyPanels } from '#shared/ui/lazyPanel';

export interface PortalRouteErrorProps {
  readonly error: unknown;
  readonly reset?: () => void;
  /** Optional navigation override for tests; defaults to window.location.assign('/'). */
  readonly onGoHome?: () => void;
  /** Optional reload override for tests; defaults to window.location.reload(). */
  readonly onReload?: () => void;
}

function defaultGoHome(): void {
  if (typeof window !== 'undefined') {
    window.location.assign('/');
  }
}

function defaultReload(): void {
  if (typeof window !== 'undefined') {
    window.location.reload();
  }
}

function RouteErrorView({
  error,
  reset,
  onGoHome = defaultGoHome,
  onReload = defaultReload,
  embedded,
}: PortalRouteErrorProps & { readonly embedded: boolean }) {
  const m = useMessages();
  const { describeError } = usePortalErrorFormatter();

  useEffect(() => {
    if (error !== undefined) {
      resetFailedLazyPanels(error);
    }
  }, [error]);

  const handleReset = reset
    ? () => {
        if (error !== undefined) {
          resetFailedLazyPanels(error);
        }
        reset();
      }
    : undefined;

  const chunkError = isChunkLoadError(error);
  const apiErr = extractApiError(error);
  const described = apiErr ? describeError(apiErr, { alwaysShowReferenceId: true }) : null;
  const referenceId = apiErr?.requestId?.trim() || null;

  const title = chunkError ? m.error_chunkTitle() : m.error_routeTitle();
  const description = chunkError ? m.error_chunkDesc() : (described?.title ?? m.error_routeDesc());

  return (
    <div
      role="alert"
      className={cn(
        'flex w-full items-center justify-center bg-page px-4 text-ink',
        embedded ? 'min-h-[360px] py-12' : 'min-h-dvh py-16',
      )}
    >
      <SurfaceCard className="flex w-full max-w-[440px] flex-col items-center gap-4 rounded-2xl p-6 text-center">
        <span
          className={cn(
            'grid size-11 place-items-center rounded-full',
            chunkError ? 'bg-accent/12 text-accent' : 'bg-danger/10 text-danger',
          )}
        >
          {chunkError ? <RefreshCw size={20} aria-hidden="true" /> : <AlertTriangle size={20} aria-hidden="true" />}
        </span>

        <div className="space-y-1.5">
          <h1 data-sentry-unmask="" className="text-[18px] leading-snug font-medium tracking-[-0.02em] text-ink">
            {title}
          </h1>
          <p data-sentry-unmask="" className="text-[13.5px] leading-relaxed text-ink-3">
            {description}
          </p>
        </div>

        {referenceId && (
          <div
            data-slot="error-correlation"
            className="inline-flex max-w-full flex-wrap items-center justify-center gap-x-1.5 gap-y-0.5 text-[12px] text-ink-3"
          >
            <span data-sentry-unmask="" className="shrink-0">
              {m.error_referenceId()}:
            </span>
            <InlineCopyText value={referenceId} copyLabel={m.common_copy()} copiedLabel={m.common_copied()}>
              {referenceId}
            </InlineCopyText>
          </div>
        )}

        <div className="flex w-full flex-wrap items-center justify-center gap-2 pt-1">
          {chunkError ? (
            <>
              <Button variant="primary" size="sm" data-sentry-unmask="" onClick={onReload}>
                <RefreshCw size={14} aria-hidden="true" />
                {m.error_reloadPage()}
              </Button>
              <Button variant="secondary" size="sm" data-sentry-unmask="" onClick={onGoHome}>
                <Home size={14} aria-hidden="true" />
                {m.error_goHome()}
              </Button>
            </>
          ) : (
            <>
              {handleReset && (
                <Button variant="primary" size="sm" data-sentry-unmask="" onClick={handleReset}>
                  <RotateCcw size={14} aria-hidden="true" />
                  {m.common_retry()}
                </Button>
              )}
              <Button variant="secondary" size="sm" data-sentry-unmask="" onClick={onGoHome}>
                <Home size={14} aria-hidden="true" />
                {m.error_goHome()}
              </Button>
              <Button variant="ghost" size="sm" data-sentry-unmask="" onClick={onReload}>
                <RefreshCw size={14} aria-hidden="true" />
                {m.error_reloadPage()}
              </Button>
            </>
          )}
        </div>
      </SurfaceCard>
    </div>
  );
}

/**
 * Full-viewport TanStack Router error component for root and unauthenticated routes.
 * Never displays raw JavaScript error messages; surfaces a copyable Reference ID only
 * when the thrown error is a MemohApiError carrying a requestId.
 */
export function PortalRouteError(props: PortalRouteErrorProps) {
  return <RouteErrorView {...props} embedded={false} />;
}

/**
 * Embedded TanStack Router error component for authenticated routes inside AppShellFrame.
 */
export function PortalEmbeddedRouteError(props: PortalRouteErrorProps) {
  return <RouteErrorView {...props} embedded />;
}
