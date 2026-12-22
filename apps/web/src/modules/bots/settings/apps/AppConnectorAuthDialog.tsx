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
} from '@memohai/ui'
import { useRef, useState } from 'react'
import { toast } from 'sonner'
import type { AppAuthorizationTarget, AppConnectorItem } from '@/data'
import { useMessages } from '@/infra/i18n'
import { useRetainedValue } from '@/shared'
import {
  AppConnectorAuthForm,
  type AppConnectorAuthFormHandle,
  type AppConnectorAuthPhase,
  type ConnectorCatalogEntry,
} from '@/shared/app-operations'

export interface AppConnectorAuthDialogProps {
  readonly open: boolean
  readonly onOpenChange: (open: boolean) => void
  readonly botId: string
  readonly teamId?: string
  readonly target?: AppAuthorizationTarget
  readonly installationId: string
  readonly appName: string
  readonly connector: AppConnectorItem | null
  readonly catalog: ConnectorCatalogEntry | undefined
  readonly onRefresh: () => void | Promise<void>
}

export function AppConnectorAuthDialog({
  open,
  onOpenChange,
  botId,
  teamId,
  target,
  installationId,
  appName,
  connector,
  catalog,
  onRefresh,
}: AppConnectorAuthDialogProps) {
  const m = useMessages()
  const authFormRef = useRef<AppConnectorAuthFormHandle>(null)
  const [prevOpen, setPrevOpen] = useState(open)
  const [phase, setPhase] = useState<AppConnectorAuthPhase>('idle')

  if (open !== prevOpen) {
    setPrevOpen(open)
    if (open) {
      setPhase('idle')
    }
  }

  const displayConnector = useRetainedValue(connector, open)
  const displayCatalog = useRetainedValue(catalog, open)
  const displayInstallationId = useRetainedValue(installationId, open) ?? ''
  const displayAppName = useRetainedValue(appName, open) ?? ''

  const displayName = displayCatalog?.name || displayConnector?.type || m.connectors_unknown()

  function handleOpenChange(nextOpen: boolean) {
    if (!nextOpen && phase === 'submitting') return
    if (!nextOpen) {
      authFormRef.current?.cancel()
      if (phase === 'review' || phase === 'awaiting-oauth') void onRefresh()
    }
    onOpenChange(nextOpen)
  }

  async function handleAuthorized() {
    toast.success(m.connectors_connectedSuccess({ name: displayName }))
    onOpenChange(false)
    await onRefresh()
  }

  return (
    <Dialog open={open} onOpenChange={handleOpenChange}>
      <DialogContent size="lg">
        <DialogHeader className="min-w-0">
          <DialogTitle className="break-words">
            {m.connectors_connectTitle({ name: displayName })}
          </DialogTitle>
          <DialogDescription className="break-words">
            {displayCatalog?.description
              || m.apps_connector_authDescription({ name: displayAppName })}
          </DialogDescription>
        </DialogHeader>

        <DialogBody className="min-w-0">
          {displayCatalog && target ? (
            <AppConnectorAuthForm
              key={`${displayInstallationId}/${displayConnector?.type ?? ''}`}
              ref={authFormRef}
              target={target}
              botId={botId}
              teamId={teamId}
              installationId={displayInstallationId}
              connector={displayConnector}
              catalog={displayCatalog}
              onPhaseChange={setPhase}
              onAuthorized={handleAuthorized}
            />
          ) : (
            <CalloutBanner
              tone="neutral"
              title={m.apps_connector_unavailableTitle()}
              description={m.apps_connector_unavailableDescription()}
            />
          )}
        </DialogBody>

        <DialogFooter>
          <Button
            type="button"
            variant="secondary"
            size="sm"
            disabled={phase === 'submitting'}
            onClick={() => handleOpenChange(false)}
          >
            {m.common_cancel()}
          </Button>
          {displayCatalog && (
            <Button
              type="button"
              variant="primary"
              size="sm"
              disabled={phase === 'review'}
              loading={phase === 'submitting' || phase === 'awaiting-oauth'}
              onClick={() => {
                void authFormRef.current?.connect()
              }}
            >
              {phase === 'awaiting-oauth'
                ? m.connectors_awaitingAuthorization()
                : m.connectors_connect()}
            </Button>
          )}
        </DialogFooter>
      </DialogContent>
    </Dialog>
  )
}
