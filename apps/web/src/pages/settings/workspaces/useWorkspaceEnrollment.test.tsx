// @vitest-environment happy-dom
import { create } from '@bufbuild/protobuf'
import {
  CancelPortalEnrollmentResponseSchema,
  CreatePortalEnrollmentResponseSchema,
  DecidePortalEnrollmentResponseSchema,
  PortalEnrollmentDecision as Decision,
  PortalEnrollmentState as State,
  WorkspaceOwnerScope as Scope,
  type CreatePortalEnrollmentResponse,
} from '@memoh/api-sdk'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act } from 'react'
import { createRoot } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { authKeys, getAuthRequestVersion, setCurrentTeamId, setupApiClient } from '@/data'
import { workspacePairingClient as pairing } from '@/data/v2'
import { safeSessionGet, safeSessionRemove, safeSessionSet } from '@/infra/tab-storage'
import { handle, snapshot, timestamp, workdir } from './portalFixtures'
import { PORTAL_HANDLE, useWorkspaceEnrollment } from './useWorkspaceEnrollment'

vi.mock('@/data/v2', async (importOriginal) => ({
  ...await importOriginal<object>(),
  workspacePairingClient: {
    createPortalEnrollment: vi.fn(), getPortalEnrollment: vi.fn(),
    decidePortalEnrollment: vi.fn(), cancelPortalEnrollment: vi.fn(),
  },
}))

let client: QueryClient
let root: ReturnType<typeof createRoot>
let hook: ReturnType<typeof useWorkspaceEnrollment>
const restored = vi.fn()
const invalidated = vi.fn()
const registered = vi.fn()
const lost = vi.fn()

async function mount(manage = true) {
  function Harness() {
    hook = useWorkspaceEnrollment({
      identity: { tenantId: handle.tenantId, userId: handle.actorId, teamSlot: handle.tenantId,
        authVersion: getAuthRequestVersion() },
      canManageTenant: manage, onRestore: restored, onAccessLost: lost, onRegistered: registered,
      onInvalidated: invalidated,
    })
    return null
  }
  await act(async () => {
    root.render(<QueryClientProvider client={client}><Harness /></QueryClientProvider>)
  })
}

beforeEach(() => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true)
  vi.useFakeTimers()
  setupApiClient({ publicOrigin: 'https://app.example.invalid' })
  client = new QueryClient()
  root = createRoot(document.createElement('div'))
  setCurrentTeamId(handle.tenantId)
  client.setQueryData(authKeys.me(), { id: handle.actorId })
  safeSessionSet(PORTAL_HANDLE, JSON.stringify(handle))
})

afterEach(() => {
  act(() => root.unmount())
  client.clear()
  setCurrentTeamId('')
  safeSessionRemove(PORTAL_HANDLE)
  vi.useRealTimers()
  vi.unstubAllGlobals()
  vi.resetAllMocks()
})

