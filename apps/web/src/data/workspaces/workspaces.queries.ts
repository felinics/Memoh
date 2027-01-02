import {
  isInvalidPageTokenError,
  parseApiError,
  WorkspaceLifecycle,
  type ListWorkspacesResponse,
  type Workspace,
} from '@memoh/api-sdk'
import {
  hashKey,
  useMutation,
  useQuery,
  useQueryClient,
  type QueryClient,
  type QueryFunctionContext,
} from '@tanstack/react-query'
import { useCurrentUserQuery, authKeys, type PlatformUserProfile } from '../account/auth.queries'
import { syncChatWorkspaceName, syncChatWorkspaceRegistration } from '../chat/workspaces.queries'
import {
  getAuthRequestVersion,
  onAuthSessionCleared,
  registerBeforeUnauthorizedHook,
  registerSessionResetHook,
} from '../sync/auth-session'
import { appQueryClient } from '../sync/query-client'
import {
  getCurrentTeamId,
  getPublicOrigin,
  hasWorkspaceScope,
  subscribeCurrentTeamId,
  useCurrentTeamId,
} from '../transport/client'
import { tenantClient, workspaceClient } from '../v2'
import { isWorkspaceAccessLost, normalizeStrictConnectOrigin, workspaceConnectionState } from './helpers'

export const WORKSPACE_PERMISSION_USE = 'workspace:use'
export const WORKSPACE_PERMISSION_MANAGE = 'workspace:manage'
export const WORKSPACES_LIST_POLL_MS = 5_000
export const WORKSPACES_LIST_OFFLINE_POLL_MS = 10_000

const TENANT_ID_HEADER = 'X-Memoh-Tenant-ID'
const WORKSPACE_RPC_TIMEOUT_MS = 15_000
const CURRENT_USER_QUERY_HASH = hashKey(authKeys.me())

export interface WorkspaceIdentity {
  readonly tenantId: string
  readonly teamSlot: string
  readonly userId: string
  readonly authVersion: number
}

export const workspaceKeys = {
  all: ['v2', 'workspaces'] as const,
  tenantAccess: (teamSlot: string, userId: string) =>
    ['v2', 'workspaces', 'tenant-access', teamSlot, userId] as const,
  listAll: (tenantId: string, userId: string) =>
    ['v2', 'workspaces', 'list', tenantId, userId] as const,
  list: (tenantId: string, userId: string, pageToken = '') =>
    ['v2', 'workspaces', 'list', tenantId, userId, pageToken] as const,
  connection: (tenantId: string, userId: string, enrollmentId: string, workspaceId: string) =>
    ['v2', 'workspaces', 'connection', tenantId, userId, enrollmentId, workspaceId] as const,
}

export function isCurrentWorkspaceIdentity(
  identity: WorkspaceIdentity,
  queryClient = appQueryClient,
): boolean {
  if (!identity.userId || !identity.tenantId) return false
  if (getAuthRequestVersion() !== identity.authVersion) return false
  if (getCurrentTeamId() !== identity.teamSlot) return false
  const currentUser = queryClient.getQueryData<PlatformUserProfile>(authKeys.me())
  return currentUser?.id === identity.userId
}

/**
 * Subscribes synchronously to tenant, user, and auth-session transitions so that
 * rapid A -> B -> A switches within a single render batch immediately invalidate
 * in-flight enrollment or management operations.
 */
export function subscribeWorkspaceIdentityChange(
  identity: WorkspaceIdentity,
  onInvalidated: () => void,
  queryClient = appQueryClient,
): () => void {
  let active = true
  const notify = () => {
    if (!active) return
    active = false
    onInvalidated()
  }

  const unsubTeam = subscribeCurrentTeamId(() => {
    if (getCurrentTeamId() !== identity.teamSlot) {
      notify()
    }
  })

  const unsubQuery = queryClient.getQueryCache().subscribe((event) => {
    if (event.query.queryHash !== CURRENT_USER_QUERY_HASH) return
    const user = queryClient.getQueryData<PlatformUserProfile>(authKeys.me())
    if (user?.id !== identity.userId || getAuthRequestVersion() !== identity.authVersion) {
      notify()
    }
  })

  const hookId = `workspace-identity:${identity.userId}:${identity.tenantId}:${Math.random().toString(36).slice(2)}`
  const unsubSessionReset = registerSessionResetHook(hookId, () => {
    notify()
  })
  const unsubBeforeUnauthorized = registerBeforeUnauthorizedHook(hookId, () => {
    notify()
  })
  const unsubAuthEvent = onAuthSessionCleared(() => {
    notify()
  })

  return () => {
    active = false
    unsubTeam()
    unsubQuery()
    unsubSessionReset()
    unsubBeforeUnauthorized()
    unsubAuthEvent()
  }
}

