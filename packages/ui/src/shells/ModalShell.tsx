import { Dialog as BaseDialog } from '@base-ui/react/dialog'
import { X } from 'lucide-react'
import {
  createContext,
  useContext,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
  type ReactNode,
} from 'react'
import { createPortal } from 'react-dom'
import { useUiPageTarget } from '../targets/useUiTarget'
import { cn } from '../primitives/cn'
import { returnFocusOnKeyboard } from '../primitives/focus'
import { IconButton } from '../primitives/IconButton'
import { ScrollArea } from '../primitives/ScrollArea'
import { useUiLabels } from '../primitives/ui-labels'
import { useIsMobileViewport } from '../primitives/useIsMobileViewport'
import {
  MobileTopBar,
  MobileTopBarButton,
  MobileTopBarOverrideProvider,
  createMobileTopBarOverrideStore,
  useMobileTopBarOverrideSnapshot,
  type MobileTopBarOverrideStore,
} from './MobileTopBar'

const TRANSIENT_ABOVE_MODAL_SELECTOR = [
  '[data-mobile-back-dismissible="true"][data-open]',
  '[role="alertdialog"][data-open]',
  '[role="dialog"][data-open]:not([data-mobile-back-managed="true"])',
  '[role="menu"][data-open]',
  '[role="listbox"][data-open]',
  '.ui-popup[data-open]',
].join(', ')

function hasOpenOverlayAboveModal(modalEl: HTMLElement | null): boolean {
  if (typeof document === 'undefined') return false
  const overlays = document.querySelectorAll<HTMLElement>(TRANSIENT_ABOVE_MODAL_SELECTOR)
  for (const el of overlays) {
    if (
      el === modalEl
      || el.hasAttribute('data-ending-style')
      || el.hasAttribute('data-closed')
      || el.hasAttribute('data-exiting')
      || el.hasAttribute('inert')
    ) {
      continue
    }
    return true
  }
  return false
}

const ModalShellTitleActionContext = createContext<HTMLDivElement | null>(null)

/**
 * Portals a right-aligned header action into the active ModalShell title row so pages
 * (e.g. Computers) align their primary CTA cleanly opposite the page heading.
 */
export function ModalShellTitleAction({ children }: { readonly children: ReactNode }) {
  const slot = useContext(ModalShellTitleActionContext)
  if (!slot) return null
  return createPortal(children, slot)
}

export interface ModalShellProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly title?: ReactNode
  /** Accessible dialog title fallback when `title` is visually omitted. */
  readonly ariaTitle?: string
  /** Optional left navigation sidebar for the two-column settings overlay. */
  readonly sidebar?: ReactNode
  readonly sidebarWidth?: number
  readonly showClose?: boolean
  readonly closeLabel?: string
  readonly keyboardScope?: string
  /** Resets the right pane scroll position when changed (e.g. switching settings sections). */
  readonly pageTarget?: string
  readonly scrollResetKey?: string
  readonly finalFocus?: BaseDialog.Popup.Props['finalFocus']
  /** Keep page navigation in a native host even when landscape exceeds the web breakpoint. */
  readonly mobileLayout?: boolean
  /** Mobile (< 48rem) page stack navigation view: Level 1 `'index'` or Level 2/3 `'detail'`. */
  readonly mobileView?: 'index' | 'detail'
  /** Mobile (< 48rem) Level 1 index list rendered edge-to-edge when `mobileView === 'index'`. */
  readonly mobileIndexContent?: ReactNode
  /** Mobile (< 48rem) Level 1 top bar title. */
  readonly mobileIndexTitle?: ReactNode
  /** Keep the parent page and its own scroll position while a nested page is open. */
  readonly mobileSubpage?: { readonly open: boolean; readonly title: ReactNode; readonly content: ReactNode }
  /** Mobile (< 48rem) Level 2 back handler (pops back to Level 1 index or closes). */
  readonly onMobileBack?: () => void
  /** Mobile (< 48rem) accessible back button label. */
  readonly mobileBackLabel?: string
  /** Optional shared MobileTopBar override store for coordinating hardware back with `DetailPane`. */
  readonly mobileTopBarStore?: MobileTopBarOverrideStore
  readonly className?: string
  readonly contentClassName?: string
  readonly children: ReactNode
}

interface MobilePageStackProps {
  readonly view: 'index' | 'detail'
  readonly indexLayer: ReactNode
  readonly detailLayer: ReactNode
}

