import { ConfirmDialog } from '@memohai/ui'
import { dependencyDisplayName, formatDependencyVersion, type DependencyItem } from '@/data'
import { useLocale, useMessages } from '@/infra/i18n'
import { useRetainedValue } from '@/shared'

export interface DependencyRollbackDialogProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly item: DependencyItem | null
  readonly loading?: boolean
  readonly onConfirm: () => void
}

export function DependencyRollbackDialog({
  open,
  onOpenChange,
  item,
  loading = false,
  onConfirm,
}: DependencyRollbackDialogProps) {
  const m = useMessages()
  const { locale } = useLocale()
  const displayItem = useRetainedValue(item, open)

  const name = displayItem ? dependencyDisplayName(displayItem, locale) : ''
  const from = formatDependencyVersion(displayItem?.installed_version)
  const to = formatDependencyVersion(displayItem?.previous_version)

  function handleOpenChange(nextOpen: boolean) {
    if (!nextOpen && loading) return
    onOpenChange(nextOpen)
  }

  return (
    <ConfirmDialog
      open={open}
      onOpenChange={handleOpenChange}
      title={m.bots_dependencies_rollback_title({ name })}
      description={m.bots_dependencies_rollback_description({ from, to })}
      cancelLabel={m.common_cancel()}
      confirmLabel={m.bots_dependencies_rollback_confirm({ to })}
      variant="primary"
      size="sm"
      cancelDisabled={loading}
      loading={loading}
      onConfirm={onConfirm}
    />
  )
}
