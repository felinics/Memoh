import { timestampDate, type Timestamp } from '@bufbuild/protobuf/wkt'
import type { TenantMembership } from '@memoh/api-sdk'
import { Button, CalloutBanner, Input, Select, Spinner } from '@memohai/ui'
import { onlineManager, useMutation, useQuery } from '@tanstack/react-query'
import { useRouterState } from '@tanstack/react-router'
import { useEffect, useRef, useState, useSyncExternalStore } from 'react'
import {
  apiErrorStatus,
  assertBrowserSessionActor,
  authKeys,
  getAuthRequestVersion,
  isPlatformApiErrorReason,
  onBrowserSessionChange,
  useCurrentUserQuery,
  useTeamsQuery,
} from '@/data'
import { reloadCurrentPage } from '@/infra/chunk-recovery'
import { authClient, nativeSessionClient } from '@/data/v2'
import { useLocale, useMessages, type Messages } from '@/infra/i18n'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'
import { AuthFullscreenLayout } from './AuthFullscreenLayout'

export type DeviceApprovalMode = 'pat' | 'native'

export function parseDevicePageParams(searchStr: string): { code: string; mode: DeviceApprovalMode } {
  const params = new URLSearchParams(searchStr)
  const code = (params.get('user_code') ?? params.get('code') ?? '').trim().toUpperCase()
  const mode = (params.get('mode') ?? '').trim().toLowerCase() === 'native' ? 'native' : 'pat'
  return { code, mode }
}

class AuthorizationExpiredError extends Error {
  constructor() { super('Authorization expired') }
}

function scopeLabel(permission: string, m: Messages): string {
  switch (permission) {
    case 'iam:self:read': return m.credential_scope_iam_self_read()
    case 'iam:pat:manage': return m.credential_scope_iam_pat_manage()
    case 'iam:tenant:read': return m.credential_scope_iam_tenant_read()
    case 'iam:tenant:write': return m.credential_scope_iam_tenant_write()
    case 'iam:tenant:delete': return m.credential_scope_iam_tenant_delete()
    case 'iam:tenant:transfer': return m.credential_scope_iam_tenant_transfer()
    case 'iam:member:read': return m.credential_scope_iam_member_read()
    case 'iam:member:write': return m.credential_scope_iam_member_write()
    case 'iam:member:manage': return m.credential_scope_iam_member_manage()
    case 'iam:invitation:manage': return m.credential_scope_iam_invitation_manage()
    case 'iam:tenant_key:manage': return m.credential_scope_iam_tenant_key_manage()
    case 'notifications:inbox:read': return m.credential_scope_notifications_inbox_read()
    case 'notifications:inbox:write': return m.credential_scope_notifications_inbox_write()
    case 'agentsession:chat:use': return m.credential_scope_agentsession_chat_use()
    case 'llmrequests:providers:read': return m.credential_scope_llmrequests_providers_read()
    case 'llmrequests:providers:write': return m.credential_scope_llmrequests_providers_write()
    case 'workspace:manage': return m.credential_scope_workspace_manage()
    case 'workspace:use': return m.credential_scope_workspace_use()
    default: return ''
  }
}

function sessionInvalid(error: unknown) {
  return apiErrorStatus(error) === 401 || isPlatformApiErrorReason(error, 'ACCOUNT_CHANGED')
}

function getExpiresAtMs(expiresAt?: Timestamp): number | null {
  if (!expiresAt) return null
  const ms = timestampDate(expiresAt).getTime()
  return Number.isFinite(ms) ? ms : null
}

