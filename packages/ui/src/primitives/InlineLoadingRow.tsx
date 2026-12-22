import type { ReactNode } from 'react'
import { cn } from './cn'
import { Spinner } from './Spinner'
import { settingsRowSize } from './settings-row'

export interface InlineLoadingRowProps {
  /** Spinner & typography scale: `'sm'` (`12.5px` / `14px` spinner) or `'md'` (`14px` / `16px` spinner). */
  readonly size?: 'sm' | 'md'
  /** Render inside a bordered recessed frame for inline form/dialog loading states. */
  readonly bordered?: boolean
  /** Named layout context: `'card-row'` matches `SettingsRow` rhythm inside a section card; `'tab'` adds vertical breathing room. */
  readonly surface?: 'card-row' | 'tab'
  readonly className?: string
  readonly children?: ReactNode
}

export function InlineLoadingRow({
  surface,
  size = surface === 'card-row' ? 'md' : 'sm',
  bordered = false,
  className,
  children,
}: InlineLoadingRowProps) {
  return (
    <div
      data-slot="inline-loading-row"
      className={cn(
        'flex items-center gap-2 text-ink-3',
        size === 'md' ? 'text-[14px]' : 'text-[12.5px]',
        bordered && 'rounded-xl border border-line bg-rail p-3',
        surface === 'card-row' && settingsRowSize(),
        surface === 'tab' && 'px-2 py-8',
        className,
      )}
    >
      <Spinner size={size === 'md' ? 'md' : 'sm'} />
      {children !== undefined && children !== null && <span>{children}</span>}
    </div>
  )
}
