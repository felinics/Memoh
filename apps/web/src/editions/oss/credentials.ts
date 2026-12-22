import { useMutation } from '@tanstack/react-query'
import { getApiBase, apiErrorFromResponse, sdkRawFetch } from '@/data'

export function useCredentials(setup: boolean) {
  return useMutation({
    gcTime: 0,
    mutationFn: async (credentials: { username: string; password: string }) => {
      const path = setup ? '/auth/register' : '/auth/login'
      const response = await sdkRawFetch()(`${getApiBase()}${path}`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(credentials),
        signal: AbortSignal.timeout(15_000),
      })
      if (!response.ok) throw await apiErrorFromResponse(response, 'Authentication failed')
    },
  })
}