function MobilePageStack({ view, indexLayer, detailLayer }: MobilePageStackProps) {
  // Keep the index and its scroll position. Release the detail after its
  // actual fade, including interrupted transitions and reduced motion.
  const detailRef = useRef<HTMLDivElement>(null)
  const [present, setPresent] = useState(view === 'detail')
  if (view === 'detail' && !present) setPresent(true)
  useLayoutEffect(() => {
    if (view !== 'index' || !present) return
    const animations = detailRef.current?.getAnimations?.() ?? []
    let cancelled = false
    void Promise.allSettled(animations.map((animation) => animation.finished)).then(() => {
      if (!cancelled) setPresent(false)
    })
    return () => { cancelled = true }
  }, [present, view])

  const layer = 'absolute inset-0 flex flex-col bg-page ui-mobile-fade aria-hidden:opacity-0'
  return (
    <div className="relative min-h-0 flex-1 min-w-0 overflow-clip">
      <div aria-hidden={view !== 'index'} inert={view !== 'index'} className={layer}>
        {indexLayer}
      </div>
      <div ref={detailRef} aria-hidden={view !== 'detail'} inert={view !== 'detail'} className={layer}>
        {present && detailLayer}
      </div>
    </div>
  )
}

/**
 * Centered two-column overlay shell for `#settings` on desktop (`>= 48rem`),
 * and edge-to-edge full-screen page stack with `MobileTopBar` on phone viewports (`< 48rem`).
 */
