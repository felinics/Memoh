import { toast } from 'sonner'
import {
  CatalogRefreshStatus,
  type CatalogRefreshResult,
} from '@/data'
import { getMessages } from '@/infra/i18n'

export function appliedCatalogRefresh(result: CatalogRefreshResult) {
  if (result.status === CatalogRefreshStatus.APPLIED) return result
  const m = getMessages()
  toast.warning(result.status === CatalogRefreshStatus.TAKEOVER_REQUIRED
    ? m.models_catalogTakeoverRequired()
    : m.models_catalogNotApplied())
  return undefined
}
