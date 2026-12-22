import { useEffect, useEffectEvent, useState } from 'react'
import { toast } from 'sonner'
import {
  apiErrorStatus,
  UserFacingError,
  useAuthorizeProviderOAuthMutation,
  usePollProviderOAuthMutation,
  useProviderOAuthStatusQuery,
  useRevokeProviderOAuthTokenMutation,
} from '@/data'
import { getMessages, useMessages } from '@/infra/i18n'
import { toastApiError } from '@/shared/feedback/toast-error'
import { form, type SettingsAction } from '@/shared/settings/form'
import { useFormAction } from '@/shared/settings/useFormAction'
import type { ProviderOAuthStatusRecord, ProviderRecord } from './gallery-sections'

interface AuthorizationOptions {
  provider: ProviderRecord
  visible: boolean
  ensureProvider: () => Promise<ProviderRecord>
  isActive: () => boolean
  syncModels: (id: string) => Promise<unknown>
  recovery?: SettingsAction
}

export function useProviderAuthorization({
  provider, visible, ensureProvider, isActive, syncModels, recovery,
}: AuthorizationOptions) {
  const enabled = visible && !recovery
  const m = useMessages()
  const { pending, run } = useFormAction<'authorize' | 'revoke'>()
  const authorizeLoading = pending === 'authorize'
  const revokeLoading = pending === 'revoke'
  const authorizeOAuthMutation = useAuthorizeProviderOAuthMutation()
  const pollOAuthMutation = usePollProviderOAuthMutation()
  const revokeOAuthMutation = useRevokeProviderOAuthTokenMutation()

  // Materializing the source may change its ID before the first status read.
  // A device code belongs only to the server record that issued it.
  const [deviceStatus, setDeviceStatus] = useState<{ id: string; status: ProviderOAuthStatusRecord }>()
  const [failedCode, setFailedCode] = useState('')
  const oauthQuery = useProviderOAuthStatusQuery(provider.id ?? '', { enabled })
  const oauthOverride = deviceStatus && deviceStatus.id === provider.id ? deviceStatus.status : undefined
  const effectiveOAuthStatus = oauthOverride ?? oauthQuery.data
  const oauthExpired = Boolean(effectiveOAuthStatus?.has_token && effectiveOAuthStatus?.expired)
  const oauthConnected = Boolean(effectiveOAuthStatus?.has_token) && !oauthExpired
  const devicePending = Boolean(
    effectiveOAuthStatus?.mode === 'device'
      && effectiveOAuthStatus.device?.pending
      && !effectiveOAuthStatus.has_token
      && effectiveOAuthStatus.device.user_code
      && effectiveOAuthStatus.device.verification_uri,
  )

  const pollProviderId = provider.id ?? ''
  const pollIntervalSeconds = Math.max(effectiveOAuthStatus?.device?.interval_seconds ?? 5, 1)
  const pollDeviceKey = effectiveOAuthStatus?.device?.user_code ?? ''
  const pollFailed = devicePending && pollDeviceKey === failedCode
  const stillActive = useEffectEvent(isActive)
  const pollDevice = useEffectEvent(pollOAuthMutation.mutateAsync)
  const syncCatalog = useEffectEvent(syncModels)

  useEffect(() => {
    if (!pollProviderId || !devicePending || pollFailed || authorizeLoading || !enabled) return

    const controller = new AbortController()
    const { signal } = controller
    let failures = 0
    let timer: ReturnType<typeof setTimeout>

    async function poll() {
      if (!stillActive() || signal.aborted) return
      try {
        const status = await pollDevice({ id: pollProviderId, body: undefined, signal })
        if (signal.aborted || !stillActive()) return
        failures = 0
        setDeviceStatus(undefined)
        if (status.has_token && !status.expired) {
          toast.success(getMessages().provider_oauth_authorizeSuccess())
          try {
            await syncCatalog(pollProviderId)
          } catch (error) {
            if (stillActive()) toastApiError(error, getMessages().models_refreshFailed())
          }
          return
        }
        if (!status.device?.pending || status.has_token) return
      } catch (error) {
        if (signal.aborted || !stillActive()) return
        // A failed poll may leave the same pending code in the cache, so no
        // dependency changes to restart this effect after a temporary outage.
        const status = apiErrorStatus(error)
        const transient = !(error instanceof UserFacingError)
          && (status === undefined || status >= 500 || status === 408 || status === 429)
        if (!transient || ++failures >= 3) {
          setFailedCode(pollDeviceKey)
          setDeviceStatus(undefined)
          toastApiError(error, getMessages().provider_oauth_statusLoadFailed())
          return
        }
      }
      timer = setTimeout(() => void poll(), pollIntervalSeconds * 1000)
    }

    timer = setTimeout(() => void poll(), pollIntervalSeconds * 1000)
    return () => {
      controller.abort()
      clearTimeout(timer)
    }
  }, [authorizeLoading, devicePending, enabled, pollDeviceKey, pollFailed, pollIntervalSeconds, pollProviderId])

  function authorize() {
    return run('authorize', async () => {
      try {
        const id = provider.id || (await ensureProvider()).id
        if (!isActive()) return
        if (!id) throw new Error(m.provider_oauth_authorizeFailed())
        const status = await authorizeOAuthMutation.mutateAsync({ id })
        if (!isActive()) return
        setFailedCode('')
        setDeviceStatus({ id, status })
      } catch (error) {
        if (isActive()) toastApiError(error, m.provider_oauth_authorizeFailed())
      }
    })
  }

  function closeDeviceCode() {
    // Closing the local prompt stops polling. Token revocation is a separate,
    // explicitly confirmed operation and would also revoke a concurrent login.
    if (provider.id && effectiveOAuthStatus) {
      setDeviceStatus({ id: provider.id, status: { ...effectiveOAuthStatus, device: undefined } })
    }
  }

  function revoke() {
    const id = provider.id
    if (!id) return
    return run('revoke', async () => {
      try {
        await revokeOAuthMutation.mutateAsync({ id })
        if (!isActive()) return
        toast.success(m.provider_oauth_revokeSuccess())
        setDeviceStatus(undefined)
      } catch (error) {
        if (isActive()) toastApiError(error, m.provider_oauth_revokeFailed())
      }
    })
  }

  const accountLabel =
    provider.client_type === 'github-copilot'
      ? m.provider_oauth_githubAccount()
      : m.provider_oauth_chatgptAccount()

  const connectDescription =
    provider.client_type === 'github-copilot'
      ? m.provider_oauth_githubConnectHint()
      : m.provider_oauth_openaiConnectHint()

  const account = effectiveOAuthStatus?.account
  const connectedIdentity = account
    ? [
        account.email?.trim() || account.label?.trim() || account.name?.trim() || '',
        account.login?.trim() ? `@${account.login.trim()}` : '',
      ]
        .filter(Boolean)
        .join(', ')
    : ''

  function authorization() {
    if (!visible) return null
    const title = m.provider_oauth_sectionTitle()
    if (recovery) {
      return { title, step: 'failed' as const, accountLabel, description: m.provider_disableRetry(), action: recovery }
    }
    if (oauthQuery.isLoading && !effectiveOAuthStatus) {
      return { title, step: 'loading' as const }
    }
    if (pollFailed || (oauthQuery.isError && !oauthOverride && !devicePending)) {
      return {
        title, step: 'failed' as const, accountLabel, description: m.provider_oauth_statusLoadFailed(),
        action: form.action('retryAuth', m.common_retry(), () => {
          setFailedCode('')
          void oauthQuery.refetch()
        }, { disabled: oauthQuery.isFetching }),
      }
    }
    if (oauthConnected) {
      const description = connectedIdentity || m.provider_oauth_status_authorizedCurrent()
      return {
        title, step: 'connected' as const, accountLabel, description,
        action: form.action('revoke', m.provider_oauth_revoke(), revoke, {
          disabled: revokeLoading, tone: 'danger',
          confirm: { title: m.provider_oauth_revokeConfirm(), description },
        }),
      }
    }
    if (effectiveOAuthStatus?.configured === false) {
      return { title, step: 'unavailable' as const, accountLabel, description: m.provider_oauth_status_notConfigured() }
    }
    const device = devicePending ? effectiveOAuthStatus?.device : undefined
    return {
      title, step: 'connect' as const, accountLabel,
      description: oauthExpired ? m.provider_oauth_status_expired() : connectDescription,
      action: device
        ? form.action('cancel', m.common_close(), closeDeviceCode, { disabled: authorizeLoading })
        : form.action('connect', authorizeLoading ? m.provider_oauth_connecting() : m.provider_oauth_connect(),
          authorize, { disabled: authorizeLoading, tone: 'primary' }),
      device,
      hint: provider.client_type === 'github-copilot' ? m.provider_oauth_githubDeviceHint() : m.provider_oauth_openaiDeviceHint(),
      renew: form.action('renew', m.deviceCode_retry(), authorize, { disabled: authorizeLoading }),
    }
  }

  return { view: authorization(), busy: pending !== null }
}
