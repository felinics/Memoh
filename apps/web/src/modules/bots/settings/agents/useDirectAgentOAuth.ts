import { useEffect, useRef, useState } from 'react'
import {
  isApiErrorCode,
  useAgentDeviceLoginAuthorizeMutation,
  useAgentDeviceLoginCancelMutation,
  useAgentDeviceLoginCodeMutation,
  useAgentDeviceLoginPollMutation,
} from '@/data'
import { formatLocalizedApiError } from '@/shared/feedback/toast-error'
import {
  asDeviceLoginAuthorizePayload,
  asDeviceLoginPollPayload,
  deviceLoginAuthForRuntime,
  type BotAgentRuntime,
} from './agent-helpers'

export interface DirectAgentDeviceLogin {
  readonly login_id: string
  readonly user_code: string
  readonly verification_url: string
  readonly code_required: boolean
  readonly status: 'pending' | 'success' | 'error' | 'unknown'
}

export interface AuthorizeDeviceResult {
  readonly ok: boolean
  readonly dependencyMissing: boolean
  readonly error: string
  readonly errorDetails?: unknown
}

export interface UseDirectAgentOAuthOptions {
  readonly botId: string
  readonly botAgentId: string
  readonly teamId?: string
  readonly runtime: BotAgentRuntime | ''
  readonly failureMessage: string
  readonly onSuccess?: () => void | Promise<void>
  readonly onError?: (error: {
    readonly message: string
    readonly details?: unknown
    readonly dependencyMissing: boolean
  }) => void
}

interface ActiveSessionHandle {
  readonly session: DirectAgentDeviceLogin
  readonly cancel: () => Promise<unknown>
}

