import { Dialog as BaseDialog } from '@base-ui/react/dialog';
import { ChevronLeft, X } from 'lucide-react';
import { useEffect, useLayoutEffect, useRef, useState, type ReactNode } from 'react';
import { cn } from '../primitives/cn';
import { returnFocusOnKeyboard } from '../primitives/focus';
import { IconButton } from '../primitives/IconButton';
import { useUiLabels } from '../primitives/ui-labels';
import { useIsMobileViewport } from '../primitives/useIsMobileViewport';

export type ModalShellMobileView = 'index' | 'detail';

export interface ModalShellProps {
  readonly open: boolean;
  readonly onOpenChange: (open: boolean) => void;
  /** Visible heading rendered inside the scrolling content pane (`19px`, `pl-3.5`). Omit or pass `null`/`false` to hide the heading visually. */
  readonly title?: ReactNode;
  /** Accessible dialog title fallback when `title` is visually omitted or non-string. */
  readonly ariaTitle?: string;
  /** Optional action aligned opposite the title row on desktop and in the mobile detail top bar. */
  readonly titleAction?: ReactNode;
  /** Optional left navigation sidebar for the two-column desktop overlay. */
  readonly sidebar?: ReactNode;
  /** Desktop sidebar width in pixels. Defaults to `224`. */
  readonly sidebarWidth?: number;
  /** Whether to render the fixed top-right close button on desktop. Defaults to `true`. */
  readonly showClose?: boolean;
  readonly closeLabel?: string;
  /** Resets the content scroll position when changed (e.g. switching sections). */
  readonly scrollResetKey?: string;
  readonly finalFocus?: BaseDialog.Popup.Props['finalFocus'];
  /** Explicit override for mobile full-screen drill-down layout (defaults to viewport `< 48rem`). */
  readonly mobileLayout?: boolean;
  /** Controlled mobile (`< 48rem`) stack view: Level 1 `'index'` or Level 2 `'detail'`. */
  readonly mobileView?: ModalShellMobileView;
  /** Mobile (`< 48rem`) Level 1 index list rendered edge-to-edge. Falls back to `sidebar` when omitted. */
  readonly mobileIndexContent?: ReactNode;
  /** Mobile (`< 48rem`) Level 1 top bar title. */
  readonly mobileIndexTitle?: ReactNode;
  /** Mobile (`< 48rem`) Level 2 back handler (pops back to Level 1 index or closes). */
  readonly onMobileBack?: () => void;
  /** Mobile (`< 48rem`) accessible back button label. */
  readonly mobileBackLabel?: string;
  readonly className?: string;
  readonly contentClassName?: string;
  readonly children: ReactNode;
}

interface MobileTopHeaderProps {
  readonly title: ReactNode;
  readonly activeDialogTitle: boolean;
  readonly leading: ReactNode;
  readonly trailing?: ReactNode;
  readonly scrolled: boolean;
}

function MobileTopHeader({ title, activeDialogTitle, leading, trailing, scrolled }: MobileTopHeaderProps) {
  const titleClass = 'min-w-0 truncate text-[16px] leading-snug font-semibold tracking-[-0.015em] text-ink';
  return (
    <header
      className={cn(
        'sticky top-0 z-20 shrink-0 border-b bg-page pt-[var(--safe-top)] transition-[border-color] duration-150 select-none',
        scrolled ? 'border-line' : 'border-transparent',
      )}
    >
      <div className="grid h-[var(--phone-bar-height,52px)] grid-cols-[auto_minmax(0,1fr)_auto] items-center gap-1 pr-1.5 pl-1.5">
        <div className="flex min-w-11 items-center justify-start gap-0.5">{leading}</div>
        <div className="flex min-w-0 items-center px-1">
          {activeDialogTitle ? (
            <BaseDialog.Title className={titleClass}>{title}</BaseDialog.Title>
          ) : (
            <span className={titleClass}>{title}</span>
          )}
        </div>
        <div className="flex min-w-11 items-center justify-end gap-0.5">{trailing}</div>
      </div>
    </header>
  );
}

interface MobilePageStackProps {
  readonly view: ModalShellMobileView;
  readonly indexLayer: ReactNode;
  readonly detailLayer: ReactNode;
}

