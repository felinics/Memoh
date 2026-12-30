import { putUsersMe } from '@memohai/sdk'
import { useMutation, useQueryClient } from '@tanstack/react-query'
import { dataPlaneTeamHeaders } from '../transport/client'
import { authKeys } from './auth.queries'

interface Workspace {
  readonly teamId: string
  readonly scope?: string
  readonly authVersion?: number
}

export function useCompleteWorkspaceOnboardingMutation() {
  const client = useQueryClient()
  return useMutation({
    networkMode: 'always',
    mutationFn: async ({ teamId }: Workspace) => {
      const { data } = await putUsersMe({
        body: { metadata: { onboarding_completed: true } },
        headers: dataPlaneTeamHeaders(teamId),
        signal: AbortSignal.timeout(15_000),
        throwOnError: true,
      })
      return data
    },
    onSuccess: (user, { teamId }) => {
      const queryKey = authKeys.dataPlaneMe(teamId)
      client.setQueryData(queryKey, user)
      void client.invalidateQueries({ queryKey })
    },
  })
}