function useExpirationGuard(expiresAt?: Timestamp) {
  const expiresAtMs = getExpiresAtMs(expiresAt)
  const [expiredForMs, setExpiredForMs] = useState<number | null>(null)
  useEffect(() => {
    if (expiresAtMs === null) return undefined
    const remaining = expiresAtMs - Date.now()
    const delay = remaining <= 0 ? 0 : Math.min(remaining, 2_147_483_647)
    const timer = setTimeout(() => setExpiredForMs(expiresAtMs), delay)
    return () => clearTimeout(timer)
  }, [expiresAtMs])
  return {
    expiresAtMs,
    isExpired: expiresAtMs !== null && expiredForMs === expiresAtMs,
    markExpired: () => {
      if (expiresAtMs !== null) setExpiredForMs(expiresAtMs)
    },
  }
}

function buildNativeTeamOptions(
  availableTeams: readonly TenantMembership[],
  currentTeam?: TenantMembership,
): { value: string; label: string; name: string }[] {
  const seen = new Set<string>()
  const options: { value: string; label: string; name: string }[] = []
  const pushMembership = (membership?: TenantMembership) => {
    const tenant = membership?.tenant
    const id = tenant?.id?.trim() ?? ''
    if (!id || seen.has(id)) return
    seen.add(id)
    const displayName = tenant?.displayName?.trim() || tenant?.slug?.trim() || ''
    options.push({
      value: id,
      name: displayName || id,
      label: displayName && displayName !== id ? `${displayName} (${id})` : id,
    })
  }
  for (const membership of availableTeams) pushMembership(membership)
  pushMembership(currentTeam)
  return options
}

function formatNativeSourceSummary(userAgentSummary: string, clientIpMasked: string): string {
  return [userAgentSummary.trim(), clientIpMasked.trim()].filter(Boolean).join(' · ')
}

function SessionChanged() {
  const m = useMessages()
  return (
    <div className="flex flex-col gap-3">
      <p role="alert">{m.auth_deviceSessionChanged()}</p>
      <Button variant="primary" onClick={() => reloadCurrentPage()}>{m.common_reloadPage()}</Button>
    </div>
  )
}

interface DeviceConsentProps {
  initialCode: string
  userId: string
  account: string
  session: number
}

export function DevicePage() {
  const m = useMessages()
  const code = useRouterState({ select: state => parseDevicePageParams(state.location.searchStr).code })
  const mode = useRouterState({ select: state => parseDevicePageParams(state.location.searchStr).mode })
  const user = useCurrentUserQuery({ enabled: false }).data
  const session = useSyncExternalStore(onBrowserSessionChange, getAuthRequestVersion)
  const [opened] = useState({ session, userId: user?.id })
  const isNative = mode === 'native'
  const account = user?.email || user?.username || user?.id || ''
  return (
    <AuthFullscreenLayout
      title={isNative ? m.auth_deviceNativeTitle() : m.auth_deviceTitle()}
      subtitle={isNative ? m.auth_deviceNativeSubtitle() : m.auth_deviceSubtitle()}
    >
      {!user?.id || opened.userId !== user.id || opened.session !== session
        ? <SessionChanged />
        : isNative
          ? <NativeDeviceConsent key={`native:${code}`} initialCode={code} userId={user.id} account={account} session={session} />
          : <PatDeviceConsent key={`pat:${code}`} initialCode={code} userId={user.id} account={account} session={session} />}
    </AuthFullscreenLayout>
  )
}

