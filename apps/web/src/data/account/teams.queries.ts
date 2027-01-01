import { type Tenant } from '@memoh/api-sdk'
import { tenantClient } from '../v2'
import { useMutation, useQuery, useQueryClient, type Query } from '@tanstack/react-query'
import { getCurrentTeamId, useCurrentTeamId } from '../transport/client'
import { PlatformApiError, platformJson } from '../transport/platform'
import { apiErrorStatus } from '../transport/errors'
import { invalidateAccessSessionCache } from '../sync/auth-session'
import { QUERY_KEY_HEADS } from '../sync/query-keys'
import { assertBrowserSessionActor, isoTime, authKeys, fetchBrowserSessionUser, type PlatformUserProfile } from './auth.queries'

export type TeamRole =
  | 'TEAM_ROLE_OWNER'
  | 'TEAM_ROLE_ADMIN'
  | 'TEAM_ROLE_MEMBER'
  | 'TEAM_ROLE_UNSPECIFIED'

export function normalizeTeamRole(role?: string): TeamRole {
  const value = typeof role === 'string' ? role.trim().toUpperCase() : ''
  if (value === 'OWNER' || value === 'TEAM_ROLE_OWNER') return 'TEAM_ROLE_OWNER'
  if (value === 'ADMIN' || value === 'TEAM_ROLE_ADMIN') return 'TEAM_ROLE_ADMIN'
  if (value === 'MEMBER' || value === 'TEAM_ROLE_MEMBER') return 'TEAM_ROLE_MEMBER'
  return 'TEAM_ROLE_UNSPECIFIED'
}

export type ClassifiedRuntimeStatus = 'active' | 'provisioning' | 'failed' | 'unavailable' | 'unknown'

export function classifyRuntimeFailure(error: unknown): 'unauthorized' | 'unavailable' | 'unknown' {
  const status = apiErrorStatus(error)
  if (status === 401) return 'unauthorized'
  // The portal answers PENDING before provisioning starts. A 404 can also
  // mean membership was revoked while the team list was still cached.
  if (status === 403 || status === 404) return 'unavailable'
  return 'unknown'
}

export function classifyRuntimeStatus(status: string | undefined): ClassifiedRuntimeStatus {
  const upper = (status ?? '').trim().toUpperCase()
  switch (upper) {
    case 'READY':
    case 'ACTIVE':
      return 'active'
    case 'PENDING':
    case 'PROVISIONING':
    case 'CREATING':
    case 'INITIALIZING':
    case 'STARTING':
      return 'provisioning'
    case 'FAILED':
      return 'failed'
    case 'DELETING':
    case 'DELETED':
      return 'unavailable'
    default:
      return 'unknown'
  }
}

export function deriveTeamSlug(name: string): string {
  return name
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9\s-]+/g, '')
    .replace(/\s+/g, '-')
    .replace(/-+/g, '-')
    .replace(/^-+|-+$/g, '')
    .slice(0, 48)
}

function randomSlugSuffix(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.getRandomValues === 'function') {
    const bytes = new Uint8Array(4)
    crypto.getRandomValues(bytes)
    return Array.from(bytes, (b) => b.toString(36).padStart(2, '0')).join('').slice(0, 6)
  }
  return Math.random().toString(36).slice(2, 8).padEnd(6, '0')
}

export function buildAutoTeamSlug(name: string, attempt = 0): string {
  const derived = deriveTeamSlug(name)
  if (attempt === 0 && derived.length > 0) {
    return derived
  }
  const base = (derived || 'team').slice(0, 40).replace(/-+$/g, '') || 'team'
  return `${base}-${randomSlugSuffix()}`
}

export interface TeamSummary {
  team_id: string
  name?: string
  slug?: string
  avatar_url?: string
  description?: string
  role?: string
}

export interface CreateTeamInput {
  name: string
  slug?: string
  description?: string
  avatar_url?: string
}

export interface TeamRuntimeInfo {
  team_id?: string
  status?: string
  ready_at?: string
  request_id?: string
  trace_id?: string
}

export interface ResolveInvitationTokenResponse {
  team: { name: string; slug: string }
  maskedEmail: string
  status: string
  role: TeamRole
  expires_at?: string
}

export interface AcceptInvitationTokenResponse {
  team?: unknown
  role?: TeamRole | string
}

export const teamKeys = {
  all: [QUERY_KEY_HEADS.teams] as const,
  list: () => [...teamKeys.all, 'list'] as const,
  runtime: (teamId: string) => [...teamKeys.all, 'runtime', teamId] as const,
  members: (teamId: string) => [...teamKeys.all, 'members', teamId] as const,
  invitations: (teamId: string) => [...teamKeys.all, 'invitations', teamId] as const,
  invitationResolve: (token: string) => [...teamKeys.all, 'invitation-resolve', token] as const,
}

function summary(team?: Tenant, role?: string): TeamSummary {
  if (!team) throw new Error('Missing tenant')
  return { team_id: team.id, name: team.displayName, slug: team.slug, avatar_url: team.avatarUrl, role: normalizeTeamRole(role) }
}

async function allPages<T>(fetchPage: (pageToken: string) => Promise<{ items: T[]; nextPageToken: string }>) {
  const items: T[] = []
  let token = ''
  do {
    const page = await fetchPage(token)
    items.push(...page.items)
    token = page.nextPageToken
  } while (token)
  return items
}

export async function fetchTeams(signal?: AbortSignal): Promise<TeamSummary[]> {
  const items = await allPages(pageToken => tenantClient.listMyTenants({ pageToken }, { signal }))
  return items.filter(item => item.tenant && !item.tenant.deleteAfter && !item.tenant.suspended)
    .map(item => summary(item.tenant, item.member?.role))
}

