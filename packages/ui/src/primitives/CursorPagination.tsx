import { Button } from './Button';
import { cn } from './cn';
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
    <nav aria-label={resolvedAriaLabel} className={cn('flex w-full items-center justify-between gap-2', className)}>
      <Button
        variant="secondary"
        size="xs"
        disabled={!prevPageToken || loading}
        onClick={() => {
          if (prevPageToken) onNavigate(prevPageToken);
        }}
      >
        {resolvedPrevLabel}
      </Button>
      <Button
        variant="secondary"
        size="xs"
        disabled={!nextPageToken || loading}
        onClick={() => {
          if (nextPageToken) onNavigate(nextPageToken);
        }}
      >
        {resolvedNextLabel}
      </Button>
    </nav>
  );
}
