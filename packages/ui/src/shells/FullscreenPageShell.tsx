import { ArrowLeft } from 'lucide-react';
import { useSyncExternalStore, type HTMLAttributes, type ReactNode } from 'react';
import { cn } from '../primitives/cn';
import { IconButton } from '../primitives/IconButton';
import { useUiLabels } from '../primitives/ui-labels';
import { useIsMobileViewport } from '../primitives/useIsMobileViewport';
import { MobileTopBar } from './MobileTopBar';

export type FullscreenPageShellAlign = 'center' | 'top';

export interface FullscreenPageShellProps extends Omit<HTMLAttributes<HTMLElement>, 'children'> {
  readonly mobileTitle?: ReactNode;
  readonly onBack?: () => void;
  readonly backLabel?: string;
  readonly trailing?: ReactNode;
  readonly align?: FullscreenPageShellAlign;
  readonly maxWidthClassName?: string;
  readonly contentClassName?: string;
  readonly className?: string;
  readonly children: ReactNode;
}

function subscribeNoop(): () => void {
  return () => {};
}

function getFalseSnapshot(): boolean {
  return false;
}

function subscribeWindowScrolled(onStoreChange: () => void): () => void {
  if (typeof window === 'undefined') return () => {};
  window.addEventListener('scroll', onStoreChange, { passive: true });
  return () => {
    window.removeEventListener('scroll', onStoreChange);
  };
}

function getWindowScrolledSnapshot(): boolean {
  return typeof window !== 'undefined' && window.scrollY > 0;
}

function useWindowScrolled(enabled: boolean): boolean {
  return useSyncExternalStore(
    enabled ? subscribeWindowScrolled : subscribeNoop,
    enabled ? getWindowScrolledSnapshot : getFalseSnapshot,
    getFalseSnapshot,
  );
}

/**
 * Full-viewport standalone page layout with a sticky `MobileTopBar` on narrow
 * viewports and viewport-pinned corner actions with centered or top-aligned
 * content on desktop viewports.
 */
export function FullscreenPageShell({
  mobileTitle,
  onBack,
  backLabel,
  trailing,
  align = 'center',
  maxWidthClassName = 'max-w-[1120px]',
  contentClassName,
  className,
  children,
  ...rest
}: FullscreenPageShellProps) {
  const isMobile = useIsMobileViewport();
  const labels = useUiLabels();
  const scrolled = useWindowScrolled(isMobile);
  const effectiveBackLabel = backLabel ?? labels.back;

  if (isMobile) {
    return (
      <main
        data-slot="fullscreen-page-shell"
        className={cn('relative flex min-h-dvh w-full flex-col bg-page text-ink', className)}
        {...rest}
      >
        <MobileTopBar
          surface="page"
          onBack={onBack}
          backLabel={effectiveBackLabel}
          title={mobileTitle}
          trailing={trailing}
          scrolled={scrolled}
        />

        <div
          data-slot="fullscreen-page-content"
          className={cn(
            'mx-auto flex w-full flex-col px-4 pt-4 pb-[calc(var(--safe-bottom,0px)+24px)]',
            maxWidthClassName,
            contentClassName,
          )}
        >
          {children}
        </div>
      </main>
    );
  }

  return (
    <main
      data-slot="fullscreen-page-shell"
      className={cn(
        'relative flex min-h-dvh w-full flex-col items-center bg-page px-6 text-ink',
        align === 'center' ? 'justify-center py-16' : 'pt-16 pb-12',
        className,
      )}
      {...rest}
    >
      {onBack && (
        <div className="absolute top-6 left-6 z-10">
          <IconButton label={effectiveBackLabel} size="md" onClick={onBack} data-fullscreen-back="">
            <ArrowLeft size={16} strokeWidth={1.75} aria-hidden="true" />
          </IconButton>
        </div>
      )}

      {trailing !== undefined && trailing !== null && (
        <div data-slot="fullscreen-page-trailing" className="absolute top-6 right-6 z-10 flex items-center gap-2">
          {trailing}
        </div>
      )}

      <div
        data-slot="fullscreen-page-content"
        className={cn('mx-auto flex w-full flex-col', maxWidthClassName, contentClassName)}
      >
        {children}
      </div>
    </main>
  );
}