export async function createTeam(input: CreateTeamInput): Promise<TeamSummary> {
  const result = await tenantClient.createTenant({ displayName: input.name, slug: input.slug?.trim() || buildAutoTeamSlug(input.name) })
  return summary(result.membership?.tenant, result.membership?.member?.role)
}

export async function fetchTeamRuntime(teamId: string, signal?: AbortSignal): Promise<TeamRuntimeInfo> {
  const requestSignal = signal && typeof AbortSignal.any === 'function'
    ? AbortSignal.any([signal, AbortSignal.timeout(15_000)])
    : signal ?? AbortSignal.timeout(15_000)
  return platformJson<TeamRuntimeInfo>(
    `/teams/${encodeURIComponent(teamId)}/runtime`,
    { signal: requestSignal },
    { teamId },
  )
}

export async function resolveInvitationToken(token: string, signal?: AbortSignal): Promise<ResolveInvitationTokenResponse> {
  const result = await tenantClient.inspectTenantInvitation({ token }, { signal })
  return {
    team: { name: result.tenantName, slug: result.tenantSlug },
    maskedEmail: result.maskedEmail.trim(),
    status: result.status.trim().toUpperCase(),
    role: normalizeTeamRole(result.role),
    expires_at: isoTime(result.expiresAt),
  }
}

export async function acceptInvitationToken(token: string): Promise<AcceptInvitationTokenResponse> {
  const { membership } = await tenantClient.acceptTenantInvitation({ token })
  const team = summary(membership?.tenant, membership?.member?.role)
  return { team, role: team.role }
}

export class WorkspaceAccountChangedError extends PlatformApiError {
  constructor() {
    super(403, 'Workspace account changed')
  }
}

export function useTeamsQuery(options: { enabled?: boolean } = {}) {
  return useQuery({
    queryKey: teamKeys.list(),
    queryFn: async ({ client, signal }) => {
      const teamId = getCurrentTeamId()
      const teams = await fetchTeams(signal)
      if (teamId && getCurrentTeamId() === teamId && !teams.some((team) => team.team_id === teamId)) {
        client.removeQueries({ predicate: (query) => query.queryKey.includes(teamId) })
        void invalidateAccessSessionCache()
      }
      return teams
    },
    enabled: options.enabled ?? true,
  })
}

export function useTeamRuntimeQuery(
  teamId?: string,
  options: {
    enabled?: boolean
    refetchInterval?:
      | number
      | false
      | ((query: Query<TeamRuntimeInfo, Error, TeamRuntimeInfo, ReturnType<typeof teamKeys.runtime>>) => number | false | undefined)
  } = {},
) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const resolved = teamId ?? activeTeamId
  return useQuery({
    queryKey: teamKeys.runtime(resolved),
    refetchOnMount: 'always',
    queryFn: ({ signal }) => fetchTeamRuntime(resolved, signal),
    enabled: (options.enabled ?? true) && Boolean(resolved),
    refetchInterval: options.refetchInterval,
  })
}

export function useCreateTeamMutation() {
  const queryClient = useQueryClient()
  return useMutation({
    networkMode: 'always',
    mutationFn: ({ actorId: _actorId, ...input }: CreateTeamInput & { actorId?: string }) =>
      createTeam(input),
    onSettled: () => {
      void queryClient.invalidateQueries({ queryKey: teamKeys.list() })
    },
  })
}


// The public invite page can legitimately have no login. Recheck its viewer
// separately so a guest 401 does not clear a pending sign-in, and a new cookie
// does not silently replace the authenticated workspace's profile.
export function useInvitationViewerQuery(session: number, enabled = true) {
  return useQuery({
    queryKey: [...authKeys.all, 'invitation-viewer', session],
    enabled,
    networkMode: 'always',
    gcTime: 0,
    staleTime: 0,
    retry: false,
    refetchOnWindowFocus: 'always',
    queryFn: async ({ client, signal }) => {
      const request = typeof AbortSignal.any === 'function'
        ? AbortSignal.any([signal, AbortSignal.timeout(12_000)])
        : signal
      const user = await fetchBrowserSessionUser(request)
      const actor = client.getQueryData<PlatformUserProfile>(authKeys.me())?.id
      if (!user || (actor && actor !== user.id)) void invalidateAccessSessionCache()
      return user && { id: user.id, email: user.email }
    },
  })
}

export function useResolveInvitationQuery(
  token: string,
  options: { enabled?: boolean } = {},
) {
  const normalizedToken = token.trim()
  return useQuery({
    queryKey: teamKeys.invitationResolve(normalizedToken),
    networkMode: 'always',
    queryFn: ({ signal }) => resolveInvitationToken(normalizedToken, typeof AbortSignal.any === 'function'
      ? AbortSignal.any([signal, AbortSignal.timeout(12_000)])
      : signal),
    enabled: (options.enabled ?? true) && Boolean(normalizedToken),
    gcTime: 0,
    staleTime: 0,
    refetchOnWindowFocus: true,
    retry: false,
  })
}

export function useAcceptInvitationMutation() {
  const queryClient = useQueryClient()
  return useMutation({
    networkMode: 'always',
    gcTime: 0,
    retry: false,
    mutationFn: async ({ token, actorId, session }: { token: string; actorId: string; session: number }) => {
      await assertBrowserSessionActor(actorId, session)
      return acceptInvitationToken(token)
    },
    onSuccess: () => {
      void queryClient.invalidateQueries({ queryKey: teamKeys.list(), refetchType: 'none' })
    },
  })
}
