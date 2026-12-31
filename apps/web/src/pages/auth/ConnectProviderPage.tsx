import { useQueryClient } from '@tanstack/react-query'
import { useRouter, useRouterState } from '@tanstack/react-router'
import { Badge, Button, CalloutBanner, Spinner, TargetScope } from '@memohai/ui'
import { AlertCircle, KeyRound, Link2 } from 'lucide-react'
import { useEffect, useRef, useState } from 'react'
import { toast } from 'sonner'
import {
  TEMPLATE_SOURCES,
  apiErrorStatus,
  clearProviderReturn,
  currentWorkspaceSessionKey,
  providerLinkPayload,
  useWorkspaceSessionKey,
  findModelSource,
  modelKeys,
  modelSourceLogo,
  providerKeys,
  providerSourceMetadata,
  useCreateProviderMutation,
  useCurrentTeamId,
} from '@/data'
import { getLocationHref, replaceLocationHash } from '@/infra/browser-host'
import { type Messages, useMessages } from '@/infra/i18n'
import { formatLocalizedApiError, toastApiError } from '@/shared/feedback/toast-error'
import { buildSettingsHash } from '@/shared/routing'
import type { ProviderRecord } from '@/pages/settings/providers/gallery-sections'
import { useProviderModelCatalog } from '@/pages/settings/providers/useProviderModelCatalog'
import { AuthFullscreenLayout } from './AuthFullscreenLayout'

const PROVIDER_CONNECT_KIND = 'memoh-provider-import'

// Key-based chat protocols supported by deep-link connect (OAuth client types cannot be prefilled).
const ALLOWED_CONNECT_CLIENT_TYPES = new Set([
  'openai-completions',
  'openai-responses',
  'anthropic-messages',
  'google-generative-ai',
])

type ProviderConnectErrorReason =
  | 'missing'
  | 'decode'
  | 'kind'
  | 'version'
  | 'baseUrl'
  | 'apiKey'
  | 'clientType'

interface ParsedProviderConnectPayload {
  readonly name: string
  readonly baseUrl: string
  readonly apiKey: string
  readonly clientType: string
  readonly template?: string
}

type ParsePayloadResult =
  | { readonly ok: true; readonly data: ParsedProviderConnectPayload }
  | { readonly ok: false; readonly reason: ProviderConnectErrorReason }

function base64UrlDecode(input: string): string {
  const normalized = input.replace(/-/g, '+').replace(/_/g, '/')
  const padded = normalized + '='.repeat((4 - (normalized.length % 4)) % 4)
  const binary = atob(padded)
  const bytes = Uint8Array.from(binary, (char) => char.charCodeAt(0))
  return new TextDecoder().decode(bytes)
}

function optionalString(value: unknown): string | undefined {
  return typeof value === 'string' && value.trim() ? value.trim() : undefined
}

function parseProviderConnectPayload(encoded: string | null): ParsePayloadResult {
  const trimmed = (encoded ?? '').trim()
  if (!trimmed) return { ok: false, reason: 'missing' }

  let raw: unknown
  try {
    const jsonText = trimmed.startsWith('{') ? trimmed : base64UrlDecode(trimmed)
    raw = JSON.parse(jsonText)
  } catch {
    return { ok: false, reason: 'decode' }
  }

  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) {
    return { ok: false, reason: 'decode' }
  }
  const obj = raw as Record<string, unknown>

  if (obj.kind !== PROVIDER_CONNECT_KIND) {
    return { ok: false, reason: 'kind' }
  }
  if (obj.v !== 1) {
    return { ok: false, reason: 'version' }
  }

  const baseUrl = optionalString(obj.base_url)
  if (!baseUrl) {
    return { ok: false, reason: 'baseUrl' }
  }

  let host = ''
  try {
    const parsedUrl = new URL(baseUrl)
    if (parsedUrl.protocol !== 'http:' && parsedUrl.protocol !== 'https:') {
      return { ok: false, reason: 'baseUrl' }
    }
    host = parsedUrl.host
  } catch {
    return { ok: false, reason: 'baseUrl' }
  }

  const apiKey = optionalString(obj.api_key)
  if (!apiKey) {
    return { ok: false, reason: 'apiKey' }
  }

  const clientType = optionalString(obj.client_type) ?? 'openai-completions'
  if (!ALLOWED_CONNECT_CLIENT_TYPES.has(clientType)) {
    return { ok: false, reason: 'clientType' }
  }

  return {
    ok: true,
    data: {
      name: optionalString(obj.name) ?? host,
      baseUrl: baseUrl.replace(/\/+$/, ''),
      apiKey,
      clientType,
      template: optionalString(obj.template),
    },
  }
}

