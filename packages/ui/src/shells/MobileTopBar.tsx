import { ChevronLeft } from 'lucide-react';
import type { ButtonHTMLAttributes, ReactNode, Ref } from 'react';
import { cn } from '../primitives/cn';
import { useUiLabels } from '../primitives/ui-labels';

export interface MobileTopBarButtonProps extends Omit<ButtonHTMLAttributes<HTMLButtonElement>, 'aria-label'> {
  readonly label: string;
  readonly children: ReactNode;
  readonly ref?: Ref<HTMLButtonElement>;
}

/**
 * 44x44px touch-sized action button for `MobileTopBar` leading and trailing slots.
 */
export function MobileTopBarButton({
  label,
  className,
  children,
  type = 'button',
  ref,
  ...rest
}: MobileTopBarButtonProps) {
  return (
    <button
      ref={ref}
      type={type}
      aria-label={label}
      className={cn(
        'inline-flex size-11 shrink-0 cursor-pointer items-center justify-center rounded-full text-ink outline-none transition-colors duration-100 select-none hover:bg-hover-soft active:bg-press focus-visible:bg-hover-soft disabled:pointer-events-none disabled:opacity-40',
        className,
      )}
      {...rest}
    >
      {children}
    </button>
  );
}

export interface MobileTopBarProps {
  readonly titleAlign?: 'start' | 'center';
  readonly title?: ReactNode;
  /** Render the leading back chevron button when provided. */
  readonly onBack?: () => void;
  readonly backLabel?: string;
  readonly leading?: ReactNode;
  readonly trailing?: ReactNode;
  /** Draws the subtle bottom hairline only while scrolled past the top edge. */
  readonly scrolled?: boolean;
  /** Background surface matching the enclosing full-screen view. Defaults to `'modal'`. */
  readonly surface?: 'modal' | 'page';
  /** Optional custom title element (e.g. `DialogTitle`) for dialog semantics. */
  readonly renderTitle?: (className: string) => ReactNode;
  readonly className?: string;
}

/**
 * Sticky 52px + `--safe-top` mobile navigation bar with 44x44px edge buttons,
 * optically centered title, and scroll-reactive hairline border.
 */
export function MobileTopBar({
  titleAlign = 'center',
  title,
  onBack,
  backLabel,
  leading,
  trailing,
  scrolled = false,
  surface = 'modal',
  renderTitle,
  className,
}: MobileTopBarProps) {
  const labels = useUiLabels();
  const effectiveBackLabel = backLabel ?? labels.back;

  const leadingNode =
    leading !== undefined ? (
      leading
    ) : onBack ? (
      <MobileTopBarButton label={effectiveBackLabel} onClick={onBack}>
        <ChevronLeft size={24} strokeWidth={1.9} aria-hidden="true" />
      </MobileTopBarButton>
    ) : null;

  const titleClass = 'min-w-0 truncate text-[16px] leading-snug font-semibold tracking-[-0.015em] text-ink';

  return (
    <header
      data-slot="mobile-top-bar"
      className={cn(
        'sticky top-0 z-20 shrink-0 border-b pt-[var(--safe-top)] transition-[border-color] duration-150 select-none',
        surface === 'page' ? 'bg-page' : 'bg-modal',
        scrolled ? 'border-line' : 'border-transparent',
        className,
      )}
    >
      <div
        className={cn(
          'grid h-[var(--phone-bar-height,52px)] items-center gap-1 pr-1.5 pl-1.5',
          titleAlign === 'start'
            ? 'grid-cols-[auto_minmax(0,1fr)_auto]'
            : 'grid-cols-[minmax(max-content,1fr)_minmax(0,auto)_minmax(max-content,1fr)]',
        )}
      >
        <div className="flex min-w-11 items-center justify-start gap-0.5">{leadingNode}</div>

        <div className={cn('flex min-w-0 items-center px-1', titleAlign === 'center' && 'justify-center text-center')}>
          {renderTitle ? renderTitle(titleClass) : title ? <h1 className={titleClass}>{title}</h1> : null}
        </div>

        <div className="flex min-w-11 items-center justify-end gap-0.5">{trailing}</div>
      </div>
    </header>
  );
}
