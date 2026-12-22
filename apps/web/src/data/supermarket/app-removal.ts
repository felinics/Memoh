import { getBotsByBotIdAppsByInstallationIdRemovalPreview } from '@memohai/sdk'
import { dataPlaneTeamHeaders } from '../transport/client'
import type { AppRemovalPreview } from './helpers'

export async function fetchAppRemovalPreview(
  botId: string,
  teamId: string,
  installationId: string,
  signal: AbortSignal,
): Promise<AppRemovalPreview> {
  const { data } = await getBotsByBotIdAppsByInstallationIdRemovalPreview({
    path: { bot_id: botId, installation_id: installationId },
    headers: dataPlaneTeamHeaders(teamId),
    signal,
    throwOnError: true,
  })
  return data
}
