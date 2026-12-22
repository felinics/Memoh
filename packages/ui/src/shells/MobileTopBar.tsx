import { ChevronLeft } from 'lucide-react'
import {
  createContext,
  useContext,
  useId,
  useLayoutEffect,
  useRef,
  useState,
  useSyncExternalStore,
  type ButtonHTMLAttributes,
  type ReactNode,
} from 'react'
import { cn } from '../primitives/cn'
import { useUiLabels } from '../primitives/ui-labels'
import { touchFeedback } from '../primitives/touch-feedback'

export interface MobileTopBarOverride {
  readonly title?: ReactNode
  readonly backLabel?: string
  readonly onBack?: () => void
  readonly actions?: ReactNode
}

interface MobileTopBarOverrideEntry {
  readonly id: string
  readonly override: MobileTopBarOverride
}

export interface MobileTopBarOverrideStore {
  readonly set: (id: string, override: MobileTopBarOverride) => void
  readonly clear: (id: string) => void
  readonly subscribe: (listener: () => void) => () => void
  readonly getSnapshot: () => MobileTopBarOverride | null
}

function isSameOverride(a: MobileTopBarOverride, b: MobileTopBarOverride): boolean {
  return (
    Object.is(a.title, b.title)
    && Object.is(a.backLabel, b.backLabel)
    && Object.is(a.onBack, b.onBack)
    && Object.is(a.actions, b.actions)
  )
}

export function createMobileTopBarOverrideStore(): MobileTopBarOverrideStore {
  const entries: MobileTopBarOverrideEntry[] = []
  const listeners = new Set<() => void>()
  let snapshot: MobileTopBarOverride | null = null

  function emit() {
    const next = entries.length > 0 ? entries[entries.length - 1].override : null
    if (next === snapshot) return
    snapshot = next
    for (const listener of listeners) {
      listener()
    }
  }

  return {
    set(id, override) {
      const idx = entries.findIndex((entry) => entry.id === id)
      if (idx !== -1) {
        if (isSameOverride(entries[idx].override, override)) return
        entries[idx] = { id, override }
      } else {
        entries.push({ id, override })
      }
      emit()
    },
    clear(id) {
      const idx = entries.findIndex((entry) => entry.id === id)
      if (idx === -1) return
      entries.splice(idx, 1)
      emit()
    },
    subscribe(listener) {
      listeners.add(listener)
      return () => {
        listeners.delete(listener)
      }
    },
    getSnapshot() {
      return snapshot
    },
  }
}

export const MobileTopBarOverrideContext = createContext<MobileTopBarOverrideStore | null>(null)

export function MobileTopBarOverrideProvider({
  store,
  children,
}: {
  readonly store?: MobileTopBarOverrideStore
  readonly children: ReactNode
}) {
  const [internalStore] = useState(() => store ?? createMobileTopBarOverrideStore())
  const effectiveStore = store ?? internalStore
  return (
    <MobileTopBarOverrideContext.Provider value={effectiveStore}>
      {children}
    </MobileTopBarOverrideContext.Provider>
  )
}

export function useMobileTopBarOverrideHost(): MobileTopBarOverrideStore | null {
  return useContext(MobileTopBarOverrideContext)
}

export function useMobileTopBarOverrideSnapshot(
  store: MobileTopBarOverrideStore | null,
): MobileTopBarOverride | null {
  return useSyncExternalStore(
    (onStoreChange) => (store ? store.subscribe(onStoreChange) : () => {}),
    () => (store ? store.getSnapshot() : null),
    () => null,
  )
}

/**
 * Registers a drill-down view's title, back callback, and trailing actions into the enclosing
 * mobile shell's single sticky `MobileTopBar`. Returns `true` when hosted inside a mobile override
 * provider so the caller can suppress its desktop inline back rail.
 */
export function useMobileTopBarOverride(
  override: MobileTopBarOverride | null,
  enabled = true,
): boolean {
  const store = useContext(MobileTopBarOverrideContext)
  const id = useId()
  const onBackRef = useRef<(() => void) | undefined>(override?.onBack)
  const stableOnBackRef = useRef<(() => void) | null>(null)

  useLayoutEffect(() => {
    onBackRef.current = override?.onBack
  })

  const hasOverride = override !== null
  const hasBack = Boolean(override?.onBack)
  const title = override?.title
  const backLabel = override?.backLabel
  const actions = override?.actions

  useLayoutEffect(() => {
    if (!stableOnBackRef.current) {
      stableOnBackRef.current = () => onBackRef.current?.()
    }
    if (!store || !enabled || !hasOverride) {
      store?.clear(id)
      return
    }
    store.set(id, {
      title,
      backLabel,
      actions,
      onBack: hasBack ? stableOnBackRef.current : undefined,
    })
  }, [actions, backLabel, enabled, hasBack, hasOverride, id, store, title])

  useLayoutEffect(() => {
    if (!store) return
    return () => {
      store.clear(id)
    }
  }, [id, store])

  return Boolean(store && enabled)
}