export function workspaceCallOptions(identity: WorkspaceIdentity, signal?: AbortSignal) {
  return {
    signal,
    headers: { [TENANT_ID_HEADER]: identity.tenantId },
    timeoutMs: WORKSPACE_RPC_TIMEOUT_MS,
  }
}

export function resolveConnectOrigin(): string | null {
  return normalizeStrictConnectOrigin(getPublicOrigin())
}

export interface WorkspaceTenantAccess {
  readonly tenantId: string
  readonly tenantName: string
  readonly myRole: string
  readonly permissions: readonly string[]
  readonly canUseWorkspace: boolean
  readonly canManageTenant: boolean
}

export function useWorkspaceTenantAccessQuery(options: { readonly enabled?: boolean } = {}) {
  const { data: user, isPending: userPending } = useCurrentUserQuery()
  const { teamId } = useCurrentTeamId()
  const userId = user?.id ?? ''
  const authVersion = getAuthRequestVersion()
  const eligible = (options.enabled ?? true) && Boolean(userId) && hasWorkspaceScope(teamId)

  const query = useQuery<WorkspaceTenantAccess | null>({
    queryKey: [...workspaceKeys.tenantAccess(teamId, userId), authVersion],
    enabled: eligible,
    gcTime: 0,
    retry: false,
    refetchOnWindowFocus: false,
    queryFn: async ({ signal }) => {
      const response = await tenantClient.getCurrentTenant(
        {},
        {
          signal,
          ...(teamId ? { headers: { [TENANT_ID_HEADER]: teamId } } : {}),
          timeoutMs: WORKSPACE_RPC_TIMEOUT_MS,
        },
      )
      const tenant = response.tenant
      if (!tenant?.id) return null
      if (teamId && tenant.id !== teamId) return null
      if (tenant.suspended || tenant.status === 'PENDING_DELETION') return null
      const permissions = response.permissions ?? []
      const canUseWorkspace = permissions.includes(WORKSPACE_PERMISSION_USE)
      const canManageTenant = canUseWorkspace && permissions.includes(WORKSPACE_PERMISSION_MANAGE)
      return {
        tenantId: tenant.id,
        tenantName: tenant.displayName || tenant.slug || tenant.id,
        myRole: response.myRole,
        permissions,
        canUseWorkspace,
        canManageTenant,
      }
    },
  })

  const data = query.isSuccess ? query.data : null
  const identity: WorkspaceIdentity | null =
    eligible && data && data.canUseWorkspace
      ? {
          tenantId: data.tenantId,
          teamSlot: teamId,
          userId,
          authVersion,
        }
      : null

  return {
    query,
    userId,
    teamId,
    eligible,
    isPending: userPending || (eligible && query.isPending),
    canUseWorkspace: Boolean(data?.canUseWorkspace),
    canManageTenant: Boolean(data?.canManageTenant),
    tenantName: data?.tenantName ?? '',
    identity,
  }
}

function rejectWorkspaceRead({ client, queryKey, signal }: QueryFunctionContext, error: unknown): never {
  if (!signal.aborted) {
    const api = parseApiError(error)
    if (isWorkspaceAccessLost(api) || isInvalidPageTokenError(api)) {
      client.setQueryData(queryKey, null)
    }
  }
  throw error
}

export function useWorkspacesListQuery(
  identity: WorkspaceIdentity | null,
  pageToken = '',
  options: {
    readonly enabled?: boolean
    readonly pageSize?: number
    readonly refetchInterval?: number | false
  } = {},
) {
  const queryClient = useQueryClient()
  const pageSize = options.pageSize ?? 20
  const tenantId = identity?.tenantId ?? ''
  const userId = identity?.userId ?? ''
  return useQuery<ListWorkspacesResponse | null>({
    queryKey: workspaceKeys.list(tenantId, userId, pageToken),
    enabled: Boolean(identity) && (options.enabled ?? true),
    gcTime: 0,
    retry: false,
    refetchOnWindowFocus: true,
    refetchIntervalInBackground: false,
    refetchInterval: (query) => {
      if (options.refetchInterval !== undefined) return options.refetchInterval
      if (query.state.status === 'error') return false
      const items = query.state.data?.items
      if (!items || items.length === 0) return false
      let hasRegistered = false
      for (const workspace of items) {
        if (workspace.lifecycle !== WorkspaceLifecycle.REGISTERED) continue
        hasRegistered = true
        if (workspaceConnectionState(workspace) !== 'offline') {
          return WORKSPACES_LIST_POLL_MS
        }
      }
      return hasRegistered ? WORKSPACES_LIST_OFFLINE_POLL_MS : false
    },
    queryFn: async (context) => {
      if (!identity || !isCurrentWorkspaceIdentity(identity, queryClient)) return null
      const result = await workspaceClient
        .listWorkspaces({ pageToken, pageSize }, workspaceCallOptions(identity, context.signal))
        .catch((error) => rejectWorkspaceRead(context, error))
      return isCurrentWorkspaceIdentity(identity, queryClient) ? result : null
    },
  })
}

