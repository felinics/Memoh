import { getMessages } from '@/infra/i18n'
import { apiErrorCorrelation } from '../transport/errors'
import { resolveAppLastError } from './app-errors'
import { appInProgress, type AppItem } from './helpers'
import type { AppOperation } from './app-operations.store'

export function retainErrorDetails(operation: AppOperation, error: unknown) {
  const details = apiErrorCorrelation(error)
  if (details.requestId || details.traceId) operation.errorDetails = details
}

export function completeAppOperation(operation: AppOperation, result: string): boolean {
  if (!result) return false
  if (result === 'failed') {
    operation.status = 'error'
    operation.error ||= getMessages().apps_progress_failedTitle()
    operation.result = 'failed'
    return true
  }
  const hasFailed = operation.steps.some(step => step.status === 'failed')
  operation.status = 'done'
  operation.result = hasFailed ? 'partial' : result
  if (operation.result !== 'partial') operation.errorDetails = undefined
  operation.steps = operation.steps.filter(step => step.status !== 'running')
  return true
}

export function recoverAppOperation(current: AppOperation, items: AppItem[] | undefined): AppOperation | undefined {
  if (!Array.isArray(items)) return
  const item = items.find(entry => entry.registry_id === current.registryId && entry.app_id === current.appId)
  const operation: AppOperation = { ...current, steps: current.steps.map(step => ({ ...step })) }
  if (current.action === 'remove') {
    if (!item || (item.status === 'discovered' && !item.installation_id)) {
      return completeAppOperation(operation, 'removed') ? operation : undefined
    }
    if (item.status !== 'failed') return
  }
  if (!item || appInProgress(item)) return
  if (item.status === 'failed') {
    operation.error = resolveAppLastError(item)
    retainErrorDetails(operation, item)
  } else if (current.action !== 'remove') {
    for (const ref of item.connectors ?? []) {
      if (!ref?.type || (ref.status !== 'linked' && ref.status !== 'needs_auth')) continue
      const step = operation.steps.find(entry => entry.kind === 'connector' && entry.id === ref.type)
      if (!step) operation.steps.push({ kind: 'connector', id: ref.type, status: ref.status, version: '', message: '' })
      else if (step.status === 'running') step.status = ref.status
    }
  }
  operation.version = item.version || current.version
  operation.installationId = item.installation_id || current.installationId
  return completeAppOperation(operation, item.status ?? '') ? operation : undefined
}
