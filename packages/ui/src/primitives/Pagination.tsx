import { ChevronLeft, ChevronRight, MoreHorizontal } from 'lucide-react'
import type { ReactNode } from 'react'
import { Button } from './Button'
import { cn } from './cn'
import { Select } from './Select'
import { useUiLabels } from './ui-labels'

interface PaginationBaseProps {
  readonly disabled?: boolean
  readonly previousLabel?: string
  readonly nextLabel?: string
  readonly className?: string
}

export interface OffsetPaginationProps extends PaginationBaseProps {
  readonly mode?: 'offset'
  /** 1-based current page number. */
  readonly page: number
  readonly totalPages: number
  readonly onPageChange: (page: number) => void
}

export interface CursorPaginationProps extends PaginationBaseProps {
  readonly mode: 'cursor'
  readonly hasPrevious: boolean
  readonly hasNext: boolean
  readonly onPrevious: () => void
  readonly onNext: () => void
  readonly pageLabel?: ReactNode
}

export type PaginationProps = OffsetPaginationProps | CursorPaginationProps

function buildPageWindow(current: number, total: number): (number | 'ellipsis-left' | 'ellipsis-right')[] {
  if (total <= 7) {
    return Array.from({ length: total }, (_, idx) => idx + 1)
  }

  const pages: (number | 'ellipsis-left' | 'ellipsis-right')[] = [1]
  const start = Math.max(2, current - 1)
  const end = Math.min(total - 1, current + 1)

  if (start > 2) {
    pages.push('ellipsis-left')
  }
  for (let p = start; p <= end; p += 1) {
    pages.push(p)
  }
  if (end < total - 1) {
    pages.push('ellipsis-right')
  }
  pages.push(total)
  return pages
}

export function Pagination(props: PaginationProps) {
  const labels = useUiLabels()
  const prevLabel = props.previousLabel ?? labels.previousPage
  const nextLabel = props.nextLabel ?? labels.nextPage

  if (props.mode === 'cursor') {
    const { hasPrevious, hasNext, onPrevious, onNext, pageLabel, disabled = false, className } = props
    return (
      <nav
        aria-label={labels.pagination}
        data-slot="pagination"
        className={cn('inline-flex items-center gap-1.5', className)}
      >
        <Button
          type="button"
          variant="ghost"
          size="xs"
          disabled={disabled || !hasPrevious}
          onClick={onPrevious}
          leadingIcon={<ChevronLeft size={14} strokeWidth={1.75} aria-hidden="true" />}
        >
          {prevLabel}
        </Button>
        {pageLabel && (
          <span className="px-2 text-[12.5px] text-ink-2 tabular-nums">{pageLabel}</span>
        )}
        <Button
          type="button"
          variant="ghost"
          size="xs"
          disabled={disabled || !hasNext}
          onClick={onNext}
          trailingIcon={<ChevronRight size={14} strokeWidth={1.75} aria-hidden="true" />}
        >
          {nextLabel}
        </Button>
      </nav>
    )
  }

  const { page, totalPages, onPageChange, disabled = false, className } = props
  const safeTotal = Math.max(1, totalPages)
  const safePage = Math.max(1, Math.min(safeTotal, page))
  const items = buildPageWindow(safePage, safeTotal)

  return (
    <nav
      aria-label={labels.pagination}
      data-slot="pagination"
      className={cn('inline-flex items-center gap-1', className)}
    >
      <Button
        type="button"
        variant="ghost"
        size="xs"
        disabled={disabled || safePage <= 1}
        aria-label={prevLabel}
        onClick={() => onPageChange(safePage - 1)}
        className="px-2"
      >
        <ChevronLeft size={14} strokeWidth={1.75} aria-hidden="true" />
      </Button>

      {items.map((item) => {
        if (item === 'ellipsis-left' || item === 'ellipsis-right') {
          return (
            <span
              key={item}
              aria-hidden="true"
              className="grid size-7 place-items-center text-ink-3"
            >
              <MoreHorizontal size={14} strokeWidth={1.75} />
            </span>
          )
        }

        const isCurrent = item === safePage
        return (
          <button
            key={item}
            type="button"
            disabled={disabled}
            aria-current={isCurrent ? 'page' : undefined}
            onClick={() => onPageChange(item)}
            className={cn(
              'grid h-7 min-w-7 place-items-center rounded-full px-1.5 text-[12.5px] font-medium tabular-nums outline-none focus-visible:ring-2 focus-visible:ring-accent disabled:pointer-events-none disabled:opacity-40',
              isCurrent
                ? 'bg-selected text-ink'
                : 'text-ink-2 hover:bg-hover hover:text-ink active:bg-press',
            )}
          >
            {item}
          </button>
        )
      })}

      <Button
        type="button"
        variant="ghost"
        size="xs"
        disabled={disabled || safePage >= safeTotal}
        aria-label={nextLabel}
        onClick={() => onPageChange(safePage + 1)}
        className="px-2"
      >
        <ChevronRight size={14} strokeWidth={1.75} aria-hidden="true" />
      </Button>
    </nav>
  )
}