function PatDeviceConsent({ initialCode, userId, account, session }: DeviceConsentProps) {
  const m = useMessages()
  const { locale } = useLocale()
  const [code, setCode] = useState(initialCode)
  const [userCode, setUserCode] = useState(initialCode)
  const [scope, setScope] = useState('')
  const [staleSession, setStaleSession] = useState(false)
  const pending = useRef<AbortController | null>(null)
  useEffect(() => () => pending.current?.abort(), [])
  const inspect = useQuery({
    queryKey: [...authKeys.all, 'device', 'pat', session, userId, userCode],
    queryFn: async ({ signal }) => {
      const result = await authClient.inspectDeviceAuthorization({ userCode }, { signal })
      await assertBrowserSessionActor(userId, session, signal)
      return result
    },
    enabled: !!userCode,
    retry: false,
    gcTime: 0,
    staleTime: 0,
    refetchOnWindowFocus: 'always',
  })
  const details = inspect.data
  const { expiresAtMs, isExpired, markExpired } = useExpirationGuard(details?.expiresAt)
  const teams = useTeamsQuery({ enabled: inspect.isSuccess })
  const decide = useMutation({
    networkMode: 'always',
    retry: false,
    gcTime: 0,
    mutationFn: async ({ approve, signal }: { approve: boolean; signal: AbortSignal }) => {
      if (!details || inspect.isFetching || !onlineManager.isOnline()) throw new Error('Cannot confirm device')
      if (expiresAtMs !== null && expiresAtMs <= Date.now()) {
        markExpired()
        throw new AuthorizationExpiredError()
      }
      await assertBrowserSessionActor(userId, session, signal)
      if (!onlineManager.isOnline()) throw new Error('Offline')
      if (expiresAtMs !== null && expiresAtMs <= Date.now()) {
        markExpired()
        throw new AuthorizationExpiredError()
      }
      if (approve) await authClient.approveDeviceAuthorization({ userCode, scopedTenantId: details.scopedTenantId || scope }, { signal })
      else await authClient.denyDeviceAuthorization({ userCode }, { signal })
    },
    onError: (error, { signal }) => {
      if (!signal.aborted && !sessionInvalid(error) && !(error instanceof AuthorizationExpiredError)) {
        toastApiError(error, m.auth_deviceDecisionFailed())
      }
    },
    onSettled: () => { pending.current = null },
  })
  function submit(approve: boolean) {
    if (pending.current || !details || !inspect.isSuccess || inspect.isFetching) return
    if (getAuthRequestVersion() !== session) {
      setStaleSession(true)
      return
    }
    if (expiresAtMs !== null && expiresAtMs <= Date.now()) {
      markExpired()
      return
    }
    const controller = new AbortController()
    pending.current = controller
    decide.mutate({ approve, signal: controller.signal })
  }
  if (staleSession || sessionInvalid(inspect.error) || sessionInvalid(decide.error)) return <SessionChanged />
  if (decide.isSuccess) return <output className="block">{decide.variables.approve ? m.auth_deviceApproved() : m.auth_deviceDenied()}</output>
  if (!userCode || inspect.isError) {
    return (
      <form className="flex flex-col gap-3" onSubmit={event => {
        event.preventDefault()
        const next = code.trim().toUpperCase()
        if (next === userCode) void inspect.refetch()
        else setUserCode(next)
        setScope('')
      }}>
        {inspect.isError && <p role="alert" className="text-danger">{formatLocalizedApiError(inspect.error, m.common_loadFailed(), { m }).message}</p>}
        <label htmlFor="device-code">{m.auth_deviceCodeLabel()}</label>
        <Input id="device-code" autoComplete="off" value={code} placeholder="XXXX-XXXX" onChange={event => setCode(event.target.value)} />
        <Button type="submit" variant="primary" disabled={!code.trim()} loading={inspect.isFetching}>{m.auth_deviceLookup()}</Button>
      </form>
    )
  }
  if (!details || inspect.isFetching) return <Spinner size="md" />
  const expired = isExpired || decide.error instanceof AuthorizationExpiredError
  const options = (teams.data ?? []).map(team => ({ value: team.team_id, label: team.name || team.team_id }))
  return (
    <div className="flex flex-col gap-4 text-sm break-words">
      <p>{m.auth_signedInAs({ account })}</p>
      <p>{m.auth_deviceCodeLabel()}: <strong>{userCode}</strong></p>
      <p>{m.auth_deviceClientName()}: {details.clientName}</p>
      <div>
        {m.auth_deviceRequestedScopes()}
        <ul className="mt-1 list-disc pl-5">
          {details.requestedScopes.map(permission => (
            <li key={permission}>{scopeLabel(permission, m)} <code className="text-xs text-ink-2">{permission}</code></li>
          ))}
        </ul>
      </div>
      {details.expiresAt && <p>{m.auth_deviceExpiresAt()}: {timestampDate(details.expiresAt).toLocaleString(locale)}</p>}
      {expired && (
        <div role="alert">
          <CalloutBanner tone="danger" description={m.auth_deviceExpired()} />
        </div>
      )}
      <div>
        {m.auth_deviceScopedTenant()}: {details.scopedTenantId
          ? options.find(team => team.value === details.scopedTenantId)?.label || details.scopedTenantId
          : <Select label={m.auth_deviceScopedTenant()} disabled={decide.isPending || expired} value={scope} onValueChange={setScope}
              options={[{ value: '', label: m.auth_deviceAllTenants() }, ...options]} />}
      </div>
      <Button variant="primary" disabled={decide.isPending || expired} onClick={() => submit(true)}>{m.auth_deviceApprove()}</Button>
      <Button variant="secondary" disabled={decide.isPending || expired} onClick={() => submit(false)}>{m.auth_deviceDeny()}</Button>
    </div>
  )
}

