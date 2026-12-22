import { ChevronLeft } from 'lucide-react'
import { useState, type ReactNode } from 'react'
import { ConfirmDialog } from '../primitives/AlertDialog'
import { Button } from '../primitives/Button'
import { cn } from '../primitives/cn'
import { Skeleton } from '../primitives/Skeleton'
import { useUiLabels } from '../primitives/ui-labels'
import { useIsMobileViewport } from '../primitives/useIsMobileViewport'
import { useMobileTopBarOverride } from './MobileTopBar'
import { SettingsSection } from './SettingsSection'

export interface SettingsBackButtonProps {
  readonly label?: string
  readonly onClick: () => void
  readonly disabled?: boolean
  readonly className?: string
}

/**
 * Shared back affordance for in-page detail views (`DetailPane` and drill-down sub-views).
 */
export function SettingsBackButton({
  label,
  onClick,
  disabled = false,
  className,
}: SettingsBackButtonProps) {
  const labels = useUiLabels()
  return (
    <Button
      type="button"
      variant="ghost"
      size="sm"
      disabled={disabled}
      onClick={onClick}
      data-slot="settings-detail-back"
      className={cn('max-w-full gap-1 px-2 text-ink-2 hover:text-ink', className)}
    >
      <ChevronLeft size={16} strokeWidth={1.75} className="shrink-0" aria-hidden="true" />
      <span className="min-w-0 truncate">{label ?? labels.back}</span>
    </Button>
  )
}

export interface DetailPaneProps {
  readonly backLabel?: string
  readonly onBack: () => void
  /** Delegate dirty-state confirmation to the surrounding route when it also guards browser Back. */
  readonly onBeforeBack?: (proceed: () => void) => void
  /** Optional title rendered alongside or beneath the back navigation bar. */
  readonly title?: ReactNode
  /** Optional right-aligned actions on the top bar. */
  readonly actions?: ReactNode
  /** When `true`, clicking Back opens a confirmation dialog before leaving. */
  readonly dirty?: boolean
  readonly unsavedTitle?: string
  readonly unsavedDescription?: string
  readonly unsavedConfirmLabel?: string
  readonly unsavedCancelLabel?: string
  /** Optional hook invoked right before `onBack` when the user confirms discarding changes. */
  readonly onDiscard?: () => void
  /** Renders a mirrored card/form skeleton while detail data is resolving. */
  readonly loading?: boolean
  /** Custom skeleton override when `loading` is true. */
  readonly skeleton?: ReactNode
  readonly className?: string
  readonly headerClassName?: string
  readonly contentClassName?: string
  readonly children: ReactNode
}

function DefaultDetailSkeleton() {
  return (
    <div data-slot="detail-pane-skeleton" className="space-y-5">
      <SettingsSection>
        <div className="flex items-center gap-3 px-3.5 py-3">
          <Skeleton className="size-9 shrink-0 rounded-full" />
          <div className="min-w-0 flex-1 space-y-1.5">
            <Skeleton className="h-4 w-36 max-w-full rounded-md" />
            <Skeleton className="h-3 w-24 max-w-full rounded-md" />
          </div>
          <div className="ml-auto flex shrink-0 items-center gap-2">
            <Skeleton className="size-7 shrink-0 rounded-full" />
            <Skeleton className="h-5 w-8 shrink-0 rounded-full" />
          </div>
        </div>
      </SettingsSection>

      <SettingsSection>
        {[0, 1, 2, 3].map((row) => (
          <div
            key={row}
            className="flex items-center justify-between gap-4 border-t border-line px-3.5 py-3 first:border-t-0"
          >
            <Skeleton className="h-4 w-24 shrink-0 rounded-md" />
            <Skeleton className="h-9 w-64 max-w-[55%] rounded-xl" />
          </div>
        ))}
      </SettingsSection>
    </div>
  )
}

/**
 * In-place drill-down detail view with top `← Back` rail, optional title/actions slot,
 * unsaved-changes leave guard, and mirrored skeleton loading state.
 */
export function DetailPane({
  backLabel,
  onBack,
  onBeforeBack,
  title,
  actions,
  dirty = false,
  unsavedTitle,
  unsavedDescription,
  unsavedConfirmLabel,
  unsavedCancelLabel,
  onDiscard,
  loading = false,
  skeleton,
  className,
  headerClassName,
  contentClassName,
  children,
}: DetailPaneProps) {
  const labels = useUiLabels()
  const isMobile = useIsMobileViewport()
  const [confirmOpen, setConfirmOpen] = useState(false)

  function handleBackClick() {
    if (dirty) {
      if (onBeforeBack) onBeforeBack(handleConfirmDiscard)
      else setConfirmOpen(true)
      return
    }
    onBack()
  }

  function handleConfirmDiscard() {
    setConfirmOpen(false)
    onDiscard?.()
    onBack()
  }

  const hijackedMobileTopBar = useMobileTopBarOverride(
    {
      title,
      backLabel,
      actions,
      onBack: handleBackClick,
    },
    isMobile,
  )

  return (
    <div data-slot="detail-pane" className={cn('ui-fade-in flex flex-col gap-4', className)}>
      {!hijackedMobileTopBar && (
        <div className={cn('flex items-center justify-between gap-3', headerClassName)}>
          <div className="flex min-w-0 flex-1 items-center gap-2">
            <SettingsBackButton label={backLabel} onClick={handleBackClick} />
            {title && (
              <h2 className="min-w-0 truncate text-[14.5px] font-medium text-ink">{title}</h2>
            )}
          </div>
          {actions && <div className="flex shrink-0 items-center gap-2">{actions}</div>}
        </div>
      )}

      <div className={cn('min-w-0', contentClassName)}>
        {loading ? (skeleton ?? <DefaultDetailSkeleton />) : children}
      </div>

      <ConfirmDialog
        open={confirmOpen}
        onOpenChange={setConfirmOpen}
        title={unsavedTitle ?? labels.unsavedTitle}
        description={unsavedDescription ?? labels.unsavedDescription}
        cancelLabel={unsavedCancelLabel ?? labels.unsavedCancel}
        confirmLabel={unsavedConfirmLabel ?? labels.unsavedConfirm}
        onConfirm={handleConfirmDiscard}
      />
    </div>
  )
}

/** Semantic alias for Bot Settings drawer list ↔ detail drill-downs. */
export const DetailSubView = DetailPane
export type DetailSubViewProps = DetailPaneProps