export function useDirectAgentOAuth({
  botId,
  botAgentId,
  teamId,
  runtime,
  failureMessage,
  onSuccess,
  onError,
}: UseDirectAgentOAuthOptions) {
  const authorizeMutation = useAgentDeviceLoginAuthorizeMutation()
  const pollMutation = useAgentDeviceLoginPollMutation()
  const codeMutation = useAgentDeviceLoginCodeMutation()
  const cancelMutation = useAgentDeviceLoginCancelMutation()

  const [authorized, setAuthorized] = useState(false)
  const [authorizing, setAuthorizing] = useState(false)
  const [submitting, setSubmitting] = useState(false)
  const [error, setError] = useState('')
  const [errorDetails, setErrorDetails] = useState<unknown>(undefined)
  const [dependencyMissing, setDependencyMissing] = useState(false)
  const [deviceLogin, setDeviceLogin] = useState<DirectAgentDeviceLogin | null>(null)

  const mountedRef = useRef(true)
  const generationRef = useRef(0)
  const pollTimerRef = useRef<ReturnType<typeof setTimeout> | undefined>(undefined)
  const activeSessionRef = useRef<ActiveSessionHandle | null>(null)

  function clearPollTimer() {
    if (pollTimerRef.current === undefined) return
    clearTimeout(pollTimerRef.current)
    pollTimerRef.current = undefined
  }

  useEffect(() => {
    mountedRef.current = true
    return () => {
      mountedRef.current = false
      generationRef.current += 1
      clearPollTimer()
      const active = activeSessionRef.current
      activeSessionRef.current = null
      if (active && active.session.status === 'pending') {
        void active.cancel().catch(() => {})
      }
    }
  }, [])

  function recordError(cause: unknown, fallback: string): string {
    const view = formatLocalizedApiError(cause, fallback)
    setError(view.message)
    setErrorDetails(cause)
    return view.message
  }

  function reset() {
    generationRef.current += 1
    clearPollTimer()
    activeSessionRef.current = null
    setAuthorized(false)
    setAuthorizing(false)
    setSubmitting(false)
    setError('')
    setErrorDetails(undefined)
    setDependencyMissing(false)
    setDeviceLogin(null)
  }

  function schedulePoll(
    session: DirectAgentDeviceLogin,
    currentGeneration: number,
    scope: { botId: string; botAgentId: string; teamId?: string; failureMessage: string },
  ) {
    clearPollTimer()
    pollTimerRef.current = setTimeout(() => {
      pollTimerRef.current = undefined
      void pollDevice(session, currentGeneration, scope)
    }, 2000)
  }

  async function pollDevice(
    session: DirectAgentDeviceLogin,
    currentGeneration: number,
    scope: { botId: string; botAgentId: string; teamId?: string; failureMessage: string },
  ): Promise<void> {
    if (
      session.code_required ||
      !mountedRef.current ||
      currentGeneration !== generationRef.current ||
      activeSessionRef.current?.session.login_id !== session.login_id
    ) {
      return
    }
    try {
      const raw = await pollMutation.mutateAsync({
        botId: scope.botId,
        agentId: scope.botAgentId,
        teamId: scope.teamId,
        body: { login_id: session.login_id },
      })
      if (
        !mountedRef.current ||
        currentGeneration !== generationRef.current ||
        activeSessionRef.current?.session.login_id !== session.login_id
      ) {
        return
      }
      const data = asDeviceLoginPollPayload(raw)
      const status = (data?.status ?? 'unknown') as DirectAgentDeviceLogin['status']
      const nextSession: DirectAgentDeviceLogin = { ...session, status }
      setDeviceLogin(nextSession)

      if (status === 'success') {
        activeSessionRef.current = null
        clearPollTimer()
        setAuthorized(true)
        await onSuccess?.()
      } else if (status === 'pending') {
        schedulePoll(nextSession, currentGeneration, scope)
      } else {
        activeSessionRef.current = null
        clearPollTimer()
        const message = recordError(raw, scope.failureMessage)
        onError?.({ message, details: raw, dependencyMissing: false })
      }
    } catch (cause) {
      if (!mountedRef.current || currentGeneration !== generationRef.current) return
      const missingDep = isApiErrorCode(cause, 'agent_dependency_missing')
      setDependencyMissing(missingDep)
      const message = recordError(cause, scope.failureMessage)
      activeSessionRef.current = null
      clearPollTimer()
      setDeviceLogin({ ...session, status: 'error' })
      onError?.({ message, details: cause, dependencyMissing: missingDep })
    }
  }

  async function authorizeDevice(): Promise<AuthorizeDeviceResult> {
    const trimmedBotId = botId.trim()
    const trimmedAgentId = botAgentId.trim()
    if (!trimmedBotId || !trimmedAgentId || !deviceLoginAuthForRuntime(runtime) || authorizing) {
      return { ok: false, dependencyMissing: false, error: '' }
    }

    reset()
    setAuthorizing(true)
    const currentGeneration = generationRef.current

    try {
      const raw = await authorizeMutation.mutateAsync({
        botId: trimmedBotId,
        agentId: trimmedAgentId,
        teamId,
      })
      if (!mountedRef.current || currentGeneration !== generationRef.current) {
        return { ok: false, dependencyMissing: false, error: '' }
      }
      const data = asDeviceLoginAuthorizePayload(raw)
      const loginId = data?.login_id?.trim() ?? ''
      const userCode = data?.user_code?.trim() ?? ''
      const verificationURL = data?.verification_url?.trim() ?? ''
      const codeRequired = Boolean(data?.code_required)
      if (!loginId || !verificationURL || (!codeRequired && !userCode)) {
        throw new Error('Device authorization failed')
      }

      const session: DirectAgentDeviceLogin = {
        login_id: loginId,
        user_code: userCode,
        verification_url: verificationURL,
        code_required: codeRequired,
        status: 'pending',
      }
      activeSessionRef.current = {
        session,
        cancel: () =>
          cancelMutation.mutateAsync({
            botId: trimmedBotId,
            agentId: trimmedAgentId,
            teamId,
            body: { login_id: loginId },
          }),
      }
      setDeviceLogin(session)
      if (!codeRequired) {
        schedulePoll(session, currentGeneration, {
          botId: trimmedBotId,
          botAgentId: trimmedAgentId,
          teamId,
          failureMessage,
        })
      }
      return { ok: true, dependencyMissing: false, error: '' }
    } catch (cause) {
      if (!mountedRef.current || currentGeneration !== generationRef.current) {
        return { ok: false, dependencyMissing: false, error: '' }
      }
      const missingDep = isApiErrorCode(cause, 'agent_dependency_missing')
      setDependencyMissing(missingDep)
      const message = recordError(cause, failureMessage)
      return { ok: false, dependencyMissing: missingDep, error: message, errorDetails: cause }
    } finally {
      if (mountedRef.current && currentGeneration === generationRef.current) {
        setAuthorizing(false)
      }
    }
  }

  async function cancelDevice(): Promise<void> {
    const active = activeSessionRef.current
    generationRef.current += 1
    clearPollTimer()
    activeSessionRef.current = null
    setDeviceLogin(null)
    if (!active || active.session.status !== 'pending') return
    try {
      await active.cancel()
    } catch {
      // Best effort only; runtime login registry expires on its own.
    }
  }

  async function submitCode(code: string): Promise<boolean> {
    const active = activeSessionRef.current
    const session = active?.session
    const trimmedBotId = botId.trim()
    const trimmedAgentId = botAgentId.trim()
    const trimmedCode = code.trim()
    if (
      !session?.code_required ||
      session.status !== 'pending' ||
      !trimmedBotId ||
      !trimmedAgentId ||
      !deviceLoginAuthForRuntime(runtime) ||
      !trimmedCode ||
      submitting
    ) {
      return false
    }

    const currentGeneration = generationRef.current
    setError('')
    setErrorDetails(undefined)
    setDependencyMissing(false)
    setSubmitting(true)

    try {
      await codeMutation.mutateAsync({
        botId: trimmedBotId,
        agentId: trimmedAgentId,
        teamId,
        body: { login_id: session.login_id, code: trimmedCode },
      })
      if (!mountedRef.current || currentGeneration !== generationRef.current) return false
      activeSessionRef.current = null
      setAuthorized(true)
      setDeviceLogin({ ...session, status: 'success' })
      await onSuccess?.()
      return true
    } catch (cause) {
      if (!mountedRef.current || currentGeneration !== generationRef.current) return false
      const missingDep = isApiErrorCode(cause, 'agent_dependency_missing')
      setDependencyMissing(missingDep)
      const message = recordError(cause, failureMessage)
      activeSessionRef.current = null
      setDeviceLogin({ ...session, status: 'error' })
      onError?.({ message, details: cause, dependencyMissing: missingDep })
      return false
    } finally {
      if (mountedRef.current && currentGeneration === generationRef.current) {
        setSubmitting(false)
      }
    }
  }

  const devicePending = deviceLogin?.status === 'pending'
  const busy = authorizing || submitting || devicePending

  return {
    dependencyMissing,
    authorized,
    authorizing,
    submitting,
    busy,
    error,
    errorDetails,
    deviceLogin,
    devicePending,
    authorizeDevice,
    cancelDevice,
    submitCode,
    reset,
  }
}
