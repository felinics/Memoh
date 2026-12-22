import type { ComponentPropsWithRef, ReactNode } from 'react'
import { cardFrame } from './card-frame'
import { cn } from './cn'
import { ScrollArea } from './ScrollArea'
import { Spinner } from './Spinner'

export interface TableProps extends ComponentPropsWithRef<'table'> {
  /** Keep a visible 1px border in dark mode when nested inside another surface/dialog. */
  readonly bordered?: boolean
  readonly containerClassName?: string
}

export function Table({
  bordered = false,
  containerClassName,
  className,
  ref,
  ...rest
}: TableProps) {
  return (
    <ScrollArea
      data-slot="table-container"
      orientation="horizontal"
      className={cn(
        'w-full',
        cardFrame(bordered),
        containerClassName,
      )}
    >
      <table
        ref={ref}
        data-slot="table"
        className={cn('w-full border-collapse caption-bottom text-[13.5px] text-ink tabular-nums', className)}
        {...rest}
      />
    </ScrollArea>
  )
}

export type TableHeaderProps = ComponentPropsWithRef<'thead'>

export function TableHeader({ className, ref, ...rest }: TableHeaderProps) {
  return (
    <thead
      ref={ref}
      data-slot="table-header"
      className={cn('[&_tr]:border-b [&_tr]:border-line', className)}
      {...rest}
    />
  )
}

export type TableBodyProps = ComponentPropsWithRef<'tbody'>

export function TableBody({ className, ref, ...rest }: TableBodyProps) {
  return (
    <tbody
      ref={ref}
      data-slot="table-body"
      className={cn('[&_tr:last-child]:border-0', className)}
      {...rest}
    />
  )
}

export type TableFooterProps = ComponentPropsWithRef<'tfoot'>

export function TableFooter({ className, ref, ...rest }: TableFooterProps) {
  return (
    <tfoot
      ref={ref}
      data-slot="table-footer"
      className={cn(
        'border-t border-line bg-inset font-medium text-ink [&>tr]:last:border-b-0',
        className,
      )}
      {...rest}
    />
  )
}

export interface TableRowProps extends ComponentPropsWithRef<'tr'> {
  /** Enable instant hover/press feedback for rows that navigate or toggle selection. */
  readonly interactive?: boolean
  readonly selected?: boolean
}

export function TableRow({
  interactive = false,
  selected = false,
  className,
  ref,
  ...rest
}: TableRowProps) {
  return (
    <tr
      ref={ref}
      data-slot="table-row"
      data-selected={selected ? 'true' : undefined}
      className={cn(
        'border-b border-line data-[selected=true]:bg-selected',
        interactive && 'cursor-pointer hover:bg-hover-soft active:bg-press',
        className,
      )}
      {...rest}
    />
  )
}

export interface TableHeadProps extends ComponentPropsWithRef<'th'> {
  readonly align?: 'left' | 'center' | 'right'
}

export function TableHead({ align = 'left', className, ref, ...rest }: TableHeadProps) {
  return (
    <th
      ref={ref}
      data-slot="table-head"
      className={cn(
        'h-10 px-3.5 align-middle text-[12px] font-medium whitespace-nowrap text-ink-3',
        align === 'right' ? 'text-right' : align === 'center' ? 'text-center' : 'text-left',
        className,
      )}
      {...rest}
    />
  )
}

export interface TableCellProps extends ComponentPropsWithRef<'td'> {
  readonly align?: 'left' | 'center' | 'right'
  readonly numeric?: boolean
}

export function TableCell({
  align,
  numeric = false,
  className,
  ref,
  ...rest
}: TableCellProps) {
  const effectiveAlign = align ?? (numeric ? 'right' : 'left')
  return (
    <td
      ref={ref}
      data-slot="table-cell"
      className={cn(
        'px-3.5 py-2.5 align-middle text-[13.5px] font-normal text-ink',
        numeric && 'tabular-nums',
        effectiveAlign === 'right'
          ? 'text-right'
          : effectiveAlign === 'center'
            ? 'text-center'
            : 'text-left',
        className,
      )}
      {...rest}
    />
  )
}

export type TableCaptionProps = ComponentPropsWithRef<'caption'>

export function TableCaption({ className, ref, ...rest }: TableCaptionProps) {
  return (
    <caption
      ref={ref}
      data-slot="table-caption"
      className={cn('px-3.5 py-2.5 text-left text-[12px] text-ink-3', className)}
      {...rest}
    />
  )
}

export interface TableEmptyProps {
  readonly colSpan: number
  readonly icon?: ReactNode
  readonly title?: ReactNode
  readonly description?: ReactNode
  readonly action?: ReactNode
  readonly loading?: boolean
  readonly className?: string
  readonly children?: ReactNode
}

export function TableEmpty({
  colSpan,
  icon,
  title,
  description,
  action,
  loading = false,
  className,
  children,
}: TableEmptyProps) {
  return (
    <TableRow className="border-0">
      <TableCell colSpan={colSpan} className={cn('py-10 text-center text-ink-3', className)}>
        {loading ? (
          <div className="flex items-center justify-center gap-2 text-[13px] text-ink-3">
            <Spinner size="sm" />
            {children ?? title}
          </div>
        ) : (
          <div className="flex flex-col items-center justify-center gap-1.5">
            {icon && <span className="mb-1 text-ink-3">{icon}</span>}
            {title && <p className="text-[13.5px] font-medium text-ink">{title}</p>}
            {description && (
              <p className="max-w-sm text-[12.5px] leading-relaxed text-ink-3">{description}</p>
            )}
            {children && <div className="text-[13px] text-ink-3">{children}</div>}
            {action && <div className="mt-2">{action}</div>}
          </div>
        )}
      </TableCell>
    </TableRow>
  )
}
