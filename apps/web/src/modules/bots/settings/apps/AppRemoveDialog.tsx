import {
  Button,
  CalloutBanner,
  Checkbox,
  Dialog,
  DialogBody,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
  InlineLoadingRow,
  SettingsRow,
  SettingsSection,
} from '@memohai/ui'
import { useState } from 'react'
import {
  appDisplayName,
  hasApiErrorCorrelation,
  useBotAppRemovalPreviewQuery,
  type AppItem,
  type AppRemovalChoice,
  type AppRemovalPreview,
} from '@/data'
import { useLocale, useMessages, type Messages } from '@/infra/i18n'
import { useRetainedValue } from '@/shared'
import { ErrorCorrelation } from '@/shared/errors'
import { formatLocalizedApiError } from '@/shared/feedback/toast-error'

export interface AppRemoveDialogProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly botId: string
  readonly teamId?: string
  readonly item: AppItem | null
  readonly onConfirm: (options: AppRemovalChoice) => void
}

function reasonLabel(reason: string | undefined, m: Messages): string {
  switch (reason) {
    case 'shared':
      return m.apps_remove_reason_shared()
    case 'image':
      return m.apps_remove_reason_image()
    case 'absent':
      return m.apps_remove_reason_absent()
    case 'required':
      return m.apps_remove_reason_required()
    default:
      return ''
  }
}

export function AppRemoveDialog({
  open,
  onOpenChange,
  botId,
  teamId,
  item,
  onConfirm,
}: AppRemoveDialogProps) {
  const m = useMessages()
  const { locale } = useLocale()
  const displayItem = useRetainedValue(item, open)
  const installationId = displayItem?.installation_id ?? ''
  const name = displayItem ? appDisplayName(displayItem, locale) : ''

  const [prevOpen, setPrevOpen] = useState(open)
  const [approvedPlan, setApprovedPlan] = useState<AppRemovalPreview | null>(null)

  if (open !== prevOpen) {
    setPrevOpen(open)
    if (open) {
      setApprovedPlan(null)
    }
  }

  const previewQuery = useBotAppRemovalPreviewQuery(botId, installationId, {
    enabled: open && Boolean(installationId),
    teamId,
  })

  const loading = previewQuery.isPending || previewQuery.isFetching
  const preview = !loading && previewQuery.isSuccess ? previewQuery.data : null
  const removeRequired = Boolean(preview?.required_apps?.length && approvedPlan === preview)
  const removedDependencies = (preview?.dependencies ?? []).filter((dep) => dep.action === 'remove')
  const keptDependencies = (preview?.dependencies ?? []).filter((dep) => dep.action === 'keep')
  const disconnected = (preview?.connectors ?? []).filter((conn) => conn.action === 'disconnect')
  const keptConnectors = (preview?.connectors ?? []).filter((conn) => conn.action === 'keep')
  const effects = [
    {
      title: m.apps_section_dependencies({ count: removedDependencies.length + keptDependencies.length }),
      action: m.apps_remove_willRemove(),
      rows: [...removedDependencies, ...keptDependencies].map((dep) => ({
        name: dep.id,
        keep: dep.action === 'keep',
        reason: reasonLabel(dep.reason, m),
      })),
    },
    {
      title: m.apps_section_connectors({ count: disconnected.length + keptConnectors.length }),
      action: m.apps_remove_willDisconnect(),
      rows: [...disconnected, ...keptConnectors].map((conn) => ({
        name: conn.type,
        keep: conn.action === 'keep',
        reason: reasonLabel(conn.reason, m),
      })),
    },
  ]
  const requiredApps = preview?.required_apps ?? []

  const errorView = previewQuery.error
    ? formatLocalizedApiError(previewQuery.error, m.common_loadFailed(), { m })
    : null

  return (
    <Dialog open={open} onOpenChange={onOpenChange}>
      <DialogContent showClose>
        <DialogHeader className="min-w-0">
          <DialogTitle className="break-words">{m.apps_remove_title({ name })}</DialogTitle>
          <DialogDescription className="break-words">
            {m.apps_remove_description({ name })}
          </DialogDescription>
        </DialogHeader>

        <DialogBody className="min-w-0 space-y-4">
          {loading ? (
            <InlineLoadingRow>{m.common_loading()}</InlineLoadingRow>
          ) : errorView ? (
            <CalloutBanner
              tone="danger"
              description={errorView.message}
              action={
                <Button
                  type="button"
                  variant="secondary"
                  size="xs"
                  onClick={() => void previewQuery.refetch()}
                >
                  {m.common_retry()}
                </Button>
              }
              details={
                hasApiErrorCorrelation(previewQuery.error) ? (
                  <ErrorCorrelation error={previewQuery.error} compact />
                ) : undefined
              }
            />
          ) : preview ? (
            <>
              {effects.map(({ title, action, rows }) => rows.length > 0 && (
                <SettingsSection key={title} title={title}>
                  {rows.map(({ name, keep, reason }, index) => (
                    <SettingsRow
                      key={name ?? index}
                      label={<span className="break-all">{name}</span>}
                      description={keep ? reason : undefined}
                    >
                      <span className={keep ? 'text-ink-2' : 'text-danger'}>
                        {keep ? m.apps_remove_willKeep() : action}
                      </span>
                    </SettingsRow>
                  ))}
                </SettingsSection>
              ))}

              {requiredApps.length > 0 && (
                <div className="px-3.5">
                  <Checkbox
                    checked={removeRequired}
                    onCheckedChange={checked => setApprovedPlan(checked ? preview : null)}
                    label={m.apps_remove_alsoRemoveRequired()}
                    description={
                      <span className="font-mono text-[12px]">
                        {requiredApps
                          .map((pkg) => pkg.app_id)
                          .filter(Boolean)
                          .join(', ')}
                      </span>
                    }
                  />
                </div>
              )}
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
            {m.common_cancel()}
          </Button>
          <Button
            type="button"
            variant="danger"
            size="sm"
            disabled={!preview}
            onClick={() => {
              if (preview) onConfirm({ preview, removeUnreferencedRequired: removeRequired })
            }}
          >
            {m.apps_action_remove()}
          </Button>
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
