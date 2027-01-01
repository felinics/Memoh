import {
  parseApiError,
  PortalEnrollmentDecision as Decision,
  PortalEnrollmentState as State,
  PortalSessionMode,
  WorkspaceLifecycle,
  WorkspaceOwnerScope as Scope,
  type CreatePortalEnrollmentResponse,
  type PortalEnrollmentProjection as Projection,
} from '@memoh/api-sdk'
import { useQueryClient, type QueryClient } from '@tanstack/react-query'
import { useLayoutEffect, useRef, useState } from 'react'
import {
  buildPrivateSetupCommand,
  isCurrentWorkspaceIdentity,
  isEnrollmentCode,
  isWorkspaceAccessLost,
  parseTimestampMs,
  resolveConnectOrigin,
  subscribeWorkspaceIdentityChange,
  validateOptionalWorkdir,
  validateOptionalWorkspaceName,
  verifyInstallCommand,
  workspaceCallOptions,
  workspaceConnectionState,
  writePrivateClipboard,
  type ConnectPlatform,
  type ConnectScope,
  type VerifiedInstallCommand,
  type WorkspaceIdentity,
} from '@/data'
import { workspaceClient, workspacePairingClient as pairing } from '@/data/v2'
import { safeSessionGet, safeSessionRemove, safeSessionSet } from '@/infra/tab-storage'

export const PORTAL_HANDLE = 'memoh:v15:portal-enrollment'
const POLL_MS = 2_000
const enrollmentIdPattern = /^wen_[a-zA-Z0-9]+$/

type CopyKind = 'setup-command' | 'code-only'
export type EnrollmentIssueKind =
  | 'code_unavailable' | 'copy_failed' | 'clipboard_unavailable' | 'invalid_response'
  | 'maintenance' | 'checking' | 'conflict' | 'failed'

interface Options {
  identity: WorkspaceIdentity
  canManageTenant: boolean
  onRegistered: () => void
  onAccessLost: () => void
  onInvalidated: () => void
  onRestore: () => void
}

interface Issued {
  expiresAt: NonNullable<CreatePortalEnrollmentResponse['exchangeExpiresAt']>
  expiresAtMs: number
  posix: VerifiedInstallCommand
  powershell: VerifiedInstallCommand
}

interface EnrollmentView {
  activeEnrollment: string | null
  ownerScope: Scope
  currentStatus: State
  issued: Issued | null
  copyEligible: boolean
  copiedKind: CopyKind | null
  approvalProjection: Projection | null
  connectionObservation: { workspaceId: string; online: boolean; onlineAt?: number } | null
  busy: 'generate' | 'copy' | 'decide' | null
  issueError: EnrollmentIssueKind | null
}

const empty: EnrollmentView = {
  activeEnrollment: null, ownerScope: Scope.UNSPECIFIED, currentStatus: State.UNSPECIFIED, issued: null,
  copyEligible: false, copiedKind: null, approvalProjection: null, connectionObservation: null,
  busy: null, issueError: null,
}

export function clearPortalHandle() {
  safeSessionRemove(PORTAL_HANDLE)
}

function readHandle(identity: WorkspaceIdentity): string | null {
  const raw = safeSessionGet(PORTAL_HANDLE)
  if (!raw) return null
  try {
    const handle = JSON.parse(raw)
    if (handle?.actorId === identity.userId && handle.tenantId === identity.tenantId
      && typeof handle.enrollmentId === 'string' && enrollmentIdPattern.test(handle.enrollmentId)
      && Object.keys(handle).length === 3) return handle.enrollmentId
  } catch {
    // A damaged tab entry cannot identify a transaction.
  }
  clearPortalHandle()
  return null
}

