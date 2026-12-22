import { ChevronDown } from 'lucide-react'
import { useId, useState, type ReactNode } from 'react'
import { cn } from '../primitives/cn'
import { Collapse } from '../primitives/Collapse'
import { settingsRowDivider, settingsRowSize } from '../primitives/settings-row'
import { useUiTarget } from '../targets'
import { RowLabel } from './SettingsSection'
import { touchFeedback } from '../primitives/touch-feedback'

export interface ExpandableSettingsRowProps {
  readonly label?: ReactNode
  readonly description?: ReactNode
  /** Custom header body replacing `label`/`description`. */
  readonly content?: ReactNode
  readonly leading?: ReactNode
  readonly trailing?: ReactNode
  readonly open?: boolean
  readonly defaultOpen?: boolean
  readonly onOpenChange?: (open: boolean) => void
  /** Omit to automatically suppress the top hairline on :first-child; pass boolean to override. */
  readonly first?: boolean
  /** Whether to draw a hairline separating this row from the following row. Defaults to `true`. */
  readonly divider?: boolean
  readonly inset?: string
  readonly disabled?: boolean
  readonly target?: string
  readonly className?: string
  readonly contentClassName?: string
  /** Collapsible expanded body rendered seamlessly inside the same row unit. */
  readonly children: ReactNode
}

/**
 * Settings row whose header toggles a smooth `Collapse` body within the same hairline-bounded unit.
 */
export function ExpandableSettingsRow({
  label,
  description,
  content,
  leading,
  trailing,
  open: controlledOpen,
  defaultOpen = false,
  onOpenChange,
  first,
  divider = true,
  inset = 'left-3.5',
  disabled = false,
  target,
  className,
  contentClassName,
  children,
}: ExpandableSettingsRowProps) {
  const { ref, targetProps } = useUiTarget<HTMLDivElement>(target)
  const panelId = useId()
  const [uncontrolledOpen, setUncontrolledOpen] = useState(defaultOpen)

  const isControlled = controlledOpen !== undefined
  const isOpen = isControlled ? controlledOpen : uncontrolledOpen

  function toggle() {
    if (disabled) return
    const next = !isOpen
    if (!isControlled) {
      setUncontrolledOpen(next)
    }
    onOpenChange?.(next)
  }

  return (
    <div
      ref={ref}
      {...targetProps}
      data-slot="expandable-settings-row"
      data-settings-divider={divider ? undefined : 'false'}
      className={cn(
        'group/row relative w-full',
        disabled && 'pointer-events-none opacity-45',
        className,
      )}
    >
      {first !== true && (
        <span
          aria-hidden="true"
          className={cn(
            settingsRowDivider,
            first === undefined && 'group-first/row:hidden',
            inset,
          )}
        />
      )}

      <button
        {...touchFeedback}
        type="button"
        disabled={disabled}
        aria-expanded={isOpen}
        aria-controls={panelId}
        onClick={toggle}
        className={cn(
          'settings-row-action flex w-full items-center gap-3 text-left text-[14px] text-ink outline-none',
          settingsRowSize(content == null ? 'standard' : 'responsive'),
        )}
      >
        {leading && <span className="flex shrink-0 items-center">{leading}</span>}

        <div className="min-w-0 flex-1">
          {content ?? <RowLabel text={label} sub={description} />}
        </div>

        <div className="flex shrink-0 items-center gap-2.5">
          {trailing}
          <ChevronDown
            size={15}
            strokeWidth={1.65}
            aria-hidden="true"
            className={cn(
              'shrink-0 text-ink-3 transition-transform duration-150 ease-out motion-reduce:transition-none',
              isOpen && 'rotate-180',
            )}
          />
        </div>
      </button>

      <Collapse open={isOpen} id={panelId}>
        <div className={cn('px-3.5 pb-3 pt-1', contentClassName)}>{children}</div>
      </Collapse>
    </div>
  )
}
