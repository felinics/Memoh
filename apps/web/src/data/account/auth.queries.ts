import { useMutation, useQuery, useQueryClient } from '@tanstack/react-query'
import {
  getUsersMe,
  getUsersMeChannelIdentities,
  putUsersMe,
  putUsersMePassword,
  type GetUsersMeChannelIdentitiesResponse,
  type GetUsersMeResponse,
  type PutUsersMeData,
  type PutUsersMePasswordData,
  type PutUsersMeResponse,
} from '@memohai/sdk'
import {
  notifyAuthSessionCleared,
} from '../sync/auth-session'
import {
  dataPlaneTeamHeaders,
  hasWorkspaceScope,
  useCurrentTeamId,
} from '../transport/client'
import { CURRENT_USER_QUERY_KEY, QUERY_KEY_HEADS } from '../sync/query-keys'
import { createScopedMutation } from '../sync/scoped-mutation'
import { publishBrowserSessionChange } from './browser-session'

import { supportActions } from '../edition-extensions'

export interface AccountAdapter {
  current: (signal?: AbortSignal) => Promise<PlatformUserProfile>
  browserSession: (signal: AbortSignal) => Promise<PlatformUserProfile | null>
  update: (input: UpdateCurrentUserInput, signal?: AbortSignal) => Promise<PlatformUserProfile>
  signOut: () => Promise<void>
}

export interface PlatformUserProfile {
  id: string
  username: string
  email: string
  role: string
  display_name: string
  avatar_url: string
  timezone: string
  locale: string
  canCreateWorkspace?: boolean
}

export interface UpdateCurrentUserInput {
  display_name?: string
  avatar_url?: string
  timezone?: string
  locale?: string
}

export const authKeys = {
  all: [QUERY_KEY_HEADS.auth] as const,
  me: () => CURRENT_USER_QUERY_KEY,
  dataPlaneMe: (teamId = '') => [...authKeys.all, 'data-plane-me', teamId] as const,
  channelIdentities: (teamId = '') => [...authKeys.all, 'channel-identities', teamId] as const,
}

export async function fetchCurrentUser(signal?: AbortSignal): Promise<PlatformUserProfile> {
  const account = supportActions().account
  if (account) return account.current(signal)
  const user = await fetchDataPlaneUser(signal)
  return {
    id: user.id ?? '', username: user.username ?? '', display_name: user.display_name ?? '',
    avatar_url: user.avatar_url ?? '', timezone: user.timezone ?? '',
    email: user.email ?? '', role: user.role ?? '', locale: '',
  }
}

export async function fetchBrowserSessionUser(signal: AbortSignal): Promise<PlatformUserProfile | null> {
  return supportActions().account?.browserSession(signal) ?? fetchCurrentUser(signal)
}

export async function updateCurrentUser(input: UpdateCurrentUserInput, signal?: AbortSignal): Promise<PlatformUserProfile> {
  const account = supportActions().account
  if (account) return account.update(input, signal)
  await putUsersMe({ body: input, signal, throwOnError: true })
  return fetchCurrentUser(signal)
}

export const ONBOARDING_DRAFT_STORAGE_KEY = 'memoh:v15:onboarding-draft'

export function readBrowserTimezone(): string | null {
  try {
    return Intl.DateTimeFormat().resolvedOptions().timeZone || null
  } catch {
    return null
  }
}

async function logoutSession(): Promise<void> {
  await supportActions().account?.signOut()
  await notifyAuthSessionCleared('logout')
  publishBrowserSessionChange('logout')
}

export function useCurrentUserQuery(options: { enabled?: boolean } = {}) {
  return useQuery({
    queryKey: authKeys.me(),
    queryFn: ({ signal }) => fetchCurrentUser(signal),
    enabled: options.enabled ?? true,
    retry: false,
  })
}

export const interactiveAuth = { networkMode: 'always', gcTime: 0 } as const