function verifyIssue(response: CreatePortalEnrollmentResponse, ownerScope: ConnectScope, workdir: string): Issued | null {
  const { exchangeExpiresAt: expiresAt, installTarget, enrollmentId } = response
  const expiresAtMs = parseTimestampMs(expiresAt)
  const serverOrigin = resolveConnectOrigin()
  if (!serverOrigin || !installTarget || !expiresAt || !expiresAtMs || expiresAtMs <= Date.now()
    || !enrollmentIdPattern.test(enrollmentId) || !isEnrollmentCode(response.token)
    || response.protocolVersion !== 'portal_v1') return null
  const intent = { serverOrigin, ownerScope, workdir, installTarget }
  const posix = verifyInstallCommand(response.commandPosix, { ...intent, platform: 'posix' })
  const powershell = verifyInstallCommand(response.commandPowershell, { ...intent, platform: 'powershell' })
  return posix && powershell ? { expiresAt, expiresAtMs, posix, powershell } : null
}

// The page owns one in-memory transaction. Neither the command nor device assertions
// enter the query/mutation cache, and the single-use token never enters React state.
function startEnrollment(identity: WorkspaceIdentity, client: QueryClient, options: () => Options,
  render: (view: EnrollmentView) => void) {
  let view = empty
  let token = ''
  let issuance: AbortController | undefined
  let restoring = false
  let stopped = false
  let request: AbortController | undefined
  let timer: ReturnType<typeof setTimeout> | undefined
  let deadline: ReturnType<typeof setTimeout> | undefined
  let revision = -1n

  function update(change: Partial<EnrollmentView>) {
    view = { ...view, ...change }
    render(view)
  }

  function clearPrivateData() {
    clearTimeout(deadline)
    token = ''
  }

  function reset(forget = true, keepIssuance = false) {
    clearTimeout(timer)
    request?.abort()
    request = undefined
    clearPrivateData()
    restoring = false
    if (!keepIssuance) {
      issuance?.abort()
      issuance = undefined
    }
    revision = -1n
    if (forget) clearPortalHandle()
    update({ ...empty, busy: issuance ? 'generate' : null })
  }

  function current(signal?: AbortSignal) {
    return !stopped && !signal?.aborted && isCurrentWorkspaceIdentity(identity, client)
  }

  function accessLost() {
    reset()
    options().onAccessLost()
  }

  function checkDeadline() {
    if (!current()) return
    if (view.issued && Date.now() >= view.issued.expiresAtMs) {
      clearPrivateData()
      update({ copyEligible: false })
    }
    const approval = view.approvalProjection
    if (approval && Date.now() >= (parseTimestampMs(approval.approvalExpiresAt) ?? 0)) {
      update({ approvalProjection: null })
    }
  }

  function consume(p: Projection | undefined) {
    if (!p || p.enrollmentId !== view.activeEnrollment || p.tenantId !== identity.tenantId
      || (view.ownerScope !== Scope.UNSPECIFIED && view.ownerScope !== p.ownerScope)
      || (p.ownerScope !== Scope.USER && p.ownerScope !== Scope.TENANT)
      || (p.ownerScope === Scope.TENANT && !options().canManageTenant)) {
      accessLost()
      return
    }
    if (p.revision < revision) return
    revision = p.revision
    const currentStatus = p.state
    if (currentStatus === State.ISSUED) {
      if (view.currentStatus !== State.ISSUED) update({ currentStatus, ownerScope: p.ownerScope })
      const expires = parseTimestampMs(p.exchangeExpiresAt)
      if (!expires || Date.now() >= expires) {
        clearPrivateData()
        update({ copyEligible: false })
      }
      return
    }
    clearPrivateData()
    if (currentStatus === State.AWAITING_APPROVAL || currentStatus === State.APPROVED
      || currentStatus === State.CLAIMED_BOUND) {
      // A redeemed request can no longer be replaced by issuing a new code.
      issuance?.abort()
      issuance = undefined
      const activeEnrollment = p.enrollmentId
      const remaining = (parseTimestampMs(p.approvalExpiresAt) ?? 0) - Date.now()
      const awaiting = currentStatus === State.AWAITING_APPROVAL && remaining > 0
      const valid = Boolean(p.attemptId && p.reservedWorkspaceId && p.workdir && p.hostname && p.deviceName
        && p.platform && p.arch && p.clientVersion && p.workspaceDisplayName && p.initiatorDisplay && p.tenantName
        && (p.sessionMode === PortalSessionMode.NEW_SESSION || p.sessionMode === PortalSessionMode.REUSE_SESSION)
        && /^[0-9A-HJKMNP-TV-Z]{4}-[0-9A-HJKMNP-TV-Z]{4}$/.test(p.verificationFingerprint))
      update({ ...empty, currentStatus, ownerScope: p.ownerScope, activeEnrollment,
        busy: view.busy === 'generate' ? null : view.busy, approvalProjection: awaiting && valid ? p : null,
        issueError: awaiting && !valid ? 'invalid_response' : null })
      if (awaiting) deadline = setTimeout(checkDeadline, remaining)
      if (restoring) options().onRestore()
      restoring = false
      return
    }
    const wasRestoring = restoring
    // The server may cancel the old code before the new issuance response arrives.
    reset(true, [State.CANCELED, State.EXPIRED, State.DENIED].includes(currentStatus))
    if (wasRestoring) return
    if (currentStatus === State.COMPLETE && p.workspaceId
      && (!p.reservedWorkspaceId || p.reservedWorkspaceId === p.workspaceId)) {
      update({ currentStatus, connectionObservation: { workspaceId: p.workspaceId, online: false } })
      void poll()
    } else if ([State.CANCELED, State.DENIED, State.EXPIRED, State.CONFIRM_EXPIRED].includes(currentStatus)) {
      update({ currentStatus })
    } else {
      update({ issueError: 'invalid_response' })
    }
  }

  function handleError(error: unknown, creating = false) {
    const api = parseApiError(error)
    if (api.code === 'rpc.unimplemented' || api.code === 'unimplemented' || api.status === 501
      || api.code === 'workspace.client_upgrade_required'
      || (api.kind === 'not_found' && api.code === 'internal_error')
      || (creating && (api.kind === 'not_found' || api.kind === 'failed_precondition'
        || api.kind === 'dependency' || api.status === 503))) {
      if (!view.activeEnrollment) reset()
      update({ issueError: 'maintenance' })
    } else if (isWorkspaceAccessLost(api)) {
      accessLost()
    } else {
      update({ issueError: creating ? 'failed' : 'checking' })
    }
  }

  async function read(signal: AbortSignal) {
    const enrollmentId = view.activeEnrollment
    if (!enrollmentId) return false
    try {
      const result = await pairing.getPortalEnrollment({ enrollmentId }, workspaceCallOptions(identity, signal))
      if (!current(signal)) return false
      if (view.issueError === 'checking') update({ issueError: null })
      consume(result.projection)
      return true
    } catch (error) {
      if (current(signal)) handleError(error)
      return false
    }
  }

  // A foreground action supersedes a pending read, never another write.
  function begin(busy: EnrollmentView['busy']) {
    clearTimeout(timer)
    request?.abort()
    request = new AbortController()
    if (busy) update({ busy, issueError: null })
    return request.signal
  }

  function finish(signal: AbortSignal) {
    if (!current(signal)) return
    // A clipboard host can reject a write before it awaits the preflight.
    // Fence that read before accepting a new action.
    if (view.busy === 'copy' && request?.signal === signal) request.abort()
    request = undefined
    if (view.busy && view.busy !== 'generate') update({ busy: null })
    if (view.activeEnrollment || view.connectionObservation?.online === false) {
      timer = setTimeout(() => void poll(), POLL_MS)
    }
  }

  async function poll() {
    if (!current() || (view.busy && view.busy !== 'generate')) return
    const signal = begin(null)
    const observation = view.connectionObservation
    try {
      if (!observation) {
        return await read(signal)
      }
      const { workspaceId } = observation
      const { workspace } = await workspaceClient.getWorkspace({ workspaceId }, workspaceCallOptions(identity, signal))
      if (!current(signal)) return
      if (workspace?.id === workspaceId && workspace.lifecycle === WorkspaceLifecycle.REGISTERED
        && workspaceConnectionState(workspace) === 'online') {
        update({ connectionObservation: { workspaceId, online: true, onlineAt: Date.now() }, issueError: null })
        options().onRegistered()
      }
    } catch (error) {
      if (current(signal)) handleError(error)
    } finally {
      finish(signal)
    }
  }

  async function generateCode(name: string, directory: string, owner: ConnectScope) {
    const display = validateOptionalWorkspaceName(name)
    const workdir = validateOptionalWorkdir(directory)
    if (!current() || view.busy || display.invalid || workdir.invalid || restoring
      || (view.activeEnrollment && view.currentStatus !== State.ISSUED)
      || (owner === 'tenant' && !options().canManageTenant)) return
    const ownerScope = owner === 'tenant' ? Scope.TENANT : Scope.USER
    if (view.issued && ownerScope !== view.ownerScope) return
    // Keep the old poll, deadline and handle alive until the replacement is verified.
    const previous = view.activeEnrollment
    issuance = new AbortController()
    const { signal } = issuance
    let rechecked = false
    update({ busy: 'generate', issueError: null })
    try {
      const response = await pairing.createPortalEnrollment({
        displayName: display.value, workdir: workdir.value, ownerScope,
      }, workspaceCallOptions(identity, signal))
      if (!current(signal)) return
      const issued = verifyIssue(response, owner, workdir.value)
      if (!issued) {
        update({ issueError: 'invalid_response' })
        return
      }
      const { enrollmentId } = response
      if (previous && view.activeEnrollment === previous) {
        // Issuance only supersedes unredeemed codes. A read started before the
        // write committed cannot tell us whether the terminal won the race.
        rechecked = true
        const verified = await poll()
        if (!verified || !current(signal) || (ownerScope === Scope.TENANT && !options().canManageTenant)) {
          // The old transaction advanced (consume fenced this issuance), or
          // its outcome is unknown. Never publish the unused replacement.
          if (current() && enrollmentId !== previous) {
            void pairing.cancelPortalEnrollment({ enrollmentId }, workspaceCallOptions(identity))
              .catch(() => undefined)
          }
          return
        }
      }
      if (ownerScope === Scope.TENANT && !options().canManageTenant) {
        accessLost()
        return
      }
      issuance = undefined
      reset(false)
      safeSessionSet(PORTAL_HANDLE, JSON.stringify({ enrollmentId, tenantId: identity.tenantId, actorId: identity.userId }))
      token = response.token
      deadline = setTimeout(checkDeadline, issued.expiresAtMs - Date.now())
      update({ issued, ownerScope, activeEnrollment: enrollmentId, copyEligible: true, currentStatus: State.ISSUED })
      timer = setTimeout(() => void poll(), POLL_MS)
    } catch (error) {
      if (current(signal)) handleError(error, true)
    } finally {
      if (current(signal) && issuance?.signal === signal) {
        if (!rechecked && previous && view.activeEnrollment === previous) await poll()
        if (current(signal) && issuance?.signal === signal) {
          issuance = undefined
          update({ busy: null })
        }
      }
    }
  }

  async function copyEnrollment(kind: CopyKind, platform: ConnectPlatform) {
    checkDeadline()
    if (!current() || view.busy || !view.copyEligible || !view.issued || !token
      || (kind === 'setup-command' && platform !== 'posix')) return
    const signal = begin('copy')
    const result = await writePrivateClipboard(async () => {
      if (!await read(signal) || !current(signal)) return ''
      checkDeadline()
      if (!view.copyEligible || !view.issued || !token) return ''
      const value = kind === 'code-only' ? token : buildPrivateSetupCommand(view.issued.posix, token)
      token = ''
      return value ?? ''
    }, signal)
    if (!current(signal)) return
    if (view.issued) {
      token = ''
      update({ copyEligible: false, copiedKind: result === 'copied' ? kind : null,
        issueError: result === 'copied' ? null : result === 'unavailable' ? 'clipboard_unavailable'
          : view.copyEligible ? 'copy_failed' : 'code_unavailable' })
    }
    finish(signal)
  }

  async function decide(decision: Decision.APPROVE | Decision.DENY | 'cancel', displayed: Projection | null) {
    checkDeadline()
    const { activeEnrollment: enrollmentId, approvalProjection: p, currentStatus } = view
    if (!current() || view.busy || !enrollmentId || view.issueError === 'checking' || restoring) return
    if (decision === 'cancel') {
      if (![State.ISSUED, State.AWAITING_APPROVAL, State.APPROVED].includes(currentStatus)) return
    } else if (!p || !displayed || p.enrollmentId !== displayed.enrollmentId || p.revision !== displayed.revision
      || p.attemptId !== displayed.attemptId || p.reservedWorkspaceId !== displayed.reservedWorkspaceId
      || p.ownerScope !== displayed.ownerScope) return
    const signal = begin('decide')
    const call = workspaceCallOptions(identity, signal)
    try {
      // Cancel is scoped to the enrollment by the wire contract; only decisions take a snapshot.
      const response = decision === 'cancel'
        ? await pairing.cancelPortalEnrollment({ enrollmentId }, call)
        : await pairing.decidePortalEnrollment({
            enrollmentId, attemptId: p!.attemptId, reservedWorkspaceId: p!.reservedWorkspaceId,
            ownerScope: p!.ownerScope, revision: p!.revision, decision,
          }, call)
      if (!current(signal)) return
      if (!response.projection) throw new Error('missing_projection')
      consume(response.projection)
    } catch (error) {
      if (!current(signal)) return
      if (isWorkspaceAccessLost(parseApiError(error))) handleError(error)
      else {
        update({ issueError: 'checking' })
        if (await read(signal) && current(signal) && view.currentStatus === currentStatus) {
          update({ issueError: 'conflict' })
        }
      }
    } finally {
      finish(signal)
    }
  }

  function restore() {
    if (!current() || view.activeEnrollment || view.busy) return
    const activeEnrollment = readHandle(identity)
    if (!activeEnrollment) return
    restoring = true
    update({ activeEnrollment })
    void poll()
  }
  const unsubscribe = subscribeWorkspaceIdentityChange(identity, () => {
    stopped = true
    reset()
    options().onInvalidated()
  }, client)
  const hide = () => reset(false)
  window.addEventListener('pagehide', hide)
  window.addEventListener('pageshow', restore)
  window.addEventListener('focus', checkDeadline)
  document.addEventListener('visibilitychange', checkDeadline)
  restore()
  return {
    generateCode, copyEnrollment, decide,
    show() {
      restoring = false
    },
    checkPermissions() {
      if (view.ownerScope === Scope.TENANT && !options().canManageTenant) accessLost()
    },
    dismiss() {
      token = ''
      if (!view.activeEnrollment) reset()
      else {
        restoring = view.currentStatus === State.ISSUED || view.currentStatus === State.UNSPECIFIED
        update({ copyEligible: false, issued: null, approvalProjection: null })
      }
    },
    dispose() {
      stopped = true
      unsubscribe()
      window.removeEventListener('pagehide', hide)
      window.removeEventListener('pageshow', restore)
      window.removeEventListener('focus', checkDeadline)
      document.removeEventListener('visibilitychange', checkDeadline)
      reset(false)
    },
  }
}

export function useWorkspaceEnrollment(options: Options) {
  const client = useQueryClient()
  const [view, setView] = useState(empty)
  const latest = useRef(options)
  const session = useRef<ReturnType<typeof startEnrollment> | null>(null)
  const { userId, tenantId, teamSlot, authVersion } = options.identity
  useLayoutEffect(() => {
    latest.current = options
    session.current?.checkPermissions()
  })
  useLayoutEffect(() => {
    const enrollment = startEnrollment({ userId, tenantId, teamSlot, authVersion }, client, () => latest.current, setView)
    session.current = enrollment
    return () => {
      session.current = null
      enrollment.dispose()
    }
  }, [authVersion, client, teamSlot, tenantId, userId])
  return {
    ...view,
    generateCode: (name: string, dir: string, scope: ConnectScope) => session.current?.generateCode(name, dir, scope),
    copyEnrollment: (kind: CopyKind, platform: ConnectPlatform) => session.current?.copyEnrollment(kind, platform),
    decide: (decision: Decision.APPROVE | Decision.DENY | 'cancel') => session.current?.decide(decision, view.approvalProjection),
    dismiss: () => session.current?.dismiss(),
    show: () => session.current?.show(),
  }
}
