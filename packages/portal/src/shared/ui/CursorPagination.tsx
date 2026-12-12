import { Button } from './Button';

export interface CursorPaginationProps {
  readonly prevPageToken?: string;
  readonly nextPageToken?: string;
  readonly loading?: boolean;
  readonly prevLabel: string;
  readonly nextLabel: string;
  readonly onNavigate: (pageToken: string) => void;
}

export function CursorPagination({
  prevPageToken,
  nextPageToken,
  loading = false,
  prevLabel,
  nextLabel,
  onNavigate,
}: CursorPaginationProps) {
  if (!prevPageToken && !nextPageToken) {
    return null;
  }

  return (
    <div className="flex w-full items-center justify-between gap-2">
      <Button
        variant="secondary"
        size="xs"
        disabled={!prevPageToken || loading}
        onClick={() => {
          if (prevPageToken) onNavigate(prevPageToken);
        }}
      >
        {prevLabel}
      </Button>
      <Button
        variant="secondary"
        size="xs"
        disabled={!nextPageToken || loading}
        onClick={() => {
          if (nextPageToken) onNavigate(nextPageToken);
        }}
      >
        {nextLabel}
      </Button>
    </div>
  );
}