function MobilePageStack({ view, indexLayer, detailLayer }: MobilePageStackProps) {
  const detailRef = useRef<HTMLDivElement>(null);
  const [detailRetained, setDetailRetained] = useState(view === 'detail');
  const renderDetail = view === 'detail' || detailRetained;

  useLayoutEffect(() => {
    let cancelled = false;
    if (view === 'detail') {
      queueMicrotask(() => {
        if (!cancelled) setDetailRetained(true);
      });
      return () => {
        cancelled = true;
      };
    }
    const animations = detailRef.current?.getAnimations?.() ?? [];
    void Promise.allSettled(animations.map((animation) => animation.finished)).then(() => {
      if (!cancelled) setDetailRetained(false);
    });
    return () => {
      cancelled = true;
    };
  }, [view]);

  const layerClass =
    'ui-mobile-fade absolute inset-0 flex flex-col bg-page aria-hidden:pointer-events-none aria-hidden:opacity-0';

  return (
    <div
      data-slot="modal-shell-mobile-stack"
      data-mobile-view={view}
      className="relative min-h-0 flex-1 overflow-hidden"
    >
      <div
        data-slot="modal-shell-mobile-index"
        aria-hidden={view !== 'index'}
        inert={view !== 'index'}
        className={layerClass}
      >
        {indexLayer}
      </div>
      <div
        ref={detailRef}
        data-slot="modal-shell-mobile-detail"
        aria-hidden={view !== 'detail'}
        inert={view !== 'detail'}
        className={layerClass}
      >
        {renderDetail && detailLayer}
      </div>
    </div>
  );
}

/**
 * Centered two-column overlay shell (`960x760`) on desktop (`>= 48rem`) with scrolling content
 * title (`19px`, `pl-3.5`) and fixed top-right close button, and edge-to-edge full-screen
 * two-level drill-down stack on mobile (`< 48rem`).
 */
