import { InvitationDeliveryMode, repeatTenantInvitation, type Tenant, type TenantMember } from '@memoh/api-sdk'
import { tenantClient, useStepUp } from '../v2'
import { readAvatar } from './avatar'
import { useMutation, useQuery, useQueryClient, type MutationFilters, type Query, type QueryClient } from '@tanstack/react-query'
import { getCurrentTeamId, setCurrentTeamId, useCurrentTeamId } from '../transport/client'
import { PlatformApiError, platformJson } from '../transport/platform'
import { apiErrorStatus } from '../transport/errors'
import { invalidateAccessSessionCache } from '../sync/auth-session'
import { QUERY_KEY_HEADS } from '../sync/query-keys'
import { createScopedMutation } from '../sync/scoped-mutation'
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

export function canManageTeamRole(role?: string): boolean {
  const normalized = normalizeTeamRole(role)
  return normalized === 'TEAM_ROLE_OWNER' || normalized === 'TEAM_ROLE_ADMIN'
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

export interface UpdateTeamInput {
  teamId: string
  name?: string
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

export interface TeamMember {
  team_id: string
  user_id: string
  role: TeamRole | string
  joined_at?: string
  display_name?: string
  avatar_url?: string
  username?: string
  email?: string
}

export interface InvitationInfo {
  invitation_id: string
  team_id: string
  email: string
  status: string
  expires_at?: string
  created_at?: string
}

export interface InviteTeamMemberResponse {
  invitation_id?: string
  invitationId?: string
  manualInvitePath?: string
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

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

function str(...values: unknown[]): string {
  for (const value of values) {
    if (typeof value === 'string' && value.trim()) return value.trim()
  }
  return ''
}

export function normalizeTeamMember(value: unknown): TeamMember {
  const member = isRecord(value) ? value : {}
  const user = isRecord(member.user) ? member.user : {}
  const profile = isRecord(member.user_profile)
    ? member.user_profile
    : (isRecord(member.profile) ? member.profile : {})
  return {
    team_id: str(member.team_id, member.teamId),
    user_id: str(member.user_id, member.userId),
    role: str(member.role) || 'TEAM_ROLE_UNSPECIFIED',
    joined_at: str(member.joined_at, member.joinedAt),
    display_name: str(
      member.display_name,
      member.displayName,
      profile.display_name,
      profile.displayName,
      user.display_name,
      user.displayName,
    ),
    avatar_url: str(
      member.avatar_url,
      member.avatarUrl,
      profile.avatar_url,
      profile.avatarUrl,
      user.avatar_url,
      user.avatarUrl,
    ),
    username: str(member.username, member.userName, user.username, user.userName),
    email: str(member.email, user.email),
  }
}

function tenantOptions(teamId: string, signal?: AbortSignal) {
  return { headers: { 'X-Memoh-Tenant-ID': teamId }, signal }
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

export async function updateTeam(input: UpdateTeamInput): Promise<TeamSummary> {
  const options = tenantOptions(input.teamId)
  const url = input.avatar_url?.trim()
  const avatar = url ? await readAvatar(url) : undefined
  let team: Tenant | undefined
  if (input.name !== undefined || input.slug !== undefined) {
    team = (await tenantClient.updateTenant({ displayName: input.name, slug: input.slug }, options)).tenant
  }
  if (url !== undefined) {
    team = avatar ? (await tenantClient.uploadTenantAvatar(avatar, options)).tenant
      : (await tenantClient.deleteTenantAvatar({}, options)).tenant
  }
  return summary(team)
}

export async function deleteTeam(teamId: string) {
  await tenantClient.scheduleTenantDeletion({}, tenantOptions(teamId))
  return true
}

export async function leaveTeam(teamId: string, _selfUserId: string) {
  await tenantClient.leaveTenant({}, tenantOptions(teamId))
  return true
}

export interface ForgetTeamFallbackOptions {
  readonly queryClient?: QueryClient
  readonly teams?: readonly TeamSummary[]
  readonly onSwitchTeam?: (nextTeamId: string) => void
  readonly onNoTeams?: () => void
}

export interface ForgetTeamFallbackResult {
  readonly nextTeamId: string | null
  readonly remainingTeams: TeamSummary[]
}

export function forgetTeamAndFallback(
  teamId: string,
  options: ForgetTeamFallbackOptions = {},
): ForgetTeamFallbackResult {
  const targetId = teamId.trim()
  const cached = options.teams
    ?? options.queryClient?.getQueryData<TeamSummary[]>(teamKeys.list())
    ?? []
  const remainingTeams = cached.filter((team) => team.team_id !== targetId)

  if (options.queryClient) {
    // A focus refresh started before leaving can still return the old roster.
    void options.queryClient.cancelQueries({ queryKey: teamKeys.list(), exact: true })
    if (targetId) options.queryClient.removeQueries({ predicate: (query) => query.queryKey.includes(targetId) })
    options.queryClient.setQueryData<TeamSummary[]>(teamKeys.list(), remainingTeams)
  }

  const nextTeamId = remainingTeams[0]?.team_id ?? null
  if (getCurrentTeamId() === targetId || !getCurrentTeamId()) {
    setCurrentTeamId(nextTeamId ?? '')
  }

  if (nextTeamId) {
    options.onSwitchTeam?.(nextTeamId)
  } else {
    options.onNoTeams?.()
  }

  return { nextTeamId, remainingTeams }
}

export function useForgetTeamAndFallback() {
  const queryClient = useQueryClient()
  return (
    teamId: string,
    options: Omit<ForgetTeamFallbackOptions, 'queryClient'> = {},
  ): ForgetTeamFallbackResult =>
    forgetTeamAndFallback(teamId, { ...options, queryClient })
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

function memberInfo(member: TenantMember): TeamMember {
  return { team_id: member.tenantId, user_id: member.userId, role: normalizeTeamRole(member.role),
    display_name: member.displayName, username: member.handle, email: member.email, avatar_url: member.avatarUrl,
    joined_at: isoTime(member.joinedAt) }
}

export async function listTeamMembers(teamId: string, signal?: AbortSignal): Promise<TeamMember[]> {
  const items = await allPages(pageToken => tenantClient.listTenantMembers({ pageToken }, tenantOptions(teamId, signal)))
  return items.map(memberInfo)
}

export async function removeTeamMember(teamId: string, userId: string) {
  await tenantClient.removeTenantMember({ userId }, tenantOptions(teamId))
}

export async function updateTeamMemberRole(teamId: string, userId: string, role: TeamRole) {
  const result = await tenantClient.updateTenantMemberRole({ userId, role: role === 'TEAM_ROLE_ADMIN' ? 'admin' : 'member' }, tenantOptions(teamId))
  if (!result.member) throw new Error('Missing member')
  return memberInfo(result.member)
}

export async function transferTeamOwnership(teamId: string, userId: string) {
  await tenantClient.transferTenantOwnership({ userId }, tenantOptions(teamId))
}

export async function listTeamInvitations(teamId: string, signal?: AbortSignal): Promise<InvitationInfo[]> {
  const items = await allPages(pageToken => tenantClient.listTenantInvitations({ pageToken }, tenantOptions(teamId, signal)))
  return items.map(item => ({ invitation_id: item.id, team_id: item.tenantId, email: item.email, status: item.status,
    expires_at: isoTime(item.expiresAt), created_at: isoTime(item.createdAt) }))
}

export async function inviteTeamMember(teamId: string, email: string, preferredLocale?: string): Promise<InviteTeamMemberResponse> {
  const options = tenantOptions(teamId)
  const pending = (await listTeamInvitations(teamId)).find(item =>
    item.status.toLowerCase() === 'pending' && item.email.toLowerCase() === email.trim().toLowerCase(),
  )
  const result = pending
    ? await repeatTenantInvitation(tenantClient, { invitationId: pending.invitation_id, locale: preferredLocale }, options)
    : await tenantClient.createTenantInvitation({ email, role: 'member', locale: preferredLocale }, options)
  if (result.deliveryMode === InvitationDeliveryMode.MANUAL_LINK) {
    if (!result.manualInvitePath) throw new Error('Missing manual invitation path')
    return { invitation_id: result.invitation?.id, manualInvitePath: result.manualInvitePath }
  }
  return { invitation_id: result.invitation?.id }
}

export async function cancelTeamInvitation(teamId: string, invitationId: string) {
  await tenantClient.revokeTenantInvitation({ invitationId }, tenantOptions(teamId))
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

export function useTeamMembersQuery(teamId?: string, options: { enabled?: boolean } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const resolved = teamId ?? activeTeamId
  return useQuery({
    queryKey: teamKeys.members(resolved),
    staleTime: 0,
    refetchOnWindowFocus: true,
    queryFn: ({ signal }) => listTeamMembers(resolved, signal),
    enabled: (options.enabled ?? true) && Boolean(resolved),
  })
}

export function useTeamInvitationsQuery(teamId?: string, options: { enabled?: boolean } = {}) {
  const { teamId: activeTeamId } = useCurrentTeamId()
  const resolved = teamId ?? activeTeamId
  return useQuery({
    queryKey: teamKeys.invitations(resolved),
    staleTime: 0,
    queryFn: ({ signal }) => listTeamInvitations(resolved, signal),
    enabled: (options.enabled ?? true) && Boolean(resolved),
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

export function useUpdateTeamMutation() {
  const { runWithStepUp } = useStepUp()
  const queryClient = useQueryClient()
  return useMutation({
    networkMode: 'always',
    mutationFn: ({ actorId: _actorId, ...input }: UpdateTeamInput & { actorId?: string }) =>
      runWithStepUp(() => updateTeam(input)),
    onSettled: () => {
      void queryClient.invalidateQueries({ queryKey: teamKeys.list() })
    },
  })
}

interface TeamDeparture {
  action: 'delete' | 'leave'
  teamId: string
  selfUserId: string
  confirmedName?: string
}

export function useTeamDepartureMutation() {
  const { runWithStepUp } = useStepUp()
  const queryClient = useQueryClient()
  return useMutation({
    networkMode: 'always',
    mutationFn: async ({ action, teamId, selfUserId }: TeamDeparture) => {
      const confirmed = action === 'delete' ? await runWithStepUp(() => deleteTeam(teamId)) : await runWithStepUp(() => leaveTeam(teamId, selfUserId))
      return {
        confirmed,
        teams: queryClient.getQueryData<TeamSummary[]>(teamKeys.list()),
      }
    },
    onError: () => {
      void queryClient.invalidateQueries({ queryKey: teamKeys.list() })
    },
  })
}

type MemberInvite = { teamId: string; actorId?: string; email: string; preferredLocale?: string }
const inviteMemberKey = [...teamKeys.all, 'invite-member'] as const

// The dialog can be closed and reopened while the request is still in flight.
export function teamInviteFilter(teamId: string, email: string): MutationFilters {
  const address = email.trim().toLowerCase()
  return {
    mutationKey: inviteMemberKey,
    exact: true,
    predicate: ({ state }) => {
      const input = state.variables as MemberInvite
      return input.teamId === teamId && input.email.trim().toLowerCase() === address
    },
  }
}

export const useInviteTeamMemberMutation = createScopedMutation<InviteTeamMemberResponse, MemberInvite>({
  gcTime: 0,
  mutationKey: inviteMemberKey,
  resolveMeta: ({ teamId }) => ({ teamId }),
  networkMode: 'always',
  mutationFn: ({ email, preferredLocale }, ctx) =>
    inviteTeamMember(ctx.capturedTeamId, email, preferredLocale),
  invalidateKeys: (teamId) => [
    teamKeys.invitations(teamId),
    teamKeys.members(teamId),
  ],
})

export const useCancelTeamInvitationMutation = createScopedMutation<
  void,
  { teamId: string; actorId?: string; invitationId: string }
>({
  resolveMeta: ({ teamId }) => ({ teamId }),
  networkMode: 'always',
  mutationFn: ({ invitationId }, ctx) =>
    cancelTeamInvitation(ctx.capturedTeamId, invitationId),
  invalidateKeys: (teamId) => [teamKeys.invitations(teamId)],
})

type MemberAccessChange = { teamId: string; userId: string; actorId?: string } & (
  | { action: 'role'; role: 'TEAM_ROLE_ADMIN' | 'TEAM_ROLE_MEMBER' }
  | { action: 'remove' }
)

export function useMemberAccessMutation() {
  const { runWithStepUp } = useStepUp()
  const client = useQueryClient()
  return useMutation({
    networkMode: 'always',
    mutationFn: async (input: MemberAccessChange) => {
      const { teamId, actorId, userId } = input
      if (actorId && actorId === userId) throw new PlatformApiError(403, 'Cannot modify own team role')
      if (input.action === 'role') await runWithStepUp(() => updateTeamMemberRole(teamId, userId, input.role))
      else await runWithStepUp(() => removeTeamMember(teamId, userId))
    },
    onSettled: async (_data, error, { teamId }) => {
      if (apiErrorStatus(error) === 403) void client.invalidateQueries({ queryKey: teamKeys.list() })
      await client.invalidateQueries({ queryKey: teamKeys.members(teamId) })
    },
  })
}

export function useTransferTeamOwnershipMutation() {
  const { runWithStepUp } = useStepUp()
  const client = useQueryClient()
  return useMutation({
    networkMode: 'always',
    mutationFn: (input: { teamId: string; ownerId?: string; newOwnerUserId: string }) =>
      runWithStepUp(() => transferTeamOwnership(input.teamId, input.newOwnerUserId)),
    onSuccess: (_, { teamId, ownerId }) => {
      if (ownerId && client.getQueryData<PlatformUserProfile>(authKeys.me())?.id !== ownerId) return
      // IAM makes the former owner an admin in the transfer transaction.
      // Drop owner-only controls immediately even before the list refresh completes.
      client.setQueryData<TeamSummary[]>(teamKeys.list(), (teams) => teams?.map((team) =>
        team.team_id === teamId && normalizeTeamRole(team.role) === 'TEAM_ROLE_OWNER'
          ? { ...team, role: 'TEAM_ROLE_ADMIN' }
          : team,
      ))
    },
    onSettled: (_data, _error, { teamId }) => {
      void client.invalidateQueries({ queryKey: teamKeys.members(teamId) })
      void client.invalidateQueries({ queryKey: teamKeys.list() })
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
