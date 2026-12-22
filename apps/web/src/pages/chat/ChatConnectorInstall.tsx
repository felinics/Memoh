import { useQueryClient } from '@tanstack/react-query'
import { useState } from 'react'
import { integrationKeys, useCurrentTeamId, useSupermarketAppDetailQuery } from '@/data'
import { AppConnectorAuthDialog } from '@/modules/bots/settings/apps/AppConnectorAuthDialog'
import type { ConnectorSelection } from '@/modules/chat/composer-ui/ConnectorMenu'
import { InstallAppDialog } from '../settings/supermarket/InstallAppDialog'

export default function ChatConnectorInstall({ selection, botId, onClose }: {
  selection: ConnectorSelection
  botId: string
  onClose: () => void
}) {
  const { teamId } = useCurrentTeamId()
  const client = useQueryClient()
  if (selection.kind === 'authorize') {
    return (
      <AppConnectorAuthDialog
        open
        onOpenChange={next => { if (!next) onClose() }}
        botId={botId}
        teamId={teamId}
        target={selection.target}
        installationId={selection.installationId}
        appName={selection.appName}
        connector={selection.connector}
        catalog={selection.catalog}
        onRefresh={async () => {
          await Promise.all([
            integrationKeys.appsList(teamId, botId),
            integrationKeys.appDetail(teamId, botId, selection.installationId),
            integrationKeys.connectors(teamId, botId),
          ].map(queryKey => client.invalidateQueries({ queryKey })))
        }}
      />
    )
  }
  return <ReviewConnectorApp botId={botId} selection={selection} onClose={onClose} />
}

function ReviewConnectorApp({ selection, botId, onClose }: {
  selection: Extract<ConnectorSelection, { kind: 'install' }>
  botId: string
  onClose: () => void
}) {
  const [open, setOpen] = useState(true)
  const detail = useSupermarketAppDetailQuery(selection.registryId, selection.appId, { enabled: open })
  // Freeze the reviewed release for the whole installation, including OAuth.
  const [review, setReview] = useState<typeof detail.data>()
  if (!review && detail.isSuccess && detail.data.connectors.some(ref => ref.type === selection.type)) {
    setReview(detail.data)
  }

  return (
    <InstallAppDialog
      open={open}
      onOpenChange={setOpen}
      onDismiss={onClose}
      pkg={review ?? null}
      onRetryPreview={!review && !detail.isFetching ? () => void detail.refetch() : undefined}
      defaultBotId={botId}
      lockBot
    />
  )
}
