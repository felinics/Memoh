import {
  deleteBotsByBotIdConnectorsByConnectionId,
  patchBotsByBotIdConnectorsByConnectionId,
  type ConnectorsConnector,
} from '@memohai/sdk'
import type { ScopedMutationContext } from '../sync/scoped-mutation'

export interface ConnectorChange {
  readonly botId: string
  readonly connectionId: string
  readonly teamId?: string
  readonly scope?: string
  readonly target?: ConnectorsConnector | undefined
}

export async function setConnectorEnabled(
  { botId, connectionId, enabled }: ConnectorChange & { enabled: boolean },
  ctx: ScopedMutationContext,
): Promise<void> {
  await patchBotsByBotIdConnectorsByConnectionId({
    path: { bot_id: botId, connection_id: connectionId },
    body: { enabled },
    headers: ctx.dataPlaneHeaders,
    signal: AbortSignal.timeout(15_000),
    throwOnError: true,
  })
}

export async function disconnectConnector(
  { botId, connectionId }: ConnectorChange,
  ctx: ScopedMutationContext,
): Promise<void> {
  await deleteBotsByBotIdConnectorsByConnectionId({
    path: { bot_id: botId, connection_id: connectionId },
    headers: ctx.dataPlaneHeaders,
    signal: AbortSignal.timeout(30_000),
    throwOnError: true,
  })
}