export function useUpdateCurrentUserMutation() {
  const queryClient = useQueryClient()
  return useMutation({
    ...interactiveAuth,
    mutationFn: (input: UpdateCurrentUserInput) => updateCurrentUser(input),
    onSuccess: (profile) => {
      if (profile.id) queryClient.setQueryData(authKeys.me(), profile)
    },
    onSettled: () => {
      void queryClient.invalidateQueries({ queryKey: authKeys.me() })
    },
  })
}

export function useLogoutMutation(_expectedUserId?: string) {
  const queryClient = useQueryClient()
  return useMutation({
    ...interactiveAuth,
    mutationFn: logoutSession,
    retry: false,
    onSuccess: () => {
      queryClient.clear()
    },
  })
}

// ---------------------------------------------------------------------------
// Data Plane User Profile (`GET/PUT /users/me`, `PUT /users/me/password`)
// ---------------------------------------------------------------------------

export type DataPlaneUserResult = GetUsersMeResponse
export type UpdateDataPlaneUserBody = PutUsersMeData['body']
export type UpdateDataPlaneUserResult = PutUsersMeResponse
export type UpdateDataPlanePasswordBody = PutUsersMePasswordData['body']

export async function fetchDataPlaneUser(
  signal?: AbortSignal,
  teamId?: string,
): Promise<DataPlaneUserResult> {
  const { data } = await getUsersMe({
    headers: dataPlaneTeamHeaders(teamId),
    signal,
    throwOnError: true,
  })
  return data
}

export function useDataPlaneUserQuery(options: { enabled?: boolean; teamId?: string } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  return useQuery({
    queryKey: authKeys.dataPlaneMe(teamId),
    queryFn: ({ signal }) => fetchDataPlaneUser(signal, teamId),
    enabled: (options.enabled ?? true) && hasWorkspaceScope(teamId),
  })
}

export const useUpdateDataPlaneUserMutation = createScopedMutation<
  UpdateDataPlaneUserResult,
  { body: UpdateDataPlaneUserBody; teamId?: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ body }, ctx) =>
    (await putUsersMe({
      body,
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
  onCacheWrite: (queryClient, data, _vars, ctx) => {
    queryClient.setQueryData(authKeys.dataPlaneMe(ctx.capturedTeamId), data)
  },
  invalidateKeys: (teamId) => [authKeys.dataPlaneMe(teamId)],
})

export const useUpdateDataPlanePasswordMutation = createScopedMutation<
  unknown,
  { body: UpdateDataPlanePasswordBody; teamId?: string }
>({
  ...interactiveAuth,
  resolveMeta: ({ teamId }) => ({ teamId }),
  mutationFn: async ({ body }, ctx) =>
    (await putUsersMePassword({
      body,
      headers: ctx.dataPlaneHeaders,
      throwOnError: true,
    })).data,
})

// ---------------------------------------------------------------------------
// Connected IM Channel Identities (`/users/me/channel-identities`, `/channel-links`)
// ---------------------------------------------------------------------------

export function useMyChannelIdentitiesQuery(
  options: {
    enabled?: boolean
    teamId?: string
    refetchInterval?: number | false
    refetchIntervalInBackground?: boolean
  } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const teamId = options.teamId ?? activeTeamId
  const { data: user } = useCurrentUserQuery({ enabled: false })
  return useQuery<GetUsersMeChannelIdentitiesResponse>({
    queryKey: [...authKeys.channelIdentities(teamId), user?.id],
    queryFn: async ({ signal }) =>
      (await getUsersMeChannelIdentities({
        headers: dataPlaneTeamHeaders(teamId),
        signal,
        throwOnError: true,
      })).data,
    staleTime: 0,
    enabled: (options.enabled ?? true) && Boolean(user?.id) && hasWorkspaceScope(teamId),
    refetchInterval: options.refetchInterval,
    refetchIntervalInBackground: options.refetchIntervalInBackground,
  })
}