function errorReasonMessage(reason: ProviderConnectErrorReason, m: Messages): string {
  switch (reason) {
    case 'missing':
      return m.providerConnect_error_missing()
    case 'decode':
      return m.providerConnect_error_decode()
    case 'kind':
      return m.providerConnect_error_kind()
    case 'version':
      return m.providerConnect_error_version()
    case 'baseUrl':
      return m.providerConnect_error_baseUrl()
    case 'apiKey':
      return m.providerConnect_error_apiKey()
    case 'clientType':
      return m.providerConnect_error_clientType()
  }
}

function maskApiKey(key: string): string {
  return key.length <= 4 ? '••••' : `••••${key.slice(-4)}`
}

function readEncodedPayloadFromHash(rawHash: string | null | undefined): string | null {
  return providerLinkPayload(rawHash)
}

function readEncodedPayloadFromHref(): string | null {
  const href = getLocationHref()
  if (!href) return null
  try {
    return readEncodedPayloadFromHash(new URL(href).hash)
  } catch {
    return null
  }
}

export function ConnectProviderPage() {
  const scope = useWorkspaceSessionKey()
  return <ProviderConfirmation key={scope} scope={scope} />
}

function ProviderConfirmation({ scope }: { scope: string }) {
  const m = useMessages()
  const router = useRouter()
  const initialRouterHash = useRouterState({ select: (state) => state.location.hash })
  const queryClient = useQueryClient()
  const { teamId } = useCurrentTeamId()
  const createProvider = useCreateProviderMutation()
  const { importProviderModels, syncProviderModelCatalog } = useProviderModelCatalog()

  const lockedRef = useRef(false)
  const mountedRef = useRef(false)
  const [payloadResult, setPayloadResult] = useState<ParsePayloadResult | null>(() =>
    parseProviderConnectPayload(
      readEncodedPayloadFromHash(initialRouterHash) ?? readEncodedPayloadFromHref(),
    ),
  )
  const [submitError, setSubmitError] = useState('')
  const [creating, setCreating] = useState(false)

  useEffect(() => {
    mountedRef.current = true
    clearProviderReturn()
    const entry = router.history.location.pathname
    const scrub = () => {
      const { pathname, search, hash } = router.history.location
      if (pathname !== entry || !hash) return
      router.history.replace(pathname + search)
    }

    scrub()
    if (readEncodedPayloadFromHref() !== null) replaceLocationHash('')

    // A route change can be delivered before this page unmounts. Never
    // consume the settings hash that identifies the newly created provider.
    const unsubscribe = router.history.subscribe(({ location }) => {
      if (location.pathname !== entry || !location.hash) return
      const encoded = readEncodedPayloadFromHash(location.hash)
      scrub()
      if (lockedRef.current) return
      setSubmitError('')
      setPayloadResult(parseProviderConnectPayload(encoded))
    })

    function handleHashChange() {
      const encoded = readEncodedPayloadFromHref()
      // The history subscriber may already have consumed the same fragment.
      if (encoded === null || router.history.location.pathname !== entry) return
      replaceLocationHash('')
      if (lockedRef.current) return
      setSubmitError('')
      setPayloadResult(parseProviderConnectPayload(encoded))
    }

    window.addEventListener('hashchange', handleHashChange)
    return () => {
      mountedRef.current = false
      unsubscribe()
      window.removeEventListener('hashchange', handleHashChange)
    }
  }, [router])

  function navigateToProviders(providerId?: string) {
    const hash = providerId
      ? buildSettingsHash('providers', ['models', providerId])
      : buildSettingsHash('providers')
    router.history.replace(`/${hash}`)
  }

  async function handleConfirm() {
    if (!payloadResult?.ok || lockedRef.current) return
    const active = () => mountedRef.current && currentWorkspaceSessionKey() === scope
      && router.history.location.pathname === '/connect/provider'
    const p = payloadResult.data

    lockedRef.current = true
    setCreating(true)
    setSubmitError('')

    try {
      const config = { base_url: p.baseUrl, api_key: p.apiKey }

      const wanted = p.template?.toLowerCase()
      const candidate = wanted ? findModelSource(TEMPLATE_SOURCES[wanted] ?? wanted) : undefined
      const entry = candidate?.client_type === p.clientType ? candidate : undefined

      const rawCreated = await createProvider.mutateAsync({
        body: {
          name: p.name,
          client_type: p.clientType,
          config,
          ...(entry
            ? {
                metadata: providerSourceMetadata(entry),
                icon: modelSourceLogo(entry),
              }
            : {}),
        },
      })

      const created =
        rawCreated && typeof rawCreated === 'object' && !Array.isArray(rawCreated)
          ? (rawCreated as ProviderRecord)
          : undefined
      if (!created?.id) {
        throw new Error('provider creation returned no id')
      }

      if (!active()) return
      // Best-effort model import so the provider is immediately ready on the detail page.
      try {
        if (entry) {
          await importProviderModels(created)
        } else {
          await syncProviderModelCatalog(created.id)
        }
      } catch (error) {
        if (!active()) return
        toast.error(m.models_importFailed())
        // Creation already succeeded. A denied import must not seed the
        // previous account's record or offer to submit its credential again.
        if (apiErrorStatus(error) === 401 || apiErrorStatus(error) === 403) {
          navigateToProviders()
          return
        }
      }
      if (!active()) return

      // Seed the providers list cache before navigating so the detail view resolves immediately.
      queryClient.setQueryData<ProviderRecord[] | undefined>(
        providerKeys.list(teamId),
        (current) => {
          if (!Array.isArray(current)) return [created]
          if (current.some((item) => item.id === created.id)) return current
          return [created, ...current]
        },
      )
      void queryClient.invalidateQueries({ queryKey: providerKeys.list(teamId) })
      void queryClient.invalidateQueries({ queryKey: modelKeys.list(teamId) })

      navigateToProviders(created.id)
    } catch (error) {
      if (!active()) return
      lockedRef.current = false
      setCreating(false)
      const view = formatLocalizedApiError(error, m.providerConnect_createFailed())
      setSubmitError(view.message)
      toastApiError(error, m.providerConnect_createFailed())
    }
  }

  const isInvalid = Boolean(payloadResult && !payloadResult.ok)

  return (
    <TargetScope prefix="connect.provider">
      <AuthFullscreenLayout
        title={isInvalid ? m.providerConnect_invalidTitle() : m.providerConnect_title()}
        subtitle={
          payloadResult && !payloadResult.ok
            ? errorReasonMessage(payloadResult.reason, m)
            : m.providerConnect_description()
        }
        badge={
          <Badge variant={isInvalid ? 'danger' : 'accent'} size="sm">
            {isInvalid ? (
              <AlertCircle size={12} aria-hidden="true" />
            ) : (
              <Link2 size={12} aria-hidden="true" />
            )}
            {m.sidebar_providers()}
          </Badge>
        }
      >
        {!payloadResult ? (
          <div className="flex justify-center py-8">
            <Spinner size="lg" className="text-ink-3" />
          </div>
        ) : !payloadResult.ok ? (
          <Button
            variant="secondary"
            className="auth-native-cta w-full max-md:mt-auto"
            onClick={() => navigateToProviders()}
          >
            {m.providerConnect_backToProviders()}
          </Button>
        ) : (
          <div className="flex flex-1 flex-col gap-4 md:flex-none">
            {submitError && (
              <CalloutBanner tone="danger" description={submitError} />
            )}

            <dl className="divide-y divide-line rounded-xl border border-card-border bg-rail text-[13px]">
              <div className="flex items-center justify-between gap-4 px-3.5 py-2.5">
                <dt className="shrink-0 text-ink-3">{m.providerConnect_name()}</dt>
                <dd className="truncate font-medium text-ink">{payloadResult.data.name}</dd>
              </div>
              <div className="flex items-center justify-between gap-4 px-3.5 py-2.5">
                <dt className="shrink-0 text-ink-3">{m.providerConnect_baseUrl()}</dt>
                <dd className="truncate font-mono text-[12px] text-ink-2">
                  {payloadResult.data.baseUrl}
                </dd>
              </div>
              <div className="flex items-center justify-between gap-4 px-3.5 py-2.5">
                <dt className="shrink-0 text-ink-3">{m.providerConnect_clientType()}</dt>
                <dd className="font-mono text-[12px] text-ink-2">
                  {payloadResult.data.clientType}
                </dd>
              </div>
              <div className="flex items-center justify-between gap-4 px-3.5 py-2.5">
                <dt className="flex shrink-0 items-center gap-1 text-ink-3">
                  <KeyRound size={12} aria-hidden="true" />
                  {m.providerConnect_apiKey()}
                </dt>
                <dd className="font-mono text-[12px] text-ink-2">
                  {maskApiKey(payloadResult.data.apiKey)}
                </dd>
              </div>
            </dl>

            <div className="flex items-center gap-2 max-md:mt-auto max-md:flex-col-reverse max-md:pt-6">
              <Button
                variant="secondary"
                className="auth-native-cta flex-1 max-md:w-full max-md:flex-none"
                disabled={creating}
                onClick={() => navigateToProviders()}
              >
                {m.providerConnect_decline()}
              </Button>
              <Button
                variant="primary"
                className="auth-native-cta flex-1 max-md:w-full max-md:flex-none"
                loading={creating}
                disabled={creating}
                onClick={() => void handleConfirm()}
              >
                {m.providerConnect_confirm()}
              </Button>
            </div>
          </div>
        )}
      </AuthFullscreenLayout>
    </TargetScope>
  )
}