/**
 * Allows mobile overlay shells (e.g. `CompactShell` full-screen workspace push sheet) to provide
 * a dismissal callback to nested panes without threading host-specific props through shared hosts.
 */
export const MobileSheetDismissContext = createContext<(() => void) | null>(null)

export function useMobileSheetDismiss(): (() => void) | null {
  return useContext(MobileSheetDismissContext)
}

export interface MobileTopBarButtonProps
  extends Omit<ButtonHTMLAttributes<HTMLButtonElement>, 'aria-label'> {
  readonly label: string
  readonly children: ReactNode
}

/**
 * 44×44px touch-sized action button for `MobileTopBar` leading and trailing slots.
 */
export function MobileTopBarButton({
  label,
  className,
  children,
  type = 'button',
  ...rest
}: MobileTopBarButtonProps) {
  return (
    <button
      {...touchFeedback}
      type={type}
      aria-label={label}
      className={cn(
        'inline-flex size-11 shrink-0 items-center justify-center rounded-full text-ink outline-none transition-colors duration-100 select-none [-webkit-app-region:no-drag] pointer-fine:active:bg-hover-soft focus-visible:bg-hover-soft disabled:pointer-events-none disabled:opacity-40',
        className,
      )}
      {...rest}
    >
      {children}
    </button>
  )
}

export interface MobileTopBarProps {
  readonly titleAlign?: 'start' | 'center'
  readonly title?: ReactNode
  /** Render the leading back chevron button when provided. */
  readonly onBack?: () => void
  readonly backLabel?: string
  readonly leading?: ReactNode
  readonly trailing?: ReactNode
  /** Draws the subtle bottom hairline only while scrolled past the top edge. */
  readonly scrolled?: boolean
  /** Background surface matching the enclosing full-screen view. Defaults to `'modal'`. */
  readonly surface?: 'modal' | 'page'
  /** Optional custom title element (e.g. `BaseDialog.Title`) for dialog semantics. */
  readonly renderTitle?: (className: string) => ReactNode
  readonly className?: string
}

/**
 * Sticky 52px + `--safe-top` mobile navigation bar with 44×44px edge buttons,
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
  const labels = useUiLabels()
  const effectiveBackLabel = backLabel ?? labels.back

  const leadingNode =
    leading !== undefined
      ? leading
      : onBack ? (
          <MobileTopBarButton label={effectiveBackLabel} onClick={onBack}>
            <ChevronLeft size={24} strokeWidth={1.9} aria-hidden="true" />
          </MobileTopBarButton>
        ) : null

  const titleClass = 'min-w-0 truncate text-[16px] leading-snug font-semibold tracking-[-0.015em] text-ink'

  return (
    <header
      className={cn(
        'sticky top-0 z-20 shrink-0 border-b pt-[var(--safe-top)] transition-[border-color] duration-150 select-none',
        surface === 'page' ? 'bg-page' : 'bg-modal',
        scrolled ? 'border-line' : 'border-transparent',
        className,
      )}
    >
      <div className={cn(
        'grid h-[var(--phone-bar-height,52px)] items-center gap-1 pr-1.5 pl-[calc(6px+var(--desktop-traffic-light-inset,0px))] [-webkit-app-region:drag]',
        titleAlign === 'start'
          ? 'grid-cols-[auto_minmax(0,1fr)_auto]'
          : 'grid-cols-[minmax(max-content,1fr)_minmax(0,auto)_minmax(max-content,1fr)]',
      )}>
        <div className="flex min-w-11 items-center justify-start gap-0.5 [-webkit-app-region:no-drag]">
          {leadingNode}
        </div>

        <div className={cn('flex min-w-0 items-center px-1', titleAlign === 'center' && 'justify-center text-center')}>
          {renderTitle ? (
            renderTitle(titleClass)
          ) : title ? (
            <h1 className={titleClass}>{title}</h1>
          ) : null}
        </div>

        <div className="flex min-w-11 items-center justify-end gap-0.5 [-webkit-app-region:no-drag]">
          {trailing}
        </div>
      </div>
    </header>
  )
}