function NativeDeviceConsent({ initialCode, userId, account, session }: DeviceConsentProps) {
  const m = useMessages()
  const { locale } = useLocale()
  const [code, setCode] = useState(initialCode)
  const [userCode, setUserCode] = useState(initialCode)
  const [selectedTenantId, setSelectedTenantId] = useState<string | null>(null)
  const [staleSession, setStaleSession] = useState(false)
  const pending = useRef<AbortController | null>(null)
  useEffect(() => () => pending.current?.abort(), [])
  const inspect = useQuery({
    queryKey: [...authKeys.all, 'device', 'native', session, userId, userCode],
    queryFn: async ({ signal }) => {
      const result = await nativeSessionClient.inspectNativeLogin({ userCode }, { signal })
      await assertBrowserSessionActor(userId, session, signal)
      return result
    },
    enabled: !!userCode,
    retry: false,
    gcTime: 0,
    staleTime: 0,
    refetchOnWindowFocus: 'always',
  })
  const details = inspect.data
  const { expiresAtMs, isExpired, markExpired } = useExpirationGuard(details?.expiresAt)
  const teamOptions = details ? buildNativeTeamOptions(details.availableTeams, details.currentTeam) : []
  const defaultTenantId = details?.currentTeam?.tenant?.id?.trim() || teamOptions[0]?.value || ''
  const effectiveTenantId = selectedTenantId !== null && teamOptions.some(option => option.value === selectedTenantId)
    ? selectedTenantId
    : defaultTenantId
  const decide = useMutation({
    networkMode: 'always',
    retry: false,
    gcTime: 0,
    mutationFn: async ({ approve, tenantId, signal }: { approve: boolean; tenantId: string; signal: AbortSignal }) => {
      if (!details || inspect.isFetching || !onlineManager.isOnline()) throw new Error('Cannot confirm device')
      if (expiresAtMs !== null && expiresAtMs <= Date.now()) {
        markExpired()
        throw new AuthorizationExpiredError()
      }
      await assertBrowserSessionActor(userId, session, signal)
      if (!onlineManager.isOnline()) throw new Error('Offline')
      if (expiresAtMs !== null && expiresAtMs <= Date.now()) {
        markExpired()
        throw new AuthorizationExpiredError()
      }
      if (approve) await nativeSessionClient.approveNativeLogin({ userCode, tenantId }, { signal })
      else await nativeSessionClient.denyNativeLogin({ userCode }, { signal })
    },
    onError: (error, { signal }) => {
      if (!signal.aborted && !sessionInvalid(error) && !(error instanceof AuthorizationExpiredError)) {
        toastApiError(error, m.auth_deviceDecisionFailed())
      }
    },
    onSettled: () => { pending.current = null },
  })
  function submit(approve: boolean) {
    if (pending.current || !details || !inspect.isSuccess || inspect.isFetching) return
    if (getAuthRequestVersion() !== session) {
      setStaleSession(true)
      return
    }
    if (expiresAtMs !== null && expiresAtMs <= Date.now()) {
      markExpired()
      return
    }
    const controller = new AbortController()
    pending.current = controller
    decide.mutate({ approve, tenantId: effectiveTenantId, signal: controller.signal })
  }
  if (staleSession || sessionInvalid(inspect.error) || sessionInvalid(decide.error)) return <SessionChanged />
  if (decide.isSuccess) return <output className="block">{decide.variables.approve ? m.auth_deviceNativeApproved() : m.auth_deviceNativeDenied()}</output>
  if (!userCode || inspect.isError) {
    return (
      <form className="flex flex-col gap-3" onSubmit={event => {
        event.preventDefault()
        const next = code.trim().toUpperCase()
        if (next === userCode) void inspect.refetch()
        else setUserCode(next)
        setSelectedTenantId(null)
      }}>
        {inspect.isError && <p role="alert" className="text-danger">{formatLocalizedApiError(inspect.error, m.common_loadFailed(), { m }).message}</p>}
        <label htmlFor="device-code">{m.auth_deviceCodeLabel()}</label>
        <Input id="device-code" autoComplete="off" value={code} placeholder="XXXX-XXXX" onChange={event => setCode(event.target.value)} />
        <Button type="submit" variant="primary" disabled={!code.trim()} loading={inspect.isFetching}>{m.auth_deviceLookup()}</Button>
      </form>
    )
  }
  if (!details || inspect.isFetching) return <Spinner size="md" />
  const expired = isExpired || decide.error instanceof AuthorizationExpiredError
  const sourceSummary = formatNativeSourceSummary(details.userAgentSummary, details.clientIpMasked)
  return (
    <div className="flex flex-col gap-4 text-sm break-words">
      <CalloutBanner
        tone="warning"
        title={m.auth_deviceNativeFullSessionTitle()}
        description={m.auth_deviceNativeFullSessionDesc()}
        details={<p>{m.auth_deviceNativeLogoutNotice()}</p>}
      />
      <p>{m.auth_signedInAs({ account })}</p>
      <p>{m.auth_deviceCodeLabel()}: <strong>{userCode}</strong></p>
      <p>{m.auth_deviceClientName()}: {details.clientName}</p>
      {sourceSummary && <p>{m.auth_deviceNativeSource()}: {sourceSummary}</p>}
      {details.expiresAt && <p>{m.auth_deviceExpiresAt()}: {timestampDate(details.expiresAt).toLocaleString(locale)}</p>}
      {expired && (
        <div role="alert">
          <CalloutBanner tone="danger" description={m.auth_deviceExpired()} />
        </div>
      )}
      {teamOptions.length > 0 && (
        <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
          <span>{m.auth_deviceNativeTeam()}:</span>
          {teamOptions.length === 1
            ? (
                <span>
                  {teamOptions[0].name !== teamOptions[0].value
                    ? (
                        <>
                          {teamOptions[0].name}
                          {' '}
                          <code className="font-mono text-xs text-ink-2">{teamOptions[0].value}</code>
                        </>
                      )
                    : <code className="font-mono text-xs text-ink-2">{teamOptions[0].value}</code>}
                </span>
              )
            : (
                <>
                  <Select
                    label={m.auth_deviceNativeTeam()}
                    disabled={decide.isPending || expired}
                    value={effectiveTenantId}
                    onValueChange={setSelectedTenantId}
                    options={teamOptions}
                  />
                  {effectiveTenantId && <code className="font-mono text-xs text-ink-2">{effectiveTenantId}</code>}
                </>
              )}
        </div>
      )}
      <Button variant="primary" disabled={decide.isPending || expired} onClick={() => submit(true)}>{m.auth_deviceNativeApprove()}</Button>
      <Button variant="secondary" disabled={decide.isPending || expired} onClick={() => submit(false)}>{m.auth_deviceDeny()}</Button>
    </div>
  )
}