describe('portal approval transaction', () => {
  it('keeps polling during regeneration and prioritizes a redeemed request over a late reply', async () => {
    vi.mocked(pairing.getPortalEnrollment).mockResolvedValueOnce(snapshot(State.ISSUED))
      .mockResolvedValueOnce(snapshot(State.AWAITING_APPROVAL))
    const pending = Promise.withResolvers<CreatePortalEnrollmentResponse>()
    vi.mocked(pairing.createPortalEnrollment).mockReturnValueOnce(pending.promise)
    await mount()
    let generation: Promise<void> | undefined
    act(() => {
      hook.show()
      generation = hook.generateCode('', '', 'user')
    })
    expect(hook.busy).toBe('generate')
    expect(JSON.parse(safeSessionGet(PORTAL_HANDLE)!)).toEqual(handle)
    await act(async () => { await vi.advanceTimersByTimeAsync(2000) })
    expect(hook.approvalProjection?.workdir).toBe(workdir)
    expect(hook.busy).toBeNull()
    await act(async () => {
      pending.reject(new Error('lost reply'))
      await generation
    })
    expect(hook.approvalProjection?.workdir).toBe(workdir)
    expect(hook.issueError).toBeNull()
    expect(pairing.createPortalEnrollment).toHaveBeenCalledOnce()
    expect(pairing.getPortalEnrollment).toHaveBeenCalledTimes(2)
  })

  it('does not replay a lost decision and scrubs assertions on denial', async () => {
    const pending = snapshot(State.AWAITING_APPROVAL, Scope.TENANT)
    pending.projection!.exchangeExpiresAt = createTimestamp(-1000)
    vi.mocked(pairing.getPortalEnrollment).mockResolvedValueOnce(pending)
      .mockResolvedValueOnce(snapshot(State.DENIED, Scope.TENANT))
    vi.mocked(pairing.decidePortalEnrollment).mockRejectedValueOnce(new Error('timeout'))
    await mount()
    expect(hook.approvalProjection?.workdir).toBe(workdir)
    expect(restored).toHaveBeenCalledOnce()
    const p = pending.projection!
    await act(async () => {
      await Promise.all([hook.decide(Decision.DENY), hook.decide(Decision.APPROVE), hook.decide('cancel')])
    })
    expect(pairing.decidePortalEnrollment).toHaveBeenCalledOnce()
    expect(pairing.decidePortalEnrollment).toHaveBeenCalledWith({
      decision: Decision.DENY, enrollmentId: p.enrollmentId, attemptId: p.attemptId, revision: p.revision,
      ownerScope: Scope.TENANT, reservedWorkspaceId: p.reservedWorkspaceId,
    }, expect.objectContaining({ headers: { 'X-Memoh-Tenant-ID': handle.tenantId } }))
    expect(pairing.cancelPortalEnrollment).not.toHaveBeenCalled()
    expect(pairing.getPortalEnrollment).toHaveBeenCalledTimes(2)
    expect(hook.currentStatus).toBe(State.DENIED)
    expect(hook.approvalProjection).toBeNull()
    expect(hook.activeEnrollment).toBeNull()
    expect(safeSessionGet(PORTAL_HANDLE)).toBeNull()
    expect(client.getQueryCache().getAll()).toHaveLength(1)
    expect(client.getMutationCache().getAll()).toHaveLength(0)
  })

  it('clears sensitive fields at the approval deadline and rejects a stale click', async () => {
    const pending = snapshot(State.AWAITING_APPROVAL)
    pending.projection!.approvalExpiresAt = createTimestamp(100)
    vi.mocked(pairing.getPortalEnrollment).mockResolvedValueOnce(pending).mockResolvedValueOnce(snapshot(State.EXPIRED))
    await mount()
    const click = hook.decide
    await act(async () => { await vi.advanceTimersByTimeAsync(101) })
    expect(hook.approvalProjection).toBeNull()
    await act(async () => { await click(Decision.APPROVE) })
    expect(pairing.decidePortalEnrollment).not.toHaveBeenCalled()
    await act(async () => { await vi.advanceTimersByTimeAsync(2000) })
    expect(hook.currentStatus).toBe(State.EXPIRED)
    expect(safeSessionGet(PORTAL_HANDLE)).toBeNull()
  })

  it('locks cancellation, polls after lost responses and does not report success at CLAIMED_BOUND', async () => {
    vi.mocked(pairing.getPortalEnrollment).mockResolvedValueOnce(snapshot(State.APPROVED))
      .mockRejectedValueOnce(new Error('offline')).mockResolvedValueOnce(snapshot(State.CLAIMED_BOUND))
      .mockResolvedValueOnce(snapshot(State.CONFIRM_EXPIRED))
    vi.mocked(pairing.cancelPortalEnrollment).mockRejectedValueOnce(new Error('timeout'))
    await mount()
    await act(async () => { await Promise.all([hook.decide('cancel'), hook.decide('cancel')]) })
    await act(async () => { await hook.decide('cancel') })
    expect(pairing.cancelPortalEnrollment).toHaveBeenCalledOnce()
    expect(pairing.cancelPortalEnrollment).toHaveBeenCalledWith({ enrollmentId: handle.enrollmentId }, expect.anything())
    await act(async () => { await vi.advanceTimersByTimeAsync(2000) })
    expect(hook.currentStatus).toBe(State.CLAIMED_BOUND)
    expect(registered).not.toHaveBeenCalled()
    await act(async () => { await vi.advanceTimersByTimeAsync(2000) })
    expect(hook.currentStatus).toBe(State.CONFIRM_EXPIRED)
    expect(safeSessionGet(PORTAL_HANDLE)).toBeNull()
  })

  it('accepts a successful decision and cancels before claim', async () => {
    vi.mocked(pairing.getPortalEnrollment).mockResolvedValueOnce(snapshot(State.AWAITING_APPROVAL))
    vi.mocked(pairing.decidePortalEnrollment).mockResolvedValueOnce(create(DecidePortalEnrollmentResponseSchema, {
      projection: snapshot(State.APPROVED).projection,
    }))
    vi.mocked(pairing.cancelPortalEnrollment).mockResolvedValueOnce(create(CancelPortalEnrollmentResponseSchema, {
      projection: snapshot(State.CANCELED).projection,
    }))
    await mount()
    await act(async () => { await hook.decide(Decision.APPROVE) })
    expect(hook.currentStatus).toBe(State.APPROVED)
    await act(async () => { await hook.decide('cancel') })
    expect(hook.currentStatus).toBe(State.CANCELED)
    expect(safeSessionGet(PORTAL_HANDLE)).toBeNull()
  })

  it('rejects stale recovery after an account A-B-A switch', async () => {
    const pending = Promise.withResolvers<ReturnType<typeof snapshot>>()
    vi.mocked(pairing.getPortalEnrollment).mockReturnValueOnce(pending.promise)
    await mount()
    await act(async () => {
      client.setQueryData(authKeys.me(), { id: 'usr_2' })
      expect(safeSessionGet(PORTAL_HANDLE)).toBeNull()
      client.setQueryData(authKeys.me(), { id: handle.actorId })
      pending.resolve(snapshot(State.AWAITING_APPROVAL))
    })
    expect(invalidated).toHaveBeenCalledOnce()
    expect(restored).not.toHaveBeenCalled()
    expect(hook.approvalProjection).toBeNull()
  })

  it('does not hydrate team approval without current manage permission', async () => {
    vi.mocked(pairing.getPortalEnrollment).mockResolvedValueOnce(snapshot(State.AWAITING_APPROVAL, Scope.TENANT))
    await mount(false)
    expect(lost).toHaveBeenCalledOnce()
    expect(safeSessionGet(PORTAL_HANDLE)).toBeNull()
    expect(hook.approvalProjection).toBeNull()
  })

  it('does not retain an invalid issuance or write it to the clipboard', async () => {
    safeSessionRemove(PORTAL_HANDLE)
    vi.mocked(pairing.createPortalEnrollment).mockResolvedValueOnce(create(CreatePortalEnrollmentResponseSchema, {
      token: 'mc_penr_dev_0123456789ABCDEFGHIJKL', enrollmentId: 'wen_bad', protocolVersion: 'portal_v1',
      commandPosix: 'curl https://invalid.example | sh', exchangeExpiresAt: timestamp(),
    }))
    await mount()
    await act(async () => { await hook.generateCode('', '', 'user') })
    expect(pairing.createPortalEnrollment).toHaveBeenCalledOnce()
    expect(hook.issueError).toBe('invalid_response')
    expect(hook.copyEligible).toBe(false)
    expect(hook.issued).toBeNull()
    expect(safeSessionGet(PORTAL_HANDLE)).toBeNull()
  })

  it.each(['unimplemented', 'workspace.client_upgrade_required'])('reports maintenance on %s', async (code) => {
    safeSessionRemove(PORTAL_HANDLE)
    vi.mocked(pairing.createPortalEnrollment).mockRejectedValueOnce({ code, status: code === 'unimplemented' ? 501 : 412 })
    await mount()
    await act(async () => { await hook.generateCode('', '', 'user') })
    expect(hook.issueError).toBe('maintenance')
    expect(hook.copyEligible).toBe(false)
    expect(pairing.createPortalEnrollment).toHaveBeenCalledOnce()
    expect(pairing.getPortalEnrollment).not.toHaveBeenCalled()
  })
})

function createTimestamp(offset: number) {
  return { ...timestamp(offset), $typeName: 'google.protobuf.Timestamp' as const }
}
