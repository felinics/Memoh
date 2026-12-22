import { useRouter } from '@tanstack/react-router'
import { Badge, Button, Spinner } from '@memohai/ui'
import { AlertCircle, CheckCircle2 } from 'lucide-react'
import { useEffect, useRef, useState } from 'react'
import { apiErrorCorrelation, getPublicOrigin, supportActions, useExchangeMcpOAuthMutation } from '@/data'
import { getBrowserHost, getLocationOrigin } from '@/infra/browser-host'
import { safeSessionGet, safeSessionRemove } from '@/infra/tab-storage'
import { type Messages, getMessages, useMessages } from '@/infra/i18n'
import { formatLocalizedApiError } from '@/shared/feedback/toast-error'
import { AuthFullscreenLayout } from './AuthFullscreenLayout'

const MCP_OAUTH_PENDING_KEY = 'memoh:mcp-oauth-pending'
const AUTO_CLOSE_DELAY_MS = 800

interface InitialCallbackState {
  phase: 'exchanging' | 'error'
  errorDetail: string
  code: string
  state: string
  botId: string
  mcpId: string
  teamId?: string
}

function resolvePendingIds(params: URLSearchParams) {
  const botId = (params.get('bot_id') ?? params.get('botId') ?? '').trim()
  const mcpId = (params.get('mcp_id') ?? params.get('id') ?? '').trim()
  const scopeKey = supportActions().scope?.queryKey
  const teamId = scopeKey ? params.get(scopeKey)?.trim() || undefined : undefined
  const raw = safeSessionGet(MCP_OAUTH_PENDING_KEY)
  if (raw) {
    try {
      const parsed = JSON.parse(raw) as Record<string, unknown>
      const pendingBot = String(parsed.botId ?? parsed.bot_id ?? '').trim()
      const pendingMcp = String(parsed.mcpId ?? parsed.mcp_id ?? parsed.id ?? '').trim()
      const pendingTeam = typeof parsed.teamId === 'string' ? parsed.teamId.trim() : ''
      if ((botId && pendingBot && botId !== pendingBot)
        || (mcpId && pendingMcp && mcpId !== pendingMcp)
        || (teamId && pendingTeam && teamId !== pendingTeam)) return null
      return { botId: botId || pendingBot, mcpId: mcpId || pendingMcp, teamId: teamId || pendingTeam || undefined }
    } catch {
      // Ignore malformed storage entry.
    }
  }
  return { botId, mcpId, teamId }
}

function resolveInitialCallbackState(searchStr: string, m: Messages): InitialCallbackState {
  const params = new URLSearchParams(searchStr.startsWith('?') ? searchStr.slice(1) : searchStr)
  const oauthError = params.get('error')?.trim()
  const oauthErrorDescription = params.get('error_description')?.trim()
  const code = params.get('code')?.trim() ?? ''
  const state = params.get('state')?.trim() ?? ''
  const target = resolvePendingIds(params)
  if (!target) {
    return {
      phase: 'error',
      errorDetail: m.auth_oauthCallback_reasons_state_invalid(),
      code: '',
      state: '',
      botId: '',
      mcpId: '',
    }
  }

  if (oauthError) {
    return {
      phase: 'error',
      errorDetail: oauthErrorDescription ? `${oauthError}: ${oauthErrorDescription}` : oauthError,
      code: '',
      state: '',
      ...target,
    }
  }

  if (!code || !state) {
    return {
      phase: 'error',
      errorDetail: m.mcp_oauth_callbackMissingParams(),
      code: '',
      state: '',
      ...target,
    }
  }

  return {
    phase: 'exchanging',
    errorDetail: '',
    code,
    state,
    ...target,
  }
}

