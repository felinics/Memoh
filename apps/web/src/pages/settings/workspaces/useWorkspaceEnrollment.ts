import {
  ConnectTokenStatus,
  parseApiError,
  WorkspaceOwnerScope,
  type CreateConnectTokenResponse,
  type GetConnectStatusResponse,
} from '@memoh/api-sdk'
import { useQueryClient } from '@tanstack/react-query'
import { useCallback, useEffect, useRef, useState } from 'react'
import {
  buildPrivateSetupCommand,
  isCurrentWorkspaceIdentity,
  isEnrollmentCode,
  isWorkspaceAccessLost,
  normalizeStrictConnectOrigin,
  parseTimestampMs,
  resolveConnectOrigin,
  subscribeWorkspaceIdentityChange,
  validateOptionalWorkdir,
  validateOptionalWorkspaceName,
  verifyInstallCommand,
  workspaceCallOptions,
  writePrivateClipboard,
  type ConnectPlatform,
  type ConnectScope,
  type VerifiedInstallCommand,
  type WorkspaceIdentity,
} from '@/data'
import { workspacePairingClient } from '@/data/v2'

export const CONNECT_STATUS_POLL_MS = 2_000

export type CopyKind = 'setup-command' | 'code-only'

export type EnrollmentIssueKind =
  | 'code_unavailable'
  | 'copy_failed'
  | 'clipboard_unavailable'
  | 'invalid_response'

export interface IssuedMetadata {
  readonly enrollmentId: string
  readonly expiresAt: NonNullable<CreateConnectTokenResponse['expiresAt']>
  readonly expiresAtMs: number
  readonly ownerScope: ConnectScope
  readonly serverOrigin: string
  readonly posix: VerifiedInstallCommand
  readonly powershell: VerifiedInstallCommand | null
}

export interface UseWorkspaceEnrollmentOptions {
  readonly identity: WorkspaceIdentity
  readonly canManageTenant: boolean
  readonly formatError: (error: unknown) => string
  readonly onRegistered: () => void
  readonly onAccessLost: () => void
}