export function ModalShell({
  open,
  onOpenChange,
  title,
  ariaTitle,
  titleAction,
  sidebar,
  sidebarWidth = 224,
  showClose = true,
  closeLabel,
  scrollResetKey,
  finalFocus = returnFocusOnKeyboard,
  mobileLayout,
  mobileView,
  mobileIndexContent,
  mobileIndexTitle,
  onMobileBack,
  mobileBackLabel,
  className,
  contentClassName,
  children,
}: ModalShellProps) {
  const labels = useUiLabels();
  const narrow = useIsMobileViewport();
  const isMobile = mobileLayout ?? narrow;

  const resolvedCloseLabel = closeLabel ?? labels.close;
  const resolvedBackLabel = mobileBackLabel ?? labels.back;
  const hasVisibleTitle =
    title !== undefined && title !== null && title !== false && (typeof title !== 'string' || title.trim().length > 0);
  const resolvedAriaTitle =
    ariaTitle?.trim() || (typeof title === 'string' && title.trim().length > 0 ? title.trim() : labels.settings);

  const currentScrollKey = `${scrollResetKey ?? ''}:${open ? '1' : '0'}`;
  const [scrolledState, setScrolledState] = useState<{ readonly key: string; readonly active: boolean }>({
    key: currentScrollKey,
    active: false,
  });
  const currentIndexKey = open ? '1' : '0';
  const [indexScrolledState, setIndexScrolledState] = useState<{ readonly key: string; readonly active: boolean }>({
    key: currentIndexKey,
    active: false,
  });
  const indexScrolled = indexScrolledState.key === currentIndexKey && indexScrolledState.active;
  const [uncontrolledMobileView, setUncontrolledMobileView] = useState<ModalShellMobileView>('detail');

  const contentRef = useRef<HTMLDivElement>(null);
  const indexBodyRef = useRef<HTMLDivElement>(null);

  const resolvedIndexContent = mobileIndexContent ?? sidebar;
  const hasMobileIndex = isMobile && Boolean(resolvedIndexContent);
  const isControlledMobileView = mobileView !== undefined;
  const effectiveMobileView: ModalShellMobileView = hasMobileIndex ? (mobileView ?? uncontrolledMobileView) : 'detail';

  const scrolled = scrolledState.key === currentScrollKey && scrolledState.active;

  const scrollEffectKey = `${currentScrollKey}:${isMobile ? 'm' : 'd'}:${effectiveMobileView}`;

  useEffect(() => {
    if (open && scrollEffectKey && contentRef.current) {
      contentRef.current.scrollTop = 0;
    }
  }, [open, scrollEffectKey]);

  useEffect(() => {
    const node = indexBodyRef.current;
    if (!open || !node || !hasMobileIndex || isControlledMobileView || effectiveMobileView !== 'index') {
      return undefined;
    }
    const handleNavActivation = (event: MouseEvent) => {
      if (event.target instanceof Element && event.target.closest('button, a, [role="menuitem"], [role="tab"]')) {
        setUncontrolledMobileView('detail');
      }
    };
    node.addEventListener('click', handleNavActivation);
    return () => node.removeEventListener('click', handleNavActivation);
  }, [open, effectiveMobileView, hasMobileIndex, isControlledMobileView]);

  function handleMobileBack() {
    if (onMobileBack) {
      onMobileBack();
      return;
    }
    if (hasMobileIndex && !isControlledMobileView) {
      setUncontrolledMobileView('index');
      return;
    }
    onOpenChange(false);
  }

  if (isMobile) {
    const indexTitle = mobileIndexTitle ?? resolvedAriaTitle;
    const detailTitle = hasVisibleTitle ? title : resolvedAriaTitle;

    const detailLayer = (
      <>
        <MobileTopHeader
          title={detailTitle}
          activeDialogTitle={effectiveMobileView === 'detail'}
          scrolled={scrolled}
          leading={
            <button
              type="button"
              aria-label={resolvedBackLabel}
              onClick={handleMobileBack}
              className="inline-flex size-11 shrink-0 cursor-pointer items-center justify-center rounded-full text-ink outline-none transition-colors duration-100 select-none hover:bg-hover-soft focus-visible:bg-hover-soft"
            >
              <ChevronLeft size={24} strokeWidth={1.9} aria-hidden="true" />
            </button>
          }
          trailing={titleAction}
        />
        <div
          ref={contentRef}
          onScroll={(event) => {
            const next = event.currentTarget.scrollTop > 2;
            setScrolledState((prev) =>
              prev.key === currentScrollKey && prev.active === next ? prev : { key: currentScrollKey, active: next },
            );
          }}
          className={cn(
            'min-h-0 flex-1 overflow-y-auto overscroll-y-contain px-4 pt-3 pb-[calc(var(--safe-bottom)+24px)]',
            contentClassName,
          )}
        >
          <div className="mx-auto flex min-h-full w-full max-w-[580px] flex-1 flex-col">{children}</div>
        </div>
      </>
    );

    const indexLayer = (
      <>
        <MobileTopHeader
          title={indexTitle}
          activeDialogTitle={effectiveMobileView === 'index'}
          scrolled={indexScrolled}
          leading={
            <button
              type="button"
              aria-label={resolvedCloseLabel}
              onClick={() => onOpenChange(false)}
              className="inline-flex size-11 shrink-0 cursor-pointer items-center justify-center rounded-full text-ink outline-none transition-colors duration-100 select-none hover:bg-hover-soft focus-visible:bg-hover-soft"
            >
              <X size={22} strokeWidth={1.9} aria-hidden="true" />
            </button>
          }
        />
        <div
          ref={indexBodyRef}
          onScroll={(event) => {
            const next = event.currentTarget.scrollTop > 2;
            setIndexScrolledState((prev) =>
              prev.key === currentIndexKey && prev.active === next ? prev : { key: currentIndexKey, active: next },
            );
          }}
          className="min-h-0 flex-1 overflow-y-auto overscroll-y-contain px-4 pt-3 pb-[calc(var(--safe-bottom)+24px)]"
        >
          {resolvedIndexContent}
        </div>
      </>
    );

    return (
      <BaseDialog.Root
        open={open}
        onOpenChange={(nextOpen, eventDetails) => {
          if (
            !nextOpen &&
            eventDetails?.reason === 'escape-key' &&
            hasMobileIndex &&
            effectiveMobileView === 'detail'
          ) {
            eventDetails.cancel();
            handleMobileBack();
            return;
          }
          onOpenChange(nextOpen);
        }}
      >
        <BaseDialog.Portal>
          <BaseDialog.Backdrop className="ui-mobile-fade fixed inset-0 z-50 bg-scrim" />
          <BaseDialog.Viewport className={cn('fixed inset-0 z-50 overflow-hidden', !open && 'pointer-events-none')}>
            <BaseDialog.Popup
              finalFocus={finalFocus}
              data-mobile-layout="true"
              className={cn(
                'surface-neutral-scope ui-mobile-fade fixed inset-x-0 top-[var(--app-viewport-top,0px)] bottom-0 z-50 flex h-[var(--app-viewport-height,100dvh)] w-full flex-col overflow-hidden bg-page text-ink outline-none',
                !open && 'pointer-events-none',
                className,
              )}
            >
              {hasMobileIndex ? (
                <MobilePageStack view={effectiveMobileView} indexLayer={indexLayer} detailLayer={detailLayer} />
              ) : (
                detailLayer
              )}
            </BaseDialog.Popup>
          </BaseDialog.Viewport>
        </BaseDialog.Portal>
      </BaseDialog.Root>
    );
  }

  return (
    <BaseDialog.Root open={open} onOpenChange={onOpenChange}>
      <BaseDialog.Portal>
        <BaseDialog.Backdrop className="ui-dialog-backdrop fixed inset-0 z-50 bg-scrim" />
        <BaseDialog.Viewport
          onPointerDown={(event) => {
            if (open && event.button === 0 && event.target === event.currentTarget) {
              onOpenChange(false);
            }
          }}
          className="fixed inset-0 z-50 flex items-center justify-center overflow-hidden px-2 py-[calc(8px_+_var(--desktop-modal-inset-y,0px))] sm:px-4 sm:py-[calc(16px_+_var(--desktop-modal-inset-y,0px))]"
        >
          <BaseDialog.Popup
            finalFocus={finalFocus}
            data-mobile-layout="false"
            className={cn(
              'surface-neutral-scope ui-modal-popup relative flex h-[calc(100dvh_-_16px_-_2_*_var(--desktop-modal-inset-y,0px))] w-full flex-row overflow-hidden rounded-modal border border-menu-border bg-modal text-ink shadow-[var(--modal-shadow)] outline-none sm:h-[min(760px,calc(100dvh_-_48px_-_2_*_var(--desktop-modal-inset-y,0px)))] md:w-[min(960px,calc(100vw-32px))]',
              className,
            )}
          >
            {showClose && (
              <BaseDialog.Close
                render={
                  <IconButton label={resolvedCloseLabel} size="sm" className="absolute top-3 right-3 z-20">
                    <X size={16} strokeWidth={1.65} aria-hidden="true" />
                  </IconButton>
                }
              />
            )}

            {sidebar && (
              <nav
                aria-label={resolvedAriaTitle}
                style={{ width: sidebarWidth }}
                className="flex h-full min-h-0 shrink-0 flex-col overflow-hidden border-r border-line text-sidebar-ink"
              >
                {sidebar}
              </nav>
            )}

            <div className="relative flex min-h-0 min-w-0 flex-1 flex-col">
              <div
                aria-hidden="true"
                className={cn(
                  'pointer-events-none absolute inset-x-0 top-0 z-10 h-10 bg-gradient-to-b from-modal via-modal/85 to-transparent transition-opacity duration-150',
                  scrolled ? 'opacity-100' : 'opacity-0',
                )}
              />

              {!hasVisibleTitle && <BaseDialog.Title className="sr-only">{resolvedAriaTitle}</BaseDialog.Title>}

              <div
                ref={contentRef}
                data-slot="modal-shell-scroll"
                onScroll={(event) => {
                  const next = event.currentTarget.scrollTop > 2;
                  setScrolledState((prev) =>
                    prev.key === currentScrollKey && prev.active === next
                      ? prev
                      : { key: currentScrollKey, active: next },
                  );
                }}
                className={cn(
                  'min-h-0 min-w-0 flex-1 overflow-y-auto overscroll-y-contain px-4 pb-6 sm:px-6 md:pb-8',
                  hasVisibleTitle ? 'pt-5 sm:pt-9' : 'pt-5 sm:pt-6',
                  contentClassName,
                )}
              >
                <div
                  data-slot="modal-shell-content"
                  className="mx-auto flex min-h-full w-full max-w-[620px] flex-1 flex-col"
                >
                  {hasVisibleTitle && (
                    <div className="mb-5 flex h-8 shrink-0 items-center justify-between gap-3 pl-3.5">
                      <BaseDialog.Title className="min-w-0 flex-initial truncate text-[19px] font-semibold text-ink">
                        {title}
                      </BaseDialog.Title>
                      {titleAction && <div className="ml-auto flex shrink-0 items-center gap-2">{titleAction}</div>}
                    </div>
                  )}
                  {children}
                </div>
              </div>
            </div>
          </BaseDialog.Popup>
        </BaseDialog.Viewport>
      </BaseDialog.Portal>
    </BaseDialog.Root>
  );
}
