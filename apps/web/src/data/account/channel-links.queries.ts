import { deleteUsersMeChannelIdentitiesByChannelIdentityId, postUsersMeChannelLinks } from '@memohai/sdk'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { dataPlaneTeamHeaders } from '../transport/client'
import { authKeys } from './auth.queries'

interface ChannelLinkIntent {
  teamId: string
  scope?: string
}

export function useIssueChannelLinkMutation() {
  return useMutation({
    networkMode: 'always',
    retry: false,
    gcTime: 0,
    mutationFn: async ({ teamId }: ChannelLinkIntent) => {
      const { data } = await postUsersMeChannelLinks({
        body: {},
        headers: dataPlaneTeamHeaders(teamId),
        throwOnError: true,
      })
      return { token: data.token ?? '', expiresAtMs: Date.parse(data.expires_at ?? '') }
    },
  })
}

export function useDisconnectChannelIdentityMutation() {
  const queryClient = useQueryClient()
  return useMutation({
    networkMode: 'always',
    retry: false,
    mutationFn: async ({ teamId, channelIdentityId }: ChannelLinkIntent & { channelIdentityId: string }) => {
      await deleteUsersMeChannelIdentitiesByChannelIdentityId({
        path: { channel_identity_id: channelIdentityId },
        headers: dataPlaneTeamHeaders(teamId),
        throwOnError: true,
      })
    },
    onSuccess: (_data, { teamId }) => {
      void queryClient.invalidateQueries({ queryKey: authKeys.channelIdentities(teamId) })
    },
  })
}