export function useWorkspaceEnrollment({
  identity,
  canManageTenant,
  formatError,
  onRegistered,
  onAccessLost,
}: UseWorkspaceEnrollmentOptions) {
  const queryClient = useQueryClient()

  // Keep the single-use enrollment token strictly inside a ref so it is never serialized
  // into React state, rendered into the DOM, or captured by dev tools / session replay.
  const secretTokenRef = useRef<string | null>(null)
  const issuedMetaRef = useRef<IssuedMetadata | null>(null)
  const generationRef = useRef(0)
  const identityInvalidatedRef = useRef(false)
  const canManageTenantRef = useRef(canManageTenant)
  const copyingRef = useRef(false)

  const issueControllerRef = useRef<AbortController | null>(null)
  const copyControllerRef = useRef<AbortController | null>(null)
  const pollControllerRef = useRef<AbortController | null>(null)
  const pollTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null)
  const expiryTimerRef = useRef<ReturnType<typeof setTimeout> | null>(null)

  const [issued, setIssued] = useState<IssuedMetadata | null>(null)
  const [status, setStatus] = useState<GetConnectStatusResponse | null>(null)
  const [secretAvailable, setSecretAvailable] = useState(false)
  const [copiedKind, setCopiedKind] = useState<CopyKind | null>(null)
  const [expiredLocally, setExpiredLocally] = useState(false)
  const [generating, setGenerating] = useState(false)
  const [copying, setCopying] = useState(false)
  const [errorText, setErrorText] = useState<string | null>(null)
  const [issueError, setIssueError] = useState<EnrollmentIssueKind | null>(null)

  const clearTimers = useCallback(() => {
    if (pollTimerRef.current !== null) {
      clearTimeout(pollTimerRef.current)
      pollTimerRef.current = null
    }
    if (expiryTimerRef.current !== null) {
      clearTimeout(expiryTimerRef.current)
      expiryTimerRef.current = null
    }
  }, [])

  const abortRequests = useCallback(() => {
    issueControllerRef.current?.abort()
    issueControllerRef.current = null
    copyControllerRef.current?.abort()
    copyControllerRef.current = null
    pollControllerRef.current?.abort()
    pollControllerRef.current = null
  }, [])

  const disposeRefs = useCallback(() => {
    generationRef.current += 1
    secretTokenRef.current = null
    issuedMetaRef.current = null
    copyingRef.current = false
    clearTimers()
    abortRequests()
  }, [abortRequests, clearTimers])

  const invalidateAll = useCallback(() => {
    disposeRefs()
    setIssued(null)
    setStatus(null)
    setSecretAvailable(false)
    setCopiedKind(null)
    setExpiredLocally(false)
    setGenerating(false)
    setCopying(false)
    setErrorText(null)
    setIssueError(null)
  }, [disposeRefs])

  const expireLocally = useCallback((gen: number) => {
    if (generationRef.current !== gen) return
    secretTokenRef.current = null
    if (expiryTimerRef.current !== null) {
      clearTimeout(expiryTimerRef.current)
      expiryTimerRef.current = null
    }
    pollControllerRef.current?.abort()
    pollControllerRef.current = null
    if (pollTimerRef.current !== null) {
      clearTimeout(pollTimerRef.current)
      pollTimerRef.current = null
    }
    setSecretAvailable(false)
    setExpiredLocally(true)
  }, [])

  const isActiveGeneration = useCallback(
    (gen: number) =>
      !identityInvalidatedRef.current
      && generationRef.current === gen
      && isCurrentWorkspaceIdentity(identity, queryClient),
    [identity, queryClient],
  )

  useEffect(() => {
    canManageTenantRef.current = canManageTenant
    if (!canManageTenant && issuedMetaRef.current?.ownerScope === 'tenant') {
      queueMicrotask(() => {
        if (!canManageTenantRef.current && issuedMetaRef.current?.ownerScope === 'tenant') {
          invalidateAll()
        }
      })
    }
  }, [canManageTenant, invalidateAll])

  // Synchronously fence against tenant/user switches (including A -> B -> A in a single render batch).
  useEffect(() => {
    identityInvalidatedRef.current = !isCurrentWorkspaceIdentity(identity, queryClient)
    const unsubscribe = subscribeWorkspaceIdentityChange(
      identity,
      () => {
        identityInvalidatedRef.current = true
        invalidateAll()
      },
      queryClient,
    )
    return () => {
      unsubscribe()
      disposeRefs()
    }
  }, [disposeRefs, identity, invalidateAll, queryClient])

  useEffect(() => {
    if (typeof window === 'undefined') return undefined
    const onPageHide = () => {
      invalidateAll()
    }
    const checkClockExpiry = () => {
      const meta = issuedMetaRef.current
      if (!meta) return
      if (Date.now() >= meta.expiresAtMs) {
        expireLocally(generationRef.current)
      }
    }
    const onVisibilityChange = () => {
      if (document.visibilityState === 'visible') {
        checkClockExpiry()
      }
    }
    window.addEventListener('pagehide', onPageHide)
    window.addEventListener('focus', checkClockExpiry)
    document.addEventListener('visibilitychange', onVisibilityChange)
    return () => {
      window.removeEventListener('pagehide', onPageHide)
      window.removeEventListener('focus', checkClockExpiry)
      document.removeEventListener('visibilitychange', onVisibilityChange)
    }
  }, [expireLocally, invalidateAll])

  const activeEnrollmentId = issued?.enrollmentId ?? ''
  const expiresAtMs = issued?.expiresAtMs ?? null
  const currentStatus = expiredLocally
    ? ConnectTokenStatus.EXPIRED
    : (status?.status ?? ConnectTokenStatus.PENDING)
  const shouldPoll =
    !generating
    && !copying
    && currentStatus === ConnectTokenStatus.PENDING
    && Boolean(activeEnrollmentId)

  useEffect(() => {
    if (expiresAtMs === null || currentStatus !== ConnectTokenStatus.PENDING) return undefined
    const gen = generationRef.current
    const remainingMs = expiresAtMs - Date.now()
    if (remainingMs <= 0) {
      const immediate = setTimeout(() => expireLocally(gen), 0)
      expiryTimerRef.current = immediate
      return () => {
        clearTimeout(immediate)
        if (expiryTimerRef.current === immediate) expiryTimerRef.current = null
      }
    }
    const timer = setTimeout(() => expireLocally(gen), remainingMs)
    expiryTimerRef.current = timer
    return () => {
      clearTimeout(timer)
      if (expiryTimerRef.current === timer) expiryTimerRef.current = null
    }
  }, [currentStatus, expireLocally, expiresAtMs])

  useEffect(() => {
    if (!shouldPoll || !activeEnrollmentId) return undefined
    let cancelled = false
    const gen = generationRef.current

    const poll = async () => {
      if (cancelled || copyingRef.current || !isActiveGeneration(gen)) return
      const meta = issuedMetaRef.current
      if (!meta || meta.enrollmentId !== activeEnrollmentId) return
      if (Date.now() >= meta.expiresAtMs) {
        expireLocally(gen)
        return
      }
      const controller = new AbortController()
      pollControllerRef.current = controller
      try {
        const next = await workspacePairingClient.getConnectStatus(
          { enrollmentId: activeEnrollmentId },
          workspaceCallOptions(identity, controller.signal),
        )
        if (cancelled || controller.signal.aborted || !isActiveGeneration(gen)) return
        if (next.enrollmentId !== activeEnrollmentId) return
        if (next.status === ConnectTokenStatus.REDEEMED) {
          secretTokenRef.current = null
          issuedMetaRef.current = null
          setSecretAvailable(false)
          setIssued(null)
          setIssueError(null)
          if (!next.workspaceId) {
            onAccessLost()
          } else {
            setStatus(next)
            onRegistered()
          }
          return
        }
        const nextExpiresMs = parseTimestampMs(next.expiresAt)
        if (
          next.status === ConnectTokenStatus.EXPIRED
          || Date.now() >= meta.expiresAtMs
          || (nextExpiresMs !== null && nextExpiresMs <= Date.now())
        ) {
          secretTokenRef.current = null
          setSecretAvailable(false)
          setExpiredLocally(true)
          setStatus(next.status === ConnectTokenStatus.EXPIRED ? next : null)
          return
        }
      } catch (error) {
        if (cancelled || controller.signal.aborted || !isActiveGeneration(gen)) return
        const api = parseApiError(error)
        if (isWorkspaceAccessLost(api) && api.kind !== 'not_found') {
          invalidateAll()
          onAccessLost()
          return
        }
      } finally {
        if (pollControllerRef.current === controller) {
          pollControllerRef.current = null
        }
      }
      if (!cancelled && isActiveGeneration(gen) && !copyingRef.current) {
        pollTimerRef.current = setTimeout(() => void poll(), CONNECT_STATUS_POLL_MS)
      }
    }

    pollTimerRef.current = setTimeout(() => void poll(), CONNECT_STATUS_POLL_MS)
    return () => {
      cancelled = true
      if (pollTimerRef.current !== null) {
        clearTimeout(pollTimerRef.current)
        pollTimerRef.current = null
      }
      pollControllerRef.current?.abort()
      pollControllerRef.current = null
    }
  }, [
    activeEnrollmentId,
    expireLocally,
    identity,
    invalidateAll,
    isActiveGeneration,
    onAccessLost,
    onRegistered,
    shouldPoll,
  ])

  const generateCode = useCallback(
    async (requestedName: string, requestedWorkdir: string, requestedScope: ConnectScope) => {
      if (identityInvalidatedRef.current || !isCurrentWorkspaceIdentity(identity, queryClient)) return
      const checkedName = validateOptionalWorkspaceName(requestedName)
      const checkedWorkdir = validateOptionalWorkdir(requestedWorkdir)
      if (checkedName.invalid || checkedWorkdir.invalid) return
      if (requestedScope === 'tenant' && !canManageTenantRef.current) return

      const serverOrigin = resolveConnectOrigin()
      if (!serverOrigin) {
        invalidateAll()
        setIssueError('invalid_response')
        return
      }

      invalidateAll()
      const gen = generationRef.current
      const controller = new AbortController()
      issueControllerRef.current = controller
      setGenerating(true)
      try {
        const protoScope =
          requestedScope === 'tenant' ? WorkspaceOwnerScope.TENANT : WorkspaceOwnerScope.USER
        const response = await workspacePairingClient.createConnectToken(
          {
            name: checkedName.value,
            workdir: checkedWorkdir.value,
            serverOrigin,
            ownerScope: protoScope,
          },
          workspaceCallOptions(identity, controller.signal),
        )
        if (controller.signal.aborted || !isActiveGeneration(gen)) return
        if (requestedScope === 'tenant' && !canManageTenantRef.current) {
          invalidateAll()
          return
        }

        const parsedExpiresMs = parseTimestampMs(response.expiresAt)
        const responseOrigin = normalizeStrictConnectOrigin(response.serverOrigin || serverOrigin)
        const responseScopeMatches =
          requestedScope === 'tenant'
            ? response.ownerScope === WorkspaceOwnerScope.TENANT
            : response.ownerScope === WorkspaceOwnerScope.USER
              || response.ownerScope === WorkspaceOwnerScope.UNSPECIFIED
        const verifiedPosix = verifyInstallCommand(response.command, {
          platform: 'posix',
          serverOrigin,
          ownerScope: requestedScope,
          workdir: checkedWorkdir.value,
        })
        const verifiedPowerShell = response.powershellCommand
          ? verifyInstallCommand(response.powershellCommand, {
              platform: 'powershell',
              serverOrigin,
              ownerScope: requestedScope,
              workdir: checkedWorkdir.value,
            })
          : null

        if (
          !response.enrollmentId
          || !response.expiresAt
          || parsedExpiresMs === null
          || parsedExpiresMs <= Date.now()
          || !responseScopeMatches
          || responseOrigin !== serverOrigin
          || !isEnrollmentCode(response.token)
          || !verifiedPosix
        ) {
          secretTokenRef.current = null
          issuedMetaRef.current = null
          setIssueError('invalid_response')
          return
        }

        const meta: IssuedMetadata = {
          enrollmentId: response.enrollmentId,
          expiresAt: response.expiresAt,
          expiresAtMs: parsedExpiresMs,
          ownerScope: requestedScope,
          serverOrigin,
          posix: verifiedPosix,
          powershell: verifiedPowerShell,
        }
        secretTokenRef.current = response.token
        issuedMetaRef.current = meta
        setIssued(meta)
        setSecretAvailable(true)
        setCopiedKind(null)
        setExpiredLocally(false)
        setStatus(null)
        setErrorText(null)
        setIssueError(null)
      } catch (error) {
        if (controller.signal.aborted || !isActiveGeneration(gen)) return
        const api = parseApiError(error)
        if (isWorkspaceAccessLost(api) && api.kind !== 'not_found') {
          invalidateAll()
          onAccessLost()
          return
        }
        setErrorText(formatError(error))
      } finally {
        if (issueControllerRef.current === controller) {
          issueControllerRef.current = null
        }
        if (isActiveGeneration(gen)) {
          setGenerating(false)
        }
      }
    },
    [formatError, identity, invalidateAll, isActiveGeneration, onAccessLost, queryClient],
  )

  const copyEnrollment = useCallback(
    async (kind: CopyKind, platform: ConnectPlatform) => {
      const gen = generationRef.current
      const meta = issuedMetaRef.current
      const token = secretTokenRef.current
      if (copyingRef.current || !meta || !token || !isActiveGeneration(gen)) return
      if (meta.ownerScope === 'tenant' && !canManageTenantRef.current) {
        invalidateAll()
        return
      }
      if (Date.now() >= meta.expiresAtMs) {
        expireLocally(gen)
        setIssueError('code_unavailable')
        return
      }
      if (kind === 'setup-command' && (platform !== 'posix' || !meta.posix.supportsSetupPipe)) {
        return
      }

      copyingRef.current = true
      setCopying(true)
      setErrorText(null)
      setIssueError(null)

      pollControllerRef.current?.abort()
      pollControllerRef.current = null
      if (pollTimerRef.current !== null) {
        clearTimeout(pollTimerRef.current)
        pollTimerRef.current = null
      }

      const controller = new AbortController()
      copyControllerRef.current = controller
      let terminalStateHandled = false
      let preflightUnavailable = false

      const produce = async (): Promise<string> => {
        if (
          controller.signal.aborted
          || !isActiveGeneration(gen)
          || issuedMetaRef.current !== meta
          || secretTokenRef.current !== token
          || (meta.ownerScope === 'tenant' && !canManageTenantRef.current)
        ) {
          throw new Error('stale_attempt')
        }
        if (Date.now() >= meta.expiresAtMs) {
          terminalStateHandled = true
          expireLocally(gen)
          setIssueError('code_unavailable')
          throw new Error('expired')
        }

        let next: GetConnectStatusResponse
        try {
          next = await workspacePairingClient.getConnectStatus(
            { enrollmentId: meta.enrollmentId },
            workspaceCallOptions(identity, controller.signal),
          )
        } catch (error) {
          if (!controller.signal.aborted && isActiveGeneration(gen)) {
            const api = parseApiError(error)
            if (isWorkspaceAccessLost(api) && api.kind !== 'not_found') {
              terminalStateHandled = true
              invalidateAll()
              onAccessLost()
            } else {
              preflightUnavailable = true
            }
          }
          throw new Error('preflight_failed', { cause: error })
        }

        if (
          controller.signal.aborted
          || !isActiveGeneration(gen)
          || issuedMetaRef.current !== meta
          || secretTokenRef.current !== token
          || (meta.ownerScope === 'tenant' && !canManageTenantRef.current)
        ) {
          throw new Error('stale_attempt')
        }

        if (next.enrollmentId !== meta.enrollmentId) {
          preflightUnavailable = true
          throw new Error('enrollment_mismatch')
        }
        if (next.status === ConnectTokenStatus.REDEEMED) {
          terminalStateHandled = true
          secretTokenRef.current = null
          issuedMetaRef.current = null
          setSecretAvailable(false)
          setIssued(null)
          setIssueError(null)
          if (!next.workspaceId) {
            onAccessLost()
          } else {
            setStatus(next)
            onRegistered()
          }
          throw new Error('already_redeemed')
        }
        const nextExpiresMs = parseTimestampMs(next.expiresAt)
        if (
          next.status === ConnectTokenStatus.EXPIRED
          || Date.now() >= meta.expiresAtMs
          || (nextExpiresMs !== null && nextExpiresMs <= Date.now())
        ) {
          terminalStateHandled = true
          secretTokenRef.current = null
          setSecretAvailable(false)
          setExpiredLocally(true)
          setStatus(next.status === ConnectTokenStatus.EXPIRED ? next : null)
          setIssueError('code_unavailable')
          throw new Error('expired')
        }
        if (next.status !== ConnectTokenStatus.PENDING) {
          preflightUnavailable = true
          throw new Error('unexpected_status')
        }

        if (kind === 'setup-command') {
          const composed = buildPrivateSetupCommand(meta.posix, token)
          if (!composed) {
            preflightUnavailable = true
            throw new Error('compose_failed')
          }
          return composed
        }
        if (!isEnrollmentCode(token)) {
          preflightUnavailable = true
          throw new Error('invalid_token')
        }
        return token
      }

      const result = await writePrivateClipboard(produce, controller.signal)
      if (copyControllerRef.current === controller) {
        copyControllerRef.current = null
      }
      copyingRef.current = false

      if (!isActiveGeneration(gen)) {
        if (secretTokenRef.current === token) {
          secretTokenRef.current = null
        }
        return
      }
      setCopying(false)
      if (terminalStateHandled) return

      // Wipe the in-memory secret after any delivery attempt (at-most-once delivery per issuance).
      secretTokenRef.current = null
      setSecretAvailable(false)

      if (result === 'copied') {
        setCopiedKind(kind)
        setIssueError(null)
      } else if (result === 'unavailable') {
        setIssueError('clipboard_unavailable')
      } else if (result === 'failed') {
        setIssueError(preflightUnavailable ? 'code_unavailable' : 'copy_failed')
      }
    },
    [expireLocally, identity, invalidateAll, isActiveGeneration, onAccessLost, onRegistered],
  )

  return {
    issued,
    status,
    currentStatus,
    secretAvailable,
    copiedKind,
    generating,
    copying,
    errorText,
    issueError,
    invalidateAll,
    generateCode,
    copyEnrollment,
  }
}
