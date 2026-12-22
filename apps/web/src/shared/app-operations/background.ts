import { toast } from 'sonner'
import type { AppOperation } from '@/data'
import type { Messages } from '@/infra/i18n'

export function notifyAppBackgroundOutcome(
  operation: AppOperation,
  m: Messages,
  installedMessage?: string,
): void {
  const args = { name: operation.name }
  if (operation.status === 'unknown') {
    toast.warning(m.apps_progress_unknownTitle())
  } else if (operation.status === 'error') {
    toast.error(operation.requiresReview ? operation.error : m.apps_background_failed(args))
  } else if (operation.status === 'done') {
    if (operation.result === 'partial') {
      toast.warning(operation.action === 'update' ? m.apps_background_updatePartial(args) : m.apps_background_partial(args))
    } else if (operation.action === 'remove') {
      toast.success(m.apps_background_removed(args))
    } else if (operation.action === 'update') {
      toast.success(m.apps_background_updated(args))
    } else {
      toast.success(installedMessage ?? m.apps_background_installed(args))
    }
  }
}