function notifyOpener(
  status: 'success' | 'error',
  options: {
    readonly botId?: string
    readonly mcpId?: string
    readonly error?: string
    readonly cause?: unknown
  } = {},
): void {
  if (typeof window === 'undefined' || !window.opener) return
  const targetOrigin = (getPublicOrigin() || getLocationOrigin()).replace(/\/+$/, '')
  if (!targetOrigin || targetOrigin === 'null') return
  try {
    window.opener.postMessage(
      {
        // The 1.0 opener carries no local target and reads the server callback shape.
        ...(options.botId || options.mcpId
          ? { type: 'memoh:mcp-oauth-complete', ok: status === 'success' }
          : { type: 'mcp-oauth-callback', status }),
        ...(options.botId ? { botId: options.botId } : {}),
        ...(options.mcpId ? { mcpId: options.mcpId } : {}),
        ...(status === 'error'
          ? {
              error: options.error,
              ...apiErrorCorrelation(options.cause),
            }
          : {}),
      },
      targetOrigin,
    )
    if (status === 'success') {
      setTimeout(() => {
        void getBrowserHost().window.closeSelf?.()
      }, AUTO_CLOSE_DELAY_MS)
    }
  } catch {
    // Ignore cross-origin opener restrictions.
  }
}

type CallbackPhase = 'exchanging' | 'success' | 'error'

export function OAuthMcpCallbackPage() {
  const m = useMessages()
  const router = useRouter()
  const exchangeMutation = useExchangeMcpOAuthMutation()
  const startedRef = useRef(false)

  const [initial] = useState<InitialCallbackState>(() =>
    resolveInitialCallbackState(router.state.location.searchStr, m),
  )
  const [phase, setPhase] = useState<CallbackPhase>(initial.phase)
  const [errorDetail, setErrorDetail] = useState(initial.errorDetail)

  useEffect(() => {
    if (startedRef.current) return
    startedRef.current = true

    if (initial.phase === 'error') {
      safeSessionRemove(MCP_OAUTH_PENDING_KEY)
      notifyOpener('error', {
        botId: initial.botId,
        mcpId: initial.mcpId,
        error: initial.errorDetail || getMessages().mcp_oauth_authFailed(),
      })
      return
    }

    exchangeMutation
      .mutateAsync({
        botId: initial.botId || '-',
        id: initial.mcpId || '-',
        teamId: initial.teamId,
        body: {
          code: initial.code,
          state: initial.state,
        },
      })
      .then(() => {
        safeSessionRemove(MCP_OAUTH_PENDING_KEY)
        setPhase('success')
        notifyOpener('success', {
          botId: initial.botId,
          mcpId: initial.mcpId,
        })
      })
      .catch((error: unknown) => {
        safeSessionRemove(MCP_OAUTH_PENDING_KEY)
        const view = formatLocalizedApiError(
          error,
          getMessages().auth_oauthCallback_reasons_exchange_failed(),
        )
        setErrorDetail(view.message)
        setPhase('error')
        notifyOpener('error', {
          botId: initial.botId,
          mcpId: initial.mcpId,
          error: view.message || getMessages().mcp_oauth_authFailed(),
          cause: error,
        })
      })
  }, [exchangeMutation, initial])

  function handleCloseOrReturn() {
    if (typeof window !== 'undefined' && window.opener) {
      void getBrowserHost().window.closeSelf?.()
    }
    router.history.replace('/')
  }

  return (
    <AuthFullscreenLayout
      title={
        phase === 'success'
          ? m.mcp_oauth_authorized()
          : phase === 'error'
            ? m.auth_oauthCallback_failed()
            : m.mcp_oauth_authorizing()
      }
      subtitle={phase === 'error' ? errorDetail : undefined}
      badge={
        <Badge
          variant={phase === 'success' ? 'ok' : phase === 'error' ? 'danger' : 'accent'}
          size="sm"
        >
          {m.sidebar_mcp()}
        </Badge>
      }
    >
      <div className="flex flex-1 flex-col items-center gap-4 py-4 text-center md:flex-none">
        {phase === 'exchanging' && (
          <Spinner size="page" />
        )}
        {phase === 'success' && (
          <CheckCircle2 size={28} className="text-status-ok" aria-hidden="true" />
        )}
        {phase === 'error' && (
          <AlertCircle size={28} className="text-danger" aria-hidden="true" />
        )}

        {phase !== 'exchanging' && (
          <Button variant="primary" className="auth-native-cta w-full max-md:mt-auto" onClick={handleCloseOrReturn}>
            {m.common_back()}
          </Button>
        )}
      </div>
    </AuthFullscreenLayout>
  )
}