export function ModalShell({
  open,
  onOpenChange,
  title,
  ariaTitle,
  sidebar,
  sidebarWidth = 224,
  showClose = true,
  closeLabel,
  keyboardScope,
  pageTarget,
  scrollResetKey,
  finalFocus = returnFocusOnKeyboard,
  mobileLayout,
  mobileView,
  mobileIndexContent,
  mobileIndexTitle,
  mobileSubpage,
  onMobileBack,
  mobileBackLabel,
  mobileTopBarStore,
  className,
  contentClassName,
  children,
}: ModalShellProps) {
  const labels = useUiLabels()
  const narrow = useIsMobileViewport()
  const isMobile = mobileLayout ?? narrow
  const effectiveCloseLabel = closeLabel ?? labels.close
  const resolvedTitle = typeof title === 'string' && title.trim() ? title.trim() : undefined
  const resolvedAriaTitle = ariaTitle?.trim() || resolvedTitle
  const [titleActionSlot, setTitleActionSlot] = useState<HTMLDivElement | null>(null)
  const [internalTopBarStore] = useState(() => mobileTopBarStore ?? createMobileTopBarOverrideStore())
  const effectiveTopBarStore = mobileTopBarStore ?? internalTopBarStore
  const topBarOverride = useMobileTopBarOverrideSnapshot(isMobile ? effectiveTopBarStore : null)

  const pageProps = useUiPageTarget(open ? pageTarget : undefined)
  const [mobilePopupEl, setMobilePopupEl] = useState<HTMLDivElement | null>(null)

  const currentScrollKey = `${scrollResetKey ?? ''}:${open ? '1' : '0'}`
  const [scrolledState, setScrolledState] = useState<{
    readonly key: string
    readonly active: boolean
  }>({ key: currentScrollKey, active: false })
  const scrolled = scrolledState.key === currentScrollKey && scrolledState.active
  const contentViewportRef = useRef<HTMLDivElement>(null)

  const hasMobileIndex = isMobile && Boolean(mobileIndexContent)
  const effectiveMobileView: 'index' | 'detail' = hasMobileIndex
    ? (mobileView ?? 'detail')
    : 'detail'

  useEffect(() => {
    if (open && contentViewportRef.current) contentViewportRef.current.scrollTop = 0
  }, [open, scrollResetKey])

  if (isMobile) {
    // Each header follows its own mounted viewport, including when a page is reopened.
    const mobileBarClass = '[&:has(+[data-overflow-y-start])]:border-line'
    const detailBarTitle = topBarOverride?.title ?? title ?? resolvedAriaTitle ?? ''
    const detailBackAction = onMobileBack ?? topBarOverride?.onBack ?? (() => onOpenChange(false))
    const detailBackLabel =
      topBarOverride?.backLabel ?? mobileBackLabel ?? labels.back
    const indexTitle = mobileIndexTitle ?? resolvedAriaTitle ?? ''

    function renderMobilePage(pageTitle: ReactNode, pageContent: ReactNode, subpage = false) {
      const active = Boolean(mobileSubpage?.open) === subpage
      return (
        <>
          <MobileTopBar
            surface="page"
            titleAlign="start"
            className={mobileBarClass}
            onBack={detailBackAction}
            backLabel={detailBackLabel}
            title={pageTitle}
            renderTitle={
              effectiveMobileView === 'detail' && active
                ? (titleClass) => (
                    <BaseDialog.Title className={titleClass}>{pageTitle}</BaseDialog.Title>
                  )
                : undefined
            }
            trailing={
              subpage ? null : topBarOverride ? (
                topBarOverride.actions
              ) : (
                <div
                  ref={setTitleActionSlot}
                  className="flex shrink-0 items-center gap-1 empty:hidden"
                />
              )
            }
          />
          <ScrollArea
            overscroll="y"
            viewportRef={subpage ? undefined : contentViewportRef}
            overflowEdgeThreshold={2}
            className="min-h-0 flex-1"
            viewportClassName={cn(
              'px-4 pt-3 pb-[calc(var(--safe-bottom)+24px)]',
              contentClassName,
            )}
            contentClassName="flex min-h-full flex-col"
            targetScrollContainer
          >
            <div {...(!subpage && effectiveMobileView === 'detail' ? pageProps : {})} className="mx-auto flex min-h-full w-full max-w-[580px] flex-1 flex-col">
              {pageContent}
            </div>
          </ScrollArea>
        </>
      )
    }

    const parentPage = renderMobilePage(detailBarTitle, children)
    const detailBody = (
      <ModalShellTitleActionContext.Provider value={titleActionSlot}>
        <MobileTopBarOverrideProvider store={effectiveTopBarStore}>
          {mobileSubpage ? (
            <MobilePageStack
              view={mobileSubpage.open ? 'detail' : 'index'}
              indexLayer={parentPage}
              detailLayer={renderMobilePage(mobileSubpage.title, mobileSubpage.content, true)}
            />
          ) : parentPage}
        </MobileTopBarOverrideProvider>
      </ModalShellTitleActionContext.Provider>
    )

    return (
      <BaseDialog.Root
        open={open}
        onOpenChange={(nextOpen, eventDetails) => {
          if (
            !nextOpen
            && eventDetails?.reason === 'escape-key'
            && typeof document !== 'undefined'
            && (
              document.documentElement.dataset.mobileBackTransientDismiss === 'true'
              || hasOpenOverlayAboveModal(mobilePopupEl)
            )
          ) {
            eventDetails.cancel()
            return
          }
          if (!nextOpen && open) {
            onOpenChange(false)
          } else if (nextOpen && !open) {
            onOpenChange(true)
          }
        }}
      >
        <BaseDialog.Portal>
          <BaseDialog.Backdrop className="fixed inset-0 z-50 bg-scrim ui-mobile-fade" />
          <BaseDialog.Viewport
            className={cn(
              'fixed inset-0 z-50 min-h-0 min-w-0 overflow-clip',
              !open && 'pointer-events-none',
            )}
          >
            <BaseDialog.Popup
              ref={setMobilePopupEl}
              initialFocus={false}
              finalFocus={finalFocus}
              role={open ? 'dialog' : undefined}
              aria-modal={open ? true : undefined}
              aria-hidden={!open ? true : undefined}
              data-keyboard-scope={keyboardScope}
              data-mobile-back-managed="true"
              data-exiting={!open ? 'true' : undefined}
              inert={!open ? true : undefined}
              onKeyDown={(event) => {
                if (!open || event.key !== 'Escape' || event.defaultPrevented) return
                if (!event.currentTarget.contains(event.target as Node)
                  || document.documentElement.dataset.mobileBackTransientDismiss === 'true'
                  || hasOpenOverlayAboveModal(mobilePopupEl)) return
                event.preventDefault()
                event.stopPropagation()
                if (effectiveMobileView === 'detail') detailBackAction()
                else onOpenChange(false)
              }}
              className={cn(
                'surface-neutral-scope fixed inset-x-0 bottom-0 top-[var(--app-viewport-top,0px)] z-50 flex h-[var(--app-viewport-height,100dvh)] w-full flex-col min-h-0 min-w-0 overflow-clip bg-page text-ink outline-none',
                'ui-mobile-fade',
                !open && 'pointer-events-none',
                className,
              )}
            >
              {hasMobileIndex ? (
                <MobilePageStack
                  view={effectiveMobileView}
                  indexLayer={
                    <>
                      <MobileTopBar
                        surface="page"
                        className={mobileBarClass}
                        titleAlign="start"
                        leading={
                          <MobileTopBarButton label={effectiveCloseLabel} onClick={() => onOpenChange(false)}>
                            <X size={22} strokeWidth={1.9} aria-hidden="true" />
                          </MobileTopBarButton>
                        }
                        title={indexTitle}
                        renderTitle={
                          effectiveMobileView === 'index'
                            ? (titleClass) => (
                                <BaseDialog.Title className={titleClass}>{indexTitle}</BaseDialog.Title>
                              )
                            : undefined
                        }
                      />
                      <ScrollArea
                        overscroll="y"
                        overflowEdgeThreshold={2}
                        className="min-h-0 flex-1"
                        viewportClassName="px-4 pt-3 pb-[calc(var(--safe-bottom)+24px)]"
                      >
                        {mobileIndexContent}
                      </ScrollArea>
                    </>
                  }
                  detailLayer={detailBody}
                />
              ) : (
                detailBody
              )}
            </BaseDialog.Popup>
          </BaseDialog.Viewport>
        </BaseDialog.Portal>
      </BaseDialog.Root>
    )
  }

  return (
    <BaseDialog.Root open={open} onOpenChange={(nextOpen) => onOpenChange(nextOpen)}>
      <BaseDialog.Portal>
        <BaseDialog.Backdrop className="ui-dialog-backdrop fixed inset-0 z-50 bg-scrim" />
        <BaseDialog.Viewport
          onPointerDown={(event) => {
            // Immediate scrim dismissal on pointerdown so fast open/close mid-flight is never dropped
            if (open && event.button === 0 && event.target === event.currentTarget) {
              onOpenChange(false)
            }
          }}
          className="ui-modal-viewport fixed inset-0 z-50 flex items-start justify-center min-h-0 min-w-0 overflow-clip px-2 sm:px-4"
        >
          <BaseDialog.Popup
            finalFocus={finalFocus}
            data-keyboard-scope={keyboardScope}
            className={cn(
              'surface-neutral-scope ui-modal-popup relative flex h-[calc(100dvh_-_16px_-_2_*_var(--desktop-modal-inset-y,0px))] w-full flex-row min-h-0 min-w-0 overflow-clip rounded-modal border border-menu-border bg-modal text-ink shadow-[var(--modal-shadow)] outline-none sm:h-[min(760px,calc(100dvh_-_48px_-_2_*_var(--desktop-modal-inset-y,0px)))] md:w-[min(960px,calc(100vw-32px))]',
              className,
            )}
          >
            {showClose && (
              <BaseDialog.Close
                render={
                  <IconButton
                    label={effectiveCloseLabel}
                    size="sm"
                    tip={false}
                    className="absolute top-3 right-3 z-20"
                  >
                    <X size={16} strokeWidth={1.65} aria-hidden="true" />
                  </IconButton>
                }
              />
            )}

            {sidebar && (
              <nav
                aria-label={resolvedAriaTitle}
                style={{ width: sidebarWidth }}
                className="flex h-full min-h-0 shrink-0 flex-col min-w-0 overflow-clip border-r border-line text-sidebar-ink"
              >
                {sidebar}
              </nav>
            )}

            <ModalShellTitleActionContext.Provider value={titleActionSlot}>
              <div className="relative flex min-h-0 min-w-0 flex-1 flex-col">
                <div
                  aria-hidden="true"
                  className={cn(
                    'pointer-events-none absolute inset-x-0 top-0 z-10 h-10 bg-gradient-to-b from-modal via-modal/85 to-transparent transition-opacity duration-150',
                    scrolled ? 'opacity-100' : 'opacity-0',
                  )}
                />

                {!title && resolvedAriaTitle && (
                  <BaseDialog.Title className="sr-only">{resolvedAriaTitle}</BaseDialog.Title>
                )}

                <ScrollArea
                  overscroll="y"
                  viewportRef={contentViewportRef}
                  onScroll={(event) => {
                    const next = event.currentTarget.scrollTop > 2
                    setScrolledState((prev) =>
                      prev.key === currentScrollKey && prev.active === next
                        ? prev
                        : { key: currentScrollKey, active: next },
                    )
                  }}
                  className="min-h-0 flex-1"
                  viewportClassName={cn(
                    'px-4 pb-6 sm:px-6 md:pb-8',
                    title ? 'pt-5 sm:pt-9' : 'pt-5 sm:pt-6',
                    contentClassName,
                  )}
                  contentClassName="flex min-h-full flex-col"
                  targetScrollContainer
                >
                  <div {...pageProps} className="mx-auto flex min-h-full w-full max-w-[620px] flex-1 flex-col">
                    {title && (
                      <div className="mb-5 flex h-8 shrink-0 items-center justify-between gap-3 pl-3.5">
                        <BaseDialog.Title className="min-w-0 flex-initial truncate text-[19px] font-semibold text-ink">
                          {title}
                        </BaseDialog.Title>
                        <div
                          ref={setTitleActionSlot}
                          className="ml-auto flex shrink-0 items-center gap-2 empty:hidden"
                        />
                      </div>
                    )}
                    {children}
                  </div>
                </ScrollArea>
              </div>
            </ModalShellTitleActionContext.Provider>
          </BaseDialog.Popup>
        </BaseDialog.Viewport>
      </BaseDialog.Portal>
    </BaseDialog.Root>
  )
}