interface TablePaginationBarSharedProps {
  /** Custom summary slot (e.g. localized "Showing X–Y of Z"). Auto-generated in offset mode when omitted. */
  readonly summary?: ReactNode
  readonly pageSize?: number
  readonly pageSizeOptions?: readonly number[]
  readonly onPageSizeChange?: (pageSize: number) => void
  readonly rowsPerPageLabel?: string
  readonly previousLabel?: string
  readonly nextLabel?: string
  readonly disabled?: boolean
  readonly className?: string
}

export interface OffsetTablePaginationBarProps extends TablePaginationBarSharedProps {
  readonly mode?: 'offset'
  readonly page: number
  readonly pageSize: number
  readonly total: number
  readonly onPageChange: (page: number) => void
}

export interface CursorTablePaginationBarProps extends TablePaginationBarSharedProps {
  readonly mode: 'cursor'
  readonly hasPrevious: boolean
  readonly hasNext: boolean
  readonly onPrevious: () => void
  readonly onNext: () => void
  readonly pageLabel?: ReactNode
}

export type TablePaginationBarProps =
  | OffsetTablePaginationBarProps
  | CursorTablePaginationBarProps

export function TablePaginationBar(props: TablePaginationBarProps) {
  const labels = useUiLabels()
  const {
    summary,
    pageSize,
    pageSizeOptions,
    onPageSizeChange,
    rowsPerPageLabel,
    previousLabel,
    nextLabel,
    disabled = false,
    className,
  } = props

  let resolvedSummary = summary
  if (resolvedSummary === undefined && props.mode !== 'cursor') {
    const { page, pageSize: size, total } = props
    if (total > 0) {
      const start = Math.min(total, (Math.max(1, page) - 1) * size + 1)
      const end = Math.min(total, Math.max(1, page) * size)
      resolvedSummary = labels.formatPaginationSummary(start, end, total)
    } else {
      resolvedSummary = labels.paginationEmpty
    }
  }

  const showPageSize =
    Boolean(pageSizeOptions && pageSizeOptions.length > 0 && pageSize !== undefined && onPageSizeChange)

  return (
    <div
      data-slot="table-pagination-bar"
      className={cn(
        'flex flex-wrap items-center justify-between gap-3 px-3.5 py-2.5 text-[12.5px] text-ink-3 tabular-nums',
        className,
      )}
    >
      <div className="min-w-0 truncate">{resolvedSummary}</div>

      <div className="flex flex-wrap items-center gap-3">
        {showPageSize && pageSize !== undefined && pageSizeOptions && onPageSizeChange && (
          <div className="flex items-center gap-1.5">
            <span>{rowsPerPageLabel ?? labels.rowsPerPage}</span>
            <Select<string>
              label={rowsPerPageLabel ?? labels.rowsPerPage}
              value={String(pageSize)}
              options={pageSizeOptions.map((opt) => ({
                value: String(opt),
                label: String(opt),
              }))}
              onValueChange={(next) => {
                const parsed = Number(next)
                if (Number.isFinite(parsed) && parsed > 0) {
                  onPageSizeChange(parsed)
                }
              }}
              width="w-[88px]"
              disabled={disabled}
              className="h-7"
            />
          </div>
        )}

        {props.mode === 'cursor' ? (
          <Pagination
            mode="cursor"
            hasPrevious={props.hasPrevious}
            hasNext={props.hasNext}
            onPrevious={props.onPrevious}
            onNext={props.onNext}
            pageLabel={props.pageLabel}
            previousLabel={previousLabel}
            nextLabel={nextLabel}
            disabled={disabled}
          />
        ) : (
          <Pagination
            mode="offset"
            page={props.page}
            totalPages={Math.max(1, Math.ceil(props.total / Math.max(1, props.pageSize)))}
            onPageChange={props.onPageChange}
            previousLabel={previousLabel}
            nextLabel={nextLabel}
            disabled={disabled}
          />
        )}
      </div>
    </div>
  )
}
