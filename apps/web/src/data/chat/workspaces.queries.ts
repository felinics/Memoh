import { EnvironmentAvailability, WorkspaceLifecycle, parseApiError, type Workspace } from '@memoh/api-sdk'
import { skipToken, useQuery, useQueryClient, type QueryClient } from '@tanstack/react-query'
import { workspaceClient } from '../v2'
import { readForTenant, type ChatSession } from './chatHistory'

export type { Workspace }

type WorkspacePrincipal = Pick<ChatSession, 'tenantId' | 'userId'>

function workspaceKey({ tenantId, userId }: WorkspacePrincipal) {
  return ['v2', tenantId, 'chatWorkspaces', userId] as const
}

function listKey(session: WorkspacePrincipal) {
  return [...workspaceKey(session), 'list'] as const
}

function boundKey(session: WorkspacePrincipal, workspaceId?: string) {
  return [...workspaceKey(session), 'bound', workspaceId] as const
}

function registrationKey(session: WorkspacePrincipal, workspaceId?: string) {
  return [...workspaceKey(session), 'listRevoked', workspaceId] as const
}

export function syncChatWorkspaceRegistration(
  client: QueryClient,
  session: WorkspacePrincipal,
  workspaceId: string,
  action: 'disable' | 'delete' | 'enable',
) {
  const bound = { queryKey: boundKey(session, workspaceId) }
  const list = { queryKey: listKey(session) }
  // Invalidation alone can reuse a pending first fetch. Cancel it so an old
  // page cannot overwrite the registration change when it arrives.
  void client.cancelQueries(list)
  void client.cancelQueries(bound)
  client.setQueryData(registrationKey(session, workspaceId), action !== 'enable')
  if (action === 'enable') void client.invalidateQueries(bound)
  else client.setQueriesData(bound, null)
  void client.invalidateQueries(list)
}

export function syncChatWorkspaceName(client: QueryClient, session: WorkspacePrincipal, workspaceId: string) {
  void client.invalidateQueries({ queryKey: boundKey(session, workspaceId) })
  void client.invalidateQueries({ queryKey: listKey(session) })
}

export function useChatWorkspaces(session: ChatSession, pageToken: string, boundId?: string, options?: { readonly enabled?: boolean }) {
  const client = useQueryClient()
  return useQuery({
    queryKey: [...listKey(session), pageToken],
    enabled: options?.enabled ?? true,
    queryFn: async ({ signal }) => {
      const page = await readForTenant(session, signal, options =>
        workspaceClient.listWorkspaces({ pageToken, pageSize: 20 }, options))
      signal.throwIfAborted()
      // Keep negative evidence independently of GetWorkspace and the dialog's
      // page cache. A missing row is conclusive only on a complete list.
      for (const item of page.items) {
        const key = registrationKey(session, item.id)
        if (item.id === boundId || client.getQueryState(key)) {
          client.setQueryData(key, workspaceStatus(item) === 'disabled')
        }
      }
      if (boundId && !pageToken && !page.nextPageToken && !page.prevPageToken && !page.items.some(item => item.id === boundId)) {
        client.setQueryData(registrationKey(session, boundId), true)
      }
      return page
    },
    staleTime: 0,
    gcTime: 0,
    retry: false,
  })
}

// The conversation's binding may not be on the visible page.
export function useBoundWorkspace(session: ChatSession, workspaceId?: string) {
  const client = useQueryClient()
  const queryKey = boundKey(session, workspaceId)
  const registration = registrationKey(session, workspaceId)
  const revoked = useQuery<boolean>({ queryKey: registration, queryFn: skipToken })
  const details = useQuery({
    queryKey,
    queryFn: workspaceId ? ({ signal }) => readForTenant(session, signal, async options => {
      try {
        const { workspace } = await workspaceClient.getWorkspace({ workspaceId }, options)
        return workspace?.id === workspaceId ? workspace : null
      } catch (error) {
        // A transient lookup failure does not revoke a confirmed registration.
        const { status, code } = parseApiError(error)
        if (status === 403 || status === 404 || ['workspace.disabled', 'workspace.not_found', 'workspace.access_revoked'].includes(code)) return null
        throw error
      }
    }) : skipToken,
    staleTime: 0,
    gcTime: 0,
    retry: false,
  })
  function unavailable(item?: Workspace | null) {
    return item === null || (!!item && workspaceStatus(item) === 'disabled')
  }
  return {
    data: details.data,
    unavailable: !!revoked.data || unavailable(details.data),
    confirmed: revoked.data === false && details.isSuccess && details.fetchStatus === 'idle' && !unavailable(details.data),
    checking: !!workspaceId && details.fetchStatus !== 'idle',
    // Read the cache synchronously: an upload can settle before the observer
    // publishes a new render, or even while a registration check is in flight.
    canSubmit() {
      if (!workspaceId) return true
      const state = client.getQueryState<Workspace | null>(queryKey)
      return state?.fetchStatus === 'idle' && !state.isInvalidated && !unavailable(state.data) &&
        !client.getQueryData(registration) && !client.isFetching({ queryKey: listKey(session) })
    },
  }
}

export function workspaceStatus(item: Workspace) {
  if (!item.id || item.lifecycle !== WorkspaceLifecycle.REGISTERED) return 'disabled'
  if (item.environment?.availability === EnvironmentAvailability.ONLINE) return 'online'
  if (item.environment?.availability === EnvironmentAvailability.OFFLINE) return 'offline'
  return 'unknown'
}

export function useRemoteDirectory(session: ChatSession, item: Workspace, path: string) {
  const online = workspaceStatus(item) === 'online'
  const enabled = online && item.environment?.files
  const browse = useQuery({
    queryKey: [...workspaceKey(session), 'directory', item.id, path],
    queryFn: enabled ? ({ signal }) => readForTenant(session, signal, options =>
      workspaceClient.browseDirectory({ workspaceId: item.id, path }, options)) : skipToken,
    gcTime: 0,
    retry: false,
  })
  const code = browse.error && parseApiError(browse.error).code
  return {
    browse,
    offline: !online || code === 'workspace.offline',
    unsupported: !item.environment?.files || code === 'workspace.protocol_unsupported',
  }
}
