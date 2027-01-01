// @vitest-environment happy-dom
import { PortalEnrollmentDecision, PortalEnrollmentState as State, WorkspaceOwnerScope } from '@memoh/api-sdk'
import { act } from 'react'
import { createRoot } from 'react-dom/client'
import { afterEach, beforeEach, expect, it, vi } from 'vitest'
import { getMessages, preloadLocale } from '@/infra/i18n'
import { ConnectWorkspaceDialog } from './ConnectWorkspaceDialog'
import { snapshot, workdir } from './portalFixtures'
import type { useWorkspaceEnrollment } from './useWorkspaceEnrollment'

let root: ReturnType<typeof createRoot>
const decide = vi.fn()
const generate = vi.fn()

beforeEach(async () => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true)
  await preloadLocale('en')
  root = createRoot(document.body.appendChild(document.createElement('div')))
})
afterEach(() => {
  act(() => root.unmount())
  document.body.innerHTML = ''
  vi.clearAllMocks()
  vi.unstubAllGlobals()
})

async function show(state: State, busy = false) {
  const approvalProjection = state === State.AWAITING_APPROVAL
    ? snapshot(state, WorkspaceOwnerScope.TENANT).projection! : null
  const enrollment: ReturnType<typeof useWorkspaceEnrollment> = {
    approvalProjection, activeEnrollment: approvalProjection?.enrollmentId ?? null, currentStatus: state,
    ownerScope: approvalProjection?.ownerScope ?? WorkspaceOwnerScope.UNSPECIFIED,
    connectionObservation: null, issued: null, copyEligible: false, copiedKind: null, issueError: null,
    decide, busy: busy ? 'decide' : null, generateCode: generate, copyEnrollment: vi.fn(), dismiss: vi.fn(), show: vi.fn(),
  }
  await act(async () => {
    root.render(<ConnectWorkspaceDialog open canManageTenant enrollment={enrollment} onOpenChange={vi.fn()} />)
  })
}

it('isolates full device facts and shows a read-only fingerprint with two explicit decisions', async () => {
  await show(State.AWAITING_APPROVAL)
  const m = getMessages('en')
  const content = document.querySelector('[role="dialog"]')!
  expect(content.querySelector('input,textarea,a[href*="/device"]')).toBeNull()
  for (const text of ['ABCD-EFGH', 'Local device', 'real.host', 'linux / arm64 / 1.2.3', workdir,
    'Alice', 'Acme', 'tnt_1', 'wks_old', m.workspaces_portalApprovalCompare(), m.workspaces_portalApprovalWarning(),
    m.workspaces_portalApprovalShared(), m.workspaces_portalApprovalReuse()]) {
    expect(content.querySelector('[data-sentry-block]')?.textContent).toContain(text)
  }
  expect([...content.querySelectorAll('bdi')].some((node) => node.textContent === workdir)).toBe(true)
  const buttons = [...content.querySelectorAll('button')]
  expect(buttons.map((b) => b.textContent)).toEqual([m.workspaces_portalApprovalDeny(), m.workspaces_portalApprovalApprove()])
  expect(decide).not.toHaveBeenCalled()
  act(() => buttons[0].click())
  expect(decide).toHaveBeenCalledWith(PortalEnrollmentDecision.DENY)
  await show(State.AWAITING_APPROVAL, true)
  expect([...content.querySelectorAll('button')].every((button) => button.disabled)).toBe(true)
})

it.each([State.DENIED, State.CANCELED, State.EXPIRED, State.CONFIRM_EXPIRED])(
  'offers explicit regeneration after terminal state %s without retaining claims', async (state) => {
    await show(State.AWAITING_APPROVAL)
    await show(state)
    expect(document.body.textContent).not.toContain(workdir)
    expect(document.body.textContent).not.toContain('ABCD-EFGH')
    const button = document.querySelector<HTMLButtonElement>('button[type="submit"]')!
    expect(button.textContent).toBe(getMessages('en').workspaces_connectRegenerate())
    act(() => button.click())
    expect(generate).toHaveBeenCalledOnce()
  },
)

it.each(['offline', 'unknown'] as const)('clears stale connected status when the observed workspace becomes %s while the dialog is still open', async (liveStatus) => {
  const m = getMessages('en')
  const enrollment: ReturnType<typeof useWorkspaceEnrollment> = {
    approvalProjection: null,
    activeEnrollment: null,
    currentStatus: State.COMPLETE,
    ownerScope: WorkspaceOwnerScope.USER,
    connectionObservation: { workspaceId: 'wks_live_1', online: true, onlineAt: Date.now() },
    issued: null,
    copyEligible: false,
    copiedKind: null,
    issueError: null,
    decide,
    busy: null,
    generateCode: generate,
    copyEnrollment: vi.fn(),
    dismiss: vi.fn(),
    show: vi.fn(),
  }
  await act(async () => {
    root.render(<ConnectWorkspaceDialog open canManageTenant liveStatus={liveStatus} enrollment={enrollment} onOpenChange={vi.fn()} />)
  })
  const content = document.querySelector('[role="dialog"]')!
  expect(content.textContent).not.toContain(m.workspaces_connectSuccess())
  if (liveStatus === 'offline') {
    expect(content.textContent).toContain(m.workspaces_statusOffline())
    expect(content.textContent).not.toContain(m.workspaces_statusUnknown())
  } else {
    expect(content.textContent).toContain(m.workspaces_statusUnknown())
    expect(content.textContent).not.toContain(m.workspaces_statusOffline())
  }
  expect(content.textContent).toContain('wks_live_1')
})
