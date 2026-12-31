import { timestampDate } from '@bufbuild/protobuf/wkt'
import { Button, Input, Select, Spinner } from '@memohai/ui'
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
import { authClient } from '@/data/v2'
import { useLocale, useMessages, type Messages } from '@/infra/i18n'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'
import { AuthFullscreenLayout } from './AuthFullscreenLayout'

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

function SessionChanged() {
  const m = useMessages()
  return (
    <div className="flex flex-col gap-3">
      <p role="alert">{m.auth_deviceSessionChanged()}</p>
      <Button variant="primary" onClick={() => reloadCurrentPage()}>{m.common_reloadPage()}</Button>
    </div>
  )
}

export function DevicePage() {
  const m = useMessages()
  const code = useRouterState({ select: state => {
    const params = new URLSearchParams(state.location.searchStr)
    return (params.get('user_code') ?? params.get('code') ?? '').trim().toUpperCase()
  } })
  const user = useCurrentUserQuery({ enabled: false }).data
  const session = useSyncExternalStore(onBrowserSessionChange, getAuthRequestVersion)
  const [opened] = useState({ session, userId: user?.id })
  return (
    <AuthFullscreenLayout title={m.auth_deviceTitle()} subtitle={m.auth_deviceSubtitle()}>
      {!user?.id || opened.userId !== user.id || opened.session !== session
        ? <SessionChanged />
        : <DeviceConsent key={code} initialCode={code} userId={user.id} account={user.email || user.username || user.id} session={session} />}
    </AuthFullscreenLayout>
  )
}

function DeviceConsent({ initialCode, userId, account, session }: {
  initialCode: string
  userId: string
  account: string
  session: number
}) {
  const m = useMessages()
  const { locale } = useLocale()
  const [code, setCode] = useState(initialCode)
  const [userCode, setUserCode] = useState(initialCode)
  const [scope, setScope] = useState('')
  const pending = useRef<AbortController | null>(null)
  useEffect(() => () => pending.current?.abort(), [])
  const inspect = useQuery({
    queryKey: [...authKeys.all, 'device', session, userId, userCode],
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
  const teams = useTeamsQuery({ enabled: inspect.isSuccess })
  const decide = useMutation({
    networkMode: 'always',
    retry: false,
    gcTime: 0,
    mutationFn: async ({ approve, signal }: { approve: boolean; signal: AbortSignal }) => {
      if (!details || inspect.isFetching || !onlineManager.isOnline()) throw new Error('Cannot confirm device')
      await assertBrowserSessionActor(userId, session, signal)
      if (!onlineManager.isOnline()) throw new Error('Offline')
      if (approve) await authClient.approveDeviceAuthorization({ userCode, scopedTenantId: details.scopedTenantId || scope }, { signal })
      else await authClient.denyDeviceAuthorization({ userCode }, { signal })
    },
    onError: (error, { signal }) => {
      if (!signal.aborted && !sessionInvalid(error)) toastApiError(error, m.common_networkError())
    },
    onSettled: () => { pending.current = null },
  })
  function submit(approve: boolean) {
    if (pending.current || !details || !inspect.isSuccess || inspect.isFetching) return
    const controller = new AbortController()
    pending.current = controller
    decide.mutate({ approve, signal: controller.signal })
  }
  if (sessionInvalid(inspect.error) || sessionInvalid(decide.error)) return <SessionChanged />
  if (decide.isSuccess) return <p role="status">{decide.variables.approve ? m.auth_deviceApproved() : m.auth_deviceDenied()}</p>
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
      <div>
        {m.auth_deviceScopedTenant()}: {details.scopedTenantId
          ? options.find(team => team.value === details.scopedTenantId)?.label || details.scopedTenantId
          : <Select label={m.auth_deviceScopedTenant()} disabled={decide.isPending} value={scope} onValueChange={setScope}
              options={[{ value: '', label: m.auth_deviceAllTenants() }, ...options]} />}
      </div>
      <Button variant="primary" disabled={decide.isPending} onClick={() => submit(true)}>{m.auth_deviceApprove()}</Button>
      <Button variant="secondary" disabled={decide.isPending} onClick={() => submit(false)}>{m.auth_deviceDeny()}</Button>
    </div>
  )
}
