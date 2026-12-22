import {
  Button,
  CalloutBanner,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  LogStreamPanel,
  type LogStreamLine,
} from '@memohai/ui'
import { useEffect, useId } from 'react'
import { dependencyDisplayName, hasApiErrorCorrelation } from '@/data'
import { useLocale, useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import { DependencyKvList, type DependencyKvRow } from './DependencyKvList'
import { useDependencyOperationsStore } from './dependency-operations.store'

export interface DependencyProgressDialogProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly operationKey?: string | null
  readonly canRetry?: boolean
  readonly doneLabel?: string
  readonly onRetry?: () => void
  readonly onDone?: () => void
}

export function DependencyProgressDialog({
  open,
  onOpenChange,
  operationKey,
  canRetry = true,
  doneLabel = '',
  onRetry,
  onDone,
}: DependencyProgressDialogProps) {
  const m = useMessages()
  const { locale } = useLocale()
  const viewerId = useId()
  const resolvedKey = operationKey ?? ''

  const operation = useDependencyOperationsStore((state) =>
    resolvedKey ? state.operations[resolvedKey] : undefined,
  )
  const viewOperation = useDependencyOperationsStore((state) => state.view)
  const unviewOperation = useDependencyOperationsStore((state) => state.unview)
  const retryOperation = useDependencyOperationsStore((state) => state.retry)

  useEffect(() => {
    if (!open || !resolvedKey) return
    viewOperation(resolvedKey, viewerId)
    return () => {
      unviewOperation(resolvedKey, viewerId)
    }
  }, [open, resolvedKey, unviewOperation, viewOperation, viewerId])

  const name = operation ? dependencyDisplayName(operation.item, locale) : ''
  const action = operation?.action ?? 'install'
  const status = operation?.status ?? 'running'
  const error = operation?.error ?? ''
  const errorDetails = operation?.errorDetails
  const running = status === 'running'

  let subtitle: string
  if (status === 'done') {
    subtitle = m.bots_dependencies_progress_doneTitle()
  } else if (status === 'error') {
    subtitle = m.bots_dependencies_progress_failedTitle()
  } else if (status === 'unknown') {
    subtitle = m.bots_dependencies_progress_unknownTitle()
  } else if (action === 'update') {
    subtitle = m.bots_dependencies_progress_updating({ name })
  } else if (action === 'reinstall') {
    subtitle = m.bots_dependencies_progress_reinstalling({ name })
  } else {
    subtitle = m.bots_dependencies_progress_installing({ name })
  }

  const logLines: LogStreamLine[] = (operation?.lines ?? []).map((line) => ({
    id: line.id,
    text: line.data,
    stream: line.stream === 'status' ? 'info' : line.stream,
  }))

  const resultRows: DependencyKvRow[] = [
    {
      label: m.bots_dependencies_progress_version(),
      value: operation?.resultVersion,
      mono: true,
    },
    {
      label: m.bots_dependencies_progress_entrypoint(),
      value: operation?.entrypoint,
      mono: true,
    },
  ]

  function handleRetry() {
    if (onRetry) {
      onRetry()
    } else if (resolvedKey) {
      retryOperation(resolvedKey)
    }
  }

  function handleFinish() {
    onDone?.()
    onOpenChange(false)
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent size="lg">
        <DialogHeader className="min-w-0">
          <DialogTitle className="break-words">{name}</DialogTitle>
          <DialogDescription
            role="status"
            aria-live="polite"
            aria-atomic="true"
            className="break-words"
          >
            {subtitle}
          </DialogDescription>
        </DialogHeader>

        <DialogBody className="min-w-0 space-y-4">
          <LogStreamPanel
            lines={logLines}
            title={m.bots_dependencies_progress_log()}
            emptyText={m.bots_dependencies_progress_preparing()}
            copyLabel={m.common_copy()}
            copiedLabel={m.common_copied()}
            maxHeight="max-h-72"
          />

          {(status === 'error' || status === 'unknown') && (
            <CalloutBanner
              tone={status === 'error' ? 'danger' : 'neutral'}
              title={
                status === 'unknown'
                  ? m.bots_dependencies_progress_unknownTitle()
                  : m.bots_dependencies_progress_failedTitle()
              }
              description={
                status === 'unknown'
                  ? m.bots_dependencies_progress_unknownHint()
                  : m.bots_dependencies_progress_failedHint()
              }
              details={
                (status === 'error' && error) || hasApiErrorCorrelation(errorDetails) ? (
                  <div className="space-y-1 text-[12.5px] text-ink-2">
                    {status === 'error' && error && <p className="break-words">{error}</p>}
                    <ErrorCorrelation error={errorDetails} compact />
                  </div>
                ) : undefined
              }
            />
          )}

          {status === 'done' && <DependencyKvList rows={resultRows} />}
        </DialogBody>

        <DialogFooter>
          {running ? (
            <Button
              type="button"
              variant="secondary"
              size="sm"
              onClick={() => onOpenChange(false)}
            >
              {m.bots_dependencies_progress_runInBackground()}
            </Button>
          ) : status === 'done' ? (
            <Button type="button" variant="primary" size="sm" onClick={handleFinish}>
              {doneLabel || m.bots_dependencies_done()}
            </Button>
          ) : (
            <>
              <Button
                type="button"
                variant="secondary"
                size="sm"
                onClick={() => onOpenChange(false)}
              >
                {m.bots_dependencies_close()}
              </Button>
              {canRetry && status === 'error' && (onRetry || resolvedKey) && (
                <Button type="button" variant="primary" size="sm" onClick={handleRetry}>
                  {m.common_retry()}
                </Button>
              )}
            </>
          )}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
