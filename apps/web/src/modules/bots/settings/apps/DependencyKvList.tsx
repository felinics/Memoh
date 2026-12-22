import { cn } from '@memohai/ui'

export interface DependencyKvRow {
  readonly label: string
  readonly value?: string | null
  readonly mono?: boolean
}

export interface DependencyKvListProps {
  readonly rows: readonly DependencyKvRow[]
  readonly className?: string
}

export function DependencyKvList({ rows, className }: DependencyKvListProps) {
  const visibleRows = rows.filter((row) => Boolean(row.value?.trim()))
  if (visibleRows.length === 0) return null

  return (
    <dl className={cn('text-[13px]', className)}>
      {visibleRows.map((row) => (
        <div
          key={row.label}
          className="flex items-start justify-between gap-4 border-b border-line py-2 last:border-b-0"
        >
          <dt className="shrink-0 text-ink-3">{row.label}</dt>
          <dd
            className={cn(
              'min-w-0 text-right break-all text-ink',
              row.mono && 'font-mono text-[12.5px]',
            )}
          >
            {row.value}
          </dd>
        </div>
      ))}
    </dl>
  )
}