// Requests can outlive the settings panel. Keep ordering with the query client,
// not the component, and retain only the latest pending request per workspace.
const lifecycleClocks = new WeakMap<QueryClient, {
  identityGeneration: number
  mutationSeq: number
  latestSeq: Map<string, number>
}>()

function beginWorkspaceMutation(client: QueryClient, identity: WorkspaceIdentity | null, workspaceId: string) {
  if (!identity || !isCurrentWorkspaceIdentity(identity, client)) throw new Error('stale_workspace_identity')
  let clock = lifecycleClocks.get(client)
  if (!clock) {
    clock = { identityGeneration: 0, mutationSeq: 0, latestSeq: new Map() }
    lifecycleClocks.set(client, clock)
  }
  const key = hashKey([identity.tenantId, identity.userId, workspaceId])
  const generation = clock.identityGeneration
  const seq = ++clock.mutationSeq
  clock.latestSeq.set(key, seq)
  const unsubscribe = subscribeWorkspaceIdentityChange(identity, () => {
    // Concurrent requests can observe the same transition.
    if (clock.identityGeneration === generation) clock.identityGeneration++
  }, client)
  return {
    identity,
    isCurrent: () => clock.identityGeneration === generation && clock.latestSeq.get(key) === seq &&
      isCurrentWorkspaceIdentity(identity, client),
    release() {
      unsubscribe()
      if (clock.latestSeq.get(key) === seq) clock.latestSeq.delete(key)
    },
  }
}

function useWorkspaceLifecycleMutation<T>(
  identity: WorkspaceIdentity | null,
  action: 'disable' | 'enable' | 'delete',
  request: (workspaceId: string, options: ReturnType<typeof workspaceCallOptions>) => Promise<T>,
) {
  const queryClient = useQueryClient()
  return useMutation<T, unknown, string, ReturnType<typeof beginWorkspaceMutation>>({
    networkMode: 'always',
    gcTime: 0,
    retry: false,
    onMutate: (workspaceId) => beginWorkspaceMutation(queryClient, identity, workspaceId),
    mutationFn: async (workspaceId) => {
      if (!identity || !isCurrentWorkspaceIdentity(identity, queryClient)) {
        throw new Error('stale_workspace_identity')
      }
      return request(workspaceId, workspaceCallOptions(identity))
    },
    onSuccess: (_, workspaceId, mutation) => {
      if (mutation?.isCurrent()) {
        syncChatWorkspaceRegistration(queryClient, mutation.identity, workspaceId, action)
      }
    },
    onSettled: (_, _error, _workspaceId, mutation) => {
      if (!mutation) return
      const current = mutation.isCurrent()
      mutation.release()
      if (current) {
        const { tenantId, userId } = mutation.identity
        void queryClient.invalidateQueries({ queryKey: workspaceKeys.listAll(tenantId, userId) })
      }
    },
  })
}

export function useDisableWorkspaceMutation(identity: WorkspaceIdentity | null) {
  return useWorkspaceLifecycleMutation<Workspace | undefined>(identity, 'disable', async (workspaceId, options) => {
    const res = await workspaceClient.disableWorkspace({ workspaceId }, options)
    return res.workspace
  })
}

export function useEnableWorkspaceMutation(identity: WorkspaceIdentity | null) {
  return useWorkspaceLifecycleMutation<Workspace | undefined>(identity, 'enable', async (workspaceId, options) => {
    const res = await workspaceClient.enableWorkspace({ workspaceId }, options)
    return res.workspace
  })
}

export function useDeleteWorkspaceMutation(identity: WorkspaceIdentity | null) {
  return useWorkspaceLifecycleMutation(identity, 'delete', async (workspaceId, options) => {
    await workspaceClient.deleteWorkspace({ workspaceId }, options)
  })
}

export function useRenameWorkspaceMutation(identity: WorkspaceIdentity) {
  const queryClient = useQueryClient()
  return useMutation({
    networkMode: 'always',
    gcTime: 0,
    retry: false,
    mutationFn: async ({ workspaceId, name }: { readonly workspaceId: string; readonly name: string }) => {
      if (!isCurrentWorkspaceIdentity(identity, queryClient)) throw new Error('stale_workspace_identity')
      await workspaceClient.renameWorkspace({ workspaceId, name }, workspaceCallOptions(identity))
    },
    onSuccess: (_, { workspaceId }) => {
      if (!isCurrentWorkspaceIdentity(identity, queryClient)) return
      syncChatWorkspaceName(queryClient, identity, workspaceId)
      void queryClient.invalidateQueries({ queryKey: workspaceKeys.listAll(identity.tenantId, identity.userId) })
    },
  })
}
