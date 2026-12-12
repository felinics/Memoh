import { Button } from './Button';
import { cn } from './cn';
import { Spinner } from './Spinner';
import { useUiLabels } from './ui-labels';

export interface CursorPaginationProps {
  readonly prevPageToken?: string;
  readonly nextPageToken?: string;
  readonly loading?: boolean;
  readonly prevLabel?: string;
  readonly nextLabel?: string;
  readonly ariaLabel?: string;
  readonly className?: string;
  readonly onNavigate: (pageToken: string) => void;
}

export function CursorPagination({
  prevPageToken,
  nextPageToken,
  loading = false,
  prevLabel,
  nextLabel,
  ariaLabel,
  className,
  onNavigate,
}: CursorPaginationProps) {
  const labels = useUiLabels();

  if (!prevPageToken && !nextPageToken) {
    return null;
  }

  const resolvedPrevLabel = prevLabel ?? labels.previousPage;
  const resolvedNextLabel = nextLabel ?? labels.nextPage;
  const resolvedAriaLabel = ariaLabel ?? labels.pagination;

  return (
    <nav
      aria-label={resolvedAriaLabel}
      aria-busy={loading || undefined}
      data-loading={loading ? 'true' : undefined}
      className={cn('flex w-full items-center justify-between gap-2', className)}
    >
      <Button
        variant="secondary"
        size="xs"
        disabled={!prevPageToken || loading}
        onClick={() => {
          if (prevPageToken && !loading) onNavigate(prevPageToken);
        }}
      >
        {resolvedPrevLabel}
      </Button>
      <span
        aria-hidden={loading ? undefined : true}
        className={cn(
          'flex size-4 shrink-0 items-center justify-center text-ink-3 transition-opacity duration-150',
          loading ? 'opacity-100' : 'opacity-0',
        )}
      >
        {loading && <Spinner size="xs" label={labels.loading} />}
      </span>
      <Button
        variant="secondary"
        size="xs"
        disabled={!nextPageToken || loading}
        onClick={() => {
          if (nextPageToken && !loading) onNavigate(nextPageToken);
        }}
      >
        {resolvedNextLabel}
      </Button>
    </nav>
  );
}
