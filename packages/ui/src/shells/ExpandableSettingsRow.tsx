import { ChevronDown } from 'lucide-react';
import { useId, useState, type ReactNode } from 'react';
import { cn } from '../primitives/cn';
import { RowLabel } from './SettingsSection';

export interface ExpandableSettingsRowProps {
  readonly label?: ReactNode;
  readonly description?: ReactNode;
  readonly content?: ReactNode;
  readonly leading?: ReactNode;
  readonly trailing?: ReactNode;
  readonly open?: boolean;
  readonly defaultOpen?: boolean;
  readonly onOpenChange?: (open: boolean) => void;
  readonly first?: boolean;
  readonly divider?: boolean;
  readonly inset?: string;
  readonly disabled?: boolean;
  readonly className?: string;
  readonly contentClassName?: string;
  readonly children: ReactNode;
}

/**
 * Disclosure row inside `SettingsSection` that expands a smooth grid-collapsed body
 * within the same hairline-bounded unit.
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
  className,
  contentClassName,
  children,
}: ExpandableSettingsRowProps) {
  const panelId = useId();
  const [uncontrolledOpen, setUncontrolledOpen] = useState(defaultOpen);

  const isControlled = controlledOpen !== undefined;
  const isOpen = isControlled ? controlledOpen : uncontrolledOpen;

  function toggle() {
    if (disabled) return;
    const next = !isOpen;
    if (!isControlled) {
      setUncontrolledOpen(next);
    }
    onOpenChange?.(next);
  }

  return (
    <div
      data-slot="expandable-settings-row"
      data-settings-divider={divider ? undefined : 'false'}
      className={cn('group/row relative w-full', disabled && 'pointer-events-none opacity-45', className)}
    >
      {first !== true && (
        <span
          aria-hidden="true"
          className={cn(
            'pointer-events-none absolute top-0 right-3.5 h-px bg-line [[data-settings-divider=false]+_&]:hidden',
            first === undefined && 'group-first/row:hidden',
            inset,
          )}
        />
      )}

      <button
        type="button"
        disabled={disabled}
        aria-expanded={isOpen}
        aria-controls={panelId}
        onClick={toggle}
        className="flex min-h-11 w-full cursor-pointer items-center gap-3 px-3.5 py-2.5 text-left text-[13.5px] text-ink outline-none hover:bg-hover-soft focus-visible:bg-hover-soft"
      >
        {leading && <span className="flex shrink-0 items-center">{leading}</span>}

        <div className="min-w-0 flex-1">{content ?? <RowLabel text={label} sub={description} />}</div>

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

      <div
        id={panelId}
        data-open={isOpen ? 'true' : 'false'}
        aria-hidden={!isOpen || undefined}
        className="ui-collapse"
      >
        <div inert={!isOpen || undefined}>
          <div className={cn('px-3.5 pt-1 pb-3', contentClassName)}>{children}</div>
        </div>
      </div>
    </div>
  );
}
