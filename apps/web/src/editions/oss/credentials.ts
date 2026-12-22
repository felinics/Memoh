import { useMutation } from '@tanstack/react-query'
import { getApiBase, apiErrorFromResponse, sdkRawFetch, getAuthRequestVersion, notifyAuthSessionCleared, resetUnauthorizedNotice } from '@/data'
import { readToken, saveToken } from '@/data/account/token'

export function useCredentials() {
  return useMutation({
    gcTime: 0,
    retry: false,
    networkMode: 'always',
    mutationFn: async (credentials: { username: string; password: string }) => {
      const version = getAuthRequestVersion()
      const previous = readToken()
      const response = await sdkRawFetch()(`${getApiBase()}/auth/login`, {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(credentials),
        signal: AbortSignal.timeout(15_000),
      })
      if (!response.ok) throw await apiErrorFromResponse(response, 'Authentication failed')
      const payload: { access_token?: string } = await response.json()
      if (version !== getAuthRequestVersion() || previous !== readToken()) throw new DOMException('Session changed', 'AbortError')
      saveToken(payload.access_token)
      resetUnauthorizedNotice()
      await notifyAuthSessionCleared('login')
    },
  })
}
