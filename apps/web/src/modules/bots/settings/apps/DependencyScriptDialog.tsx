import {
  Button,
  CalloutBanner,
  CodePanel,
  Collapse,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  InlineLoadingRow,
  SegmentedControl,
  SegmentedItem,
  cn,
  copyTextToClipboard,
} from '@memohai/ui'
import { ChevronRight } from 'lucide-react'
import { useState } from 'react'
import { toast } from 'sonner'
import {
  dependencyDisplayName,
  hasApiErrorCorrelation,
  useDependencyScriptQuery,
  type DependencyItem,
} from '@/data'
import { useLocale, useMessages, type Messages } from '@/infra/i18n'
import { useRetainedValue } from '@/shared'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError } from '@/shared/feedback/toast-error'
import { scriptActionsForDependency, type DependencyScriptAction } from './app-helpers'
import { DependencyKvList, type DependencyKvRow } from './DependencyKvList'

export interface DependencyScriptDialogProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly botId: string
  readonly teamId?: string
  readonly item: DependencyItem | null
  readonly initialAction?: DependencyScriptAction
}

function actionLabel(action: DependencyScriptAction, m: Messages): string {
  switch (action) {
    case 'update':
      return m.bots_dependencies_action_update()
    case 'remove':
      return m.bots_dependencies_action_remove()
    case 'reinstall':
      return m.bots_dependencies_action_reinstall()
    case 'rollback':
      return m.bots_dependencies_action_rollbackPlain()
    default:
      return m.bots_dependencies_action_install()
  }
}

export function DependencyScriptDialog({
  open,
  onOpenChange,
  botId,
  teamId,
  item,
  initialAction = 'install',
}: DependencyScriptDialogProps) {
  const m = useMessages()
  const { locale } = useLocale()
  const displayItem = useRetainedValue(item, open)
  const displayInitialAction = useRetainedValue(initialAction, open) ?? initialAction
  const depId = displayItem?.id ?? ''
  const actions = displayItem ? scriptActionsForDependency(displayItem) : []
  const sessionKey = open ? `${depId}:${displayInitialAction}` : ''

  const [prevSessionKey, setPrevSessionKey] = useState(sessionKey)
  const [selectedAction, setSelectedAction] = useState<DependencyScriptAction>(displayInitialAction)
  const [envOpen, setEnvOpen] = useState(false)

  if (sessionKey !== prevSessionKey) {
    setPrevSessionKey(sessionKey)
    if (open) {
      setSelectedAction(displayInitialAction)
      setEnvOpen(false)
    }
  }

  const effectiveAction: DependencyScriptAction =
    actions.length === 0 || actions.includes(selectedAction) ? selectedAction : actions[0]!

  const scriptQuery = useDependencyScriptQuery(
    botId,
    depId,
    {
      action: effectiveAction,
      definition_revision: displayItem?.definition_revision || undefined,
    },
    {
      enabled: open && Boolean(depId),
      teamId,
    },
  )

  const script = scriptQuery.data ?? null
  const currentAction: DependencyScriptAction = script?.action ?? effectiveAction
  const displayName = displayItem
    ? dependencyDisplayName(displayItem, locale)
    : (script?.dependency_id ?? '')

  const description = m.bots_dependencies_script_description({
    name: displayName,
    action: actionLabel(currentAction, m),
  })

  const timeout = script?.timeout_seconds
  const metaRows: DependencyKvRow[] = script
    ? [
        {
          label: m.bots_dependencies_script_revision(),
          value: script.definition_revision,
          mono: true,
        },
        {
          label: m.bots_dependencies_script_digest(),
          value: script.digest,
          mono: true,
        },
        {
          label: m.bots_dependencies_script_exec(),
          value: script.exec,
          mono: true,
        },
        {
          label: m.bots_dependencies_script_timeout(),
          value: timeout ? m.bots_dependencies_script_timeoutValue({ seconds: timeout }) : '',
          mono: true,
        },
      ]
    : []

  const envEntries = script?.env ?? []
  const envRows: DependencyKvRow[] = envEntries.map((entry) => ({
    label: entry.key ?? '',
    value: entry.secret ? '••••••••' : (entry.value ?? ''),
    mono: true,
  }))

  const errorView = scriptQuery.error
    ? formatLocalizedApiError(scriptQuery.error, m.common_loadFailed(), { m })
    : null

  async function handleCopyScript() {
    const text = script?.script ?? ''
    if (!text) return
    const ok = await copyTextToClipboard(text)
    if (ok) toast.success(m.common_copied())
    else toast.error(m.common_copyFailed())
  }

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent size="xl">
        <DialogHeader className="min-w-0">
          <DialogTitle className="break-words">{m.bots_dependencies_script_title()}</DialogTitle>
          <DialogDescription className="break-words">{description}</DialogDescription>
        </DialogHeader>

        <DialogBody className="min-w-0 space-y-4">
          {actions.length > 1 && (
            <SegmentedControl label={m.bots_dependencies_script_title()} size="sm">
              {actions.map((action) => (
                <SegmentedItem
                  key={action}
                  active={effectiveAction === action}
                  onClick={() => setSelectedAction(action)}
                >
                  {actionLabel(action, m)}
                </SegmentedItem>
              ))}
            </SegmentedControl>
          )}

          {scriptQuery.isLoading ? (
            <InlineLoadingRow size="sm">{m.common_loading()}</InlineLoadingRow>
          ) : errorView ? (
            <CalloutBanner
              tone="danger"
              description={errorView.message}
              details={
                hasApiErrorCorrelation(scriptQuery.error) ? (
                  <ErrorCorrelation error={scriptQuery.error} compact />
                ) : undefined
              }
            />
          ) : script ? (
            <>
              <DependencyKvList rows={metaRows} />

              {envRows.length > 0 && (
                <div>
                  <button
                    type="button"
                    aria-expanded={envOpen}
                    onClick={() => setEnvOpen((prev) => !prev)}
                    className="-ml-1 inline-flex items-center gap-1 rounded-md px-1 py-0.5 text-[12.5px] font-medium text-ink-2 outline-none hover:bg-hover-soft hover:text-ink focus-visible:bg-hover-soft"
                  >
                    <ChevronRight
                      size={14}
                      strokeWidth={1.75}
                      aria-hidden="true"
                      className={cn('transition-transform duration-150', envOpen && 'rotate-90')}
                    />
                    <span>{m.bots_dependencies_script_env({ count: envRows.length })}</span>
                  </button>
                  <Collapse open={envOpen}>
                    <div className="mt-2 rounded-xl border border-line bg-surface px-3">
                      <DependencyKvList rows={envRows} />
                    </div>
                  </Collapse>
                </div>
              )}

              <CodePanel
                code={script.script ?? ''}
                wrap={false}
                maxHeight="max-h-80"
                copyLabel={m.common_copy()}
                copiedLabel={m.common_copied()}
              />
            </>
          ) : null}
        </DialogBody>

        <DialogFooter>
          <Button
            type="button"
            variant="secondary"
            size="sm"
            onClick={() => onOpenChange(false)}
          >
            {m.bots_dependencies_close()}
          </Button>
          <Button
            type="button"
            variant="primary"
            size="sm"
            disabled={!script?.script}
            onClick={() => {
              void handleCopyScript()
            }}
          >
            {m.common_copy()}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
