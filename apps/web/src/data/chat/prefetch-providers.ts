import type { QueryClient } from '@tanstack/react-query'
import { authKeys, type PlatformUserProfile } from '../account/auth.queries'
import { chatCatalogOptions } from './chatCatalog'

export function prefetchProvidersWorkspace(queryClient: QueryClient, teamId: string): void {
  const userId = queryClient.getQueryData<PlatformUserProfile>(authKeys.me())?.id
  if (!teamId || !userId) return
  void queryClient.prefetchQuery(chatCatalogOptions({ tenantId: teamId, userId }))
}
