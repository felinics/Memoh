import { sdkApiUrl } from '../transport/client'

/**
 * Builds the Data Plane media preview/download URL (`GET /bots/:bot_id/media/:content_hash`)
 * via `sdkApiUrl`, automatically attaching `?team_id=` in Cloud mode.
 */
export function botMediaUrl(
  botId: string,
  contentHash: string,
  teamId?: string,
): string {
  const query: Record<string, unknown> = {}
  const explicitTeam = teamId?.trim()
  if (explicitTeam) {
    query.team_id = explicitTeam
  }
  return sdkApiUrl({
    url: '/bots/{bot_id}/media/{content_hash}',
    path: {
      bot_id: botId.trim(),
      content_hash: contentHash.trim(),
    },
    query,
  })
}
