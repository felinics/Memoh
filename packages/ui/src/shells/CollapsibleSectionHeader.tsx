import { ChevronDown, ChevronRight } from 'lucide-react';
import type { ReactNode, Ref } from 'react';
import { cn } from '../primitives/cn';

export type CollapsibleSectionHeaderVariant = 'section' | 'group' | 'subgroup';

export interface CollapsibleSectionHeaderProps {
  readonly label: ReactNode;
  readonly collapsed: boolean;
  readonly contentId?: string;
  readonly onToggle: () => void;
  readonly variant?: CollapsibleSectionHeaderVariant;
  readonly leading?: ReactNode;
  readonly meta?: ReactNode;
  readonly actions?: ReactNode;
  readonly highlighted?: boolean;
  readonly buttonRef?: Ref<HTMLButtonElement>;
  readonly className?: string;
  readonly buttonClassName?: string;
}

const VARIANT_LABEL_CLASS: Record<CollapsibleSectionHeaderVariant, string> = {
  section: 'text-[13.5px] font-medium',
  group: 'text-[12.5px] font-medium',
  subgroup: 'text-[12px] font-medium',
};

const VARIANT_CHEVRON_SIZE: Record<CollapsibleSectionHeaderVariant, number> = {
  section: 14,
  group: 13.5,
  subgroup: 13,
};

export function CollapsibleSectionHeader({
  label,
  collapsed,
  contentId,
  onToggle,
  variant = 'section',
  leading,
  meta,
  actions,
  highlighted = false,
  buttonRef,
  className,
  buttonClassName,
}: CollapsibleSectionHeaderProps) {
  const chevronSize = VARIANT_CHEVRON_SIZE[variant];

  return (
    <div
      data-slot="collapsible-section-header"
      data-collapsed={collapsed ? 'true' : 'false'}
      className={cn(
        'flex h-7 w-full min-w-0 items-center justify-between gap-1 rounded-lg select-none',
        highlighted && 'bg-rail-hover text-ink-2',
        className,
      )}
    >
      <button
        ref={buttonRef}
        type="button"
        aria-expanded={!collapsed}
        aria-controls={contentId}
        onClick={onToggle}
        className={cn(
          'group/collapse flex h-full min-w-0 flex-1 cursor-pointer items-center gap-1 rounded-lg pl-2.5 text-left outline-none',
          actions ? 'pr-1' : 'pr-2.5',
          highlighted
            ? 'text-ink-2'
            : 'text-ink-3 hover:text-ink-2 focus-visible:bg-rail-hover focus-visible:text-ink-2',
          buttonClassName,
        )}
      >
        {leading && <span className="mr-0.5 flex shrink-0 items-center">{leading}</span>}
        <span className={cn('min-w-0 truncate', VARIANT_LABEL_CLASS[variant])}>{label}</span>
        {collapsed ? (
          <ChevronRight
            size={chevronSize}
            strokeWidth={1.75}
            aria-hidden="true"
            className={cn(
              'shrink-0 text-ink-3 group-hover/collapse:text-ink-2 group-focus-visible/collapse:text-ink-2',
              highlighted && 'text-ink-2',
            )}
          />
        ) : (
          <ChevronDown
            size={chevronSize}
            strokeWidth={1.75}
            aria-hidden="true"
            className={cn(
              'shrink-0 text-ink-3 group-hover/collapse:text-ink-2 group-focus-visible/collapse:text-ink-2',
              highlighted && 'text-ink-2',
            )}
          />
        )}
        {meta && <span className="ml-auto shrink-0 pl-1">{meta}</span>}
      </button>

      {actions && <div className="flex shrink-0 items-center gap-0.5 pr-1">{actions}</div>}
    </div>
  );
}
