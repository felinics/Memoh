// @vitest-environment happy-dom
import { create } from '@bufbuild/protobuf'
import {
  PortalEnrollmentState as State,
  CreatePortalEnrollmentResponseSchema,
  DecidePortalEnrollmentResponseSchema,
  EnvironmentAvailability,
  GetCurrentTenantResponseSchema,
  GetMeResponseSchema,
  GetWorkspaceResponseSchema,
  ListWorkspacesResponseSchema,
  MemohApiError,
  WorkspaceLifecycle,
  WorkspaceOwnerScope,
  WorkspaceSchema,
} from '@memoh/api-sdk'
import { notifyManager, QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act } from 'react'
import { createRoot } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { authKeys, setCurrentTeamId, setupApiClient, UserFacingError, type PlatformUserProfile } from '@/data'
import { accountClient, tenantClient, workspaceClient, workspacePairingClient } from '@/data/v2'
import { getMessages, preloadLocale } from '@/infra/i18n'
import { safeSessionGet, safeSessionRemove, safeSessionSet } from '@/infra/tab-storage'
import { formatLocalizedApiError } from '@/shared/feedback/toast-error'
import { searchSettings } from '../settings-search'
import { WorkspacesSettingsPage } from './WorkspacesSettingsPage'
import { handle, snapshot, workdir } from './portalFixtures'
import { PORTAL_HANDLE } from './useWorkspaceEnrollment'

// The title action portals into the settings shell, which is not rendered here.
vi.mock('@memohai/ui', async (importOriginal) => ({
  ...await importOriginal<typeof import('@memohai/ui')>(),
  ModalShellTitleAction: ({ children }: { readonly children?: import('react').ReactNode }) => children ?? null,
}))

vi.mock('@/data/v2', async (importOriginal) => {
  const actual = await importOriginal<Record<string, unknown>>()
  return {
    ...actual,
    accountClient: {
      getMe: vi.fn<(...args: unknown[]) => Promise<unknown>>(),
    },
    tenantClient: {
      getCurrentTenant: vi.fn<(...args: unknown[]) => Promise<unknown>>(),
    },
    workspaceClient: {
      listWorkspaces: vi.fn<(...args: unknown[]) => Promise<unknown>>(),
      getWorkspace: vi.fn<(...args: unknown[]) => Promise<unknown>>(),
      disableWorkspace: vi.fn<(...args: unknown[]) => Promise<unknown>>(),
      enableWorkspace: vi.fn<(...args: unknown[]) => Promise<unknown>>(),
      deleteWorkspace: vi.fn<(...args: unknown[]) => Promise<unknown>>(),
    },
    workspacePairingClient: {
      createPortalEnrollment: vi.fn(),
      cancelPortalEnrollment: vi.fn(),
      getPortalEnrollment: vi.fn(),
      decidePortalEnrollment: vi.fn(),
    },
  }
})

const VALID_SHA = '0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef'
const VALID_TOKEN = 'mc_penr_dev_0123456789ABCDEFGHIJKL'
const ORIGIN = 'https://app.example.invalid'

function canonicalPosix(): string {
  return `(set -eu; umask 077; d=$(mktemp -d); trap 'rm -rf "$d"' EXIT; curl -q -fsS --proto '=https' --max-redirs 0 'https://releases.example.invalid/cli/install-0.0.2-SNAPSHOT.2.sh' -o "$d/install.sh"; got=$( (command -v sha256sum >/dev/null 2>&1 && sha256sum "$d/install.sh" || shasum -a 256 "$d/install.sh") | awk '{print $1}' ); [ "$got" = '${VALID_SHA}' ] || { echo 'installer verification failed' >&2; exit 1; }; sh "$d/install.sh" --server '${ORIGIN}')`
}

function canonicalPs(): string {
  return `& { $ErrorActionPreference = 'Stop'; $d = Join-Path ([IO.Path]::GetTempPath()) ('memoh-' + [Guid]::NewGuid().ToString('N')); New-Item -ItemType Directory -Path $d -Force | Out-Null; try { $s = Join-Path $d 'install.ps1'; Invoke-WebRequest -UseBasicParsing -MaximumRedirection 0 -Uri 'https://releases.example.invalid/cli/install-0.0.2-SNAPSHOT.2.ps1' -OutFile $s; if ((Get-FileHash -LiteralPath $s -Algorithm SHA256).Hash.ToLowerInvariant() -ne '${VALID_SHA}') { throw 'Installer verification failed' }; & $s -Server '${ORIGIN}' } finally { Remove-Item -LiteralPath $d -Recurse -Force -ErrorAction SilentlyContinue } }`
}

function futureTimestamp(offsetMs = 600_000) {
  const ms = Date.now() + offsetMs
  return { seconds: BigInt(Math.floor(ms / 1000)), nanos: (ms % 1000) * 1_000_000 }
}

function makeProfile(id: string): PlatformUserProfile {
  return {
    id,
    username: id,
    email: `${id}@example.invalid`,
    role: 'MEMBER',
    display_name: id,
    avatar_url: '',
    timezone: 'UTC',
    locale: 'en',
    team_creation_allowed: true,
  }
}

let queryClient: QueryClient
let container: HTMLDivElement
let root: ReturnType<typeof createRoot>

beforeEach(async () => {
  vi.stubGlobal('IS_REACT_ACT_ENVIRONMENT', true)
  notifyManager.setNotifyFunction((notify) => { act(notify) })
  setupApiClient({ publicOrigin: ORIGIN })
  await preloadLocale('en')
  queryClient = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: 60_000 } } })
  container = document.createElement('div')
  document.body.appendChild(container)
  root = createRoot(container)
  setCurrentTeamId('tnt_1')
  queryClient.setQueryData(authKeys.me(), makeProfile('usr_1'))
  vi.mocked(accountClient.getMe).mockResolvedValue(
    create(GetMeResponseSchema, {
      user: { id: 'usr_1', handle: 'usr_1', email: 'usr_1@example.invalid', displayName: 'usr_1' },
    }),
  )
})

afterEach(() => {
  notifyManager.setNotifyFunction((notify) => notify())
  safeSessionRemove(PORTAL_HANDLE)
  act(() => root.unmount())
  container.remove()
  document.body.innerHTML = ''
  queryClient.clear()
  setCurrentTeamId('')
  vi.unstubAllGlobals()
  vi.resetAllMocks()
  vi.useRealTimers()
})

function findButtonByText(text: string, scope: ParentNode = document.body): HTMLButtonElement | null {
  const buttons = Array.from(scope.querySelectorAll('button'))
  return buttons.find((button) => button.textContent?.includes(text)) ?? null
}

describe('WorkspacesSettingsPage & ConnectWorkspaceDialog', () => {
  it('hides list and skips ListWorkspaces when tenant permissions lack workspace:use', async () => {
    vi.mocked(tenantClient.getCurrentTenant).mockResolvedValue(
      create(GetCurrentTenantResponseSchema, {
        tenant: { id: 'tnt_1', displayName: 'Acme', slug: 'acme', status: 'ACTIVE', suspended: false },
        myRole: 'MEMBER',
        permissions: ['iam:tenant:read'],
      }),
    )

    await act(async () => {
      root.render(
        <QueryClientProvider client={queryClient}>
          <WorkspacesSettingsPage />
        </QueryClientProvider>,
      )
    })

    const m = getMessages('en')
    await vi.waitFor(() => {
      expect(container.textContent).toContain(m.workspaces_accessDeniedTitle())
    })
    expect(workspaceClient.listWorkspaces).not.toHaveBeenCalled()
  })

  it('renders online/offline/disabled statuses, scopes, and gates tenant management on workspace:manage', async () => {
    vi.mocked(tenantClient.getCurrentTenant).mockResolvedValue(
      create(GetCurrentTenantResponseSchema, {
        tenant: { id: 'tnt_1', displayName: 'Acme', slug: 'acme', status: 'ACTIVE', suspended: false },
        myRole: 'MEMBER',
        permissions: ['workspace:use'],
      }),
    )
    vi.mocked(workspaceClient.listWorkspaces).mockResolvedValue(
      create(ListWorkspacesResponseSchema, {
        items: [
          create(WorkspaceSchema, {
            id: 'wrk_online',
            name: 'MacBook Pro',
            lifecycle: WorkspaceLifecycle.REGISTERED,
            ownerScope: WorkspaceOwnerScope.USER,
            ownerUserId: 'usr_1',
            environment: { availability: EnvironmentAvailability.ONLINE, os: 'darwin', arch: 'arm64' },
          }),
          create(WorkspaceSchema, {
            id: 'wrk_shared',
            name: 'Build Runner',
            lifecycle: WorkspaceLifecycle.REGISTERED,
            ownerScope: WorkspaceOwnerScope.TENANT,
            environment: { availability: EnvironmentAvailability.OFFLINE, os: 'linux', arch: 'amd64' },
          }),
          create(WorkspaceSchema, {
            id: 'wrk_disabled',
            name: 'Archived Box',
            lifecycle: WorkspaceLifecycle.DISABLED,
            ownerScope: WorkspaceOwnerScope.USER,
            ownerUserId: 'usr_1',
          }),
        ],
      }),
    )

    await act(async () => {
      root.render(
        <QueryClientProvider client={queryClient}>
          <WorkspacesSettingsPage />
        </QueryClientProvider>,
      )
    })

    const m = getMessages('en')
    await vi.waitFor(() => {
      expect(container.textContent).toContain('MacBook Pro')
    })
    expect(container.textContent).toContain(m.workspaces_statusOnline())
    expect(container.textContent).toContain('Build Runner')
    expect(container.textContent).toContain(m.workspaces_scopeTenant())
    expect(container.textContent).toContain(m.workspaces_statusOffline())
    expect(container.textContent).toContain('Archived Box')
    expect(container.textContent).toContain(m.workspaces_statusDisabled())

    // A member manages only the two private workspaces, not the tenant-shared runner.
    for (const label of [m.workspaces_renameAction(), m.workspaces_deleteAction()]) {
      expect(container.querySelectorAll(`button[aria-label="${label}"]`)).toHaveLength(2)
    }
  })

  it('automatically converges online->offline->online without reloading and slows polling when all registered workspaces are offline', async () => {
    vi.useFakeTimers()
    try {
      queryClient.setQueryData(authKeys.me(), { id: 'usr_1', email: 'alice@example.com' })
      setCurrentTeamId('tnt_1')
      vi.mocked(tenantClient.getCurrentTenant).mockResolvedValue(
        create(GetCurrentTenantResponseSchema, {
          tenant: { id: 'tnt_1', displayName: 'Acme', slug: 'acme', status: 'ACTIVE', suspended: false },
          myRole: 'MEMBER',
          permissions: ['workspace:use'],
        }),
      )
      const wsAOffline = create(WorkspaceSchema, {
        id: 'wrk_a',
        name: 'Workspace A',
        lifecycle: WorkspaceLifecycle.REGISTERED,
        ownerScope: WorkspaceOwnerScope.USER,
        ownerUserId: 'usr_1',
        environment: { availability: EnvironmentAvailability.OFFLINE, os: 'linux', arch: 'arm64' },
      })
      const wsBOnline = create(WorkspaceSchema, {
        id: 'wrk_b',
        name: 'Workspace B',
        lifecycle: WorkspaceLifecycle.REGISTERED,
        ownerScope: WorkspaceOwnerScope.USER,
        ownerUserId: 'usr_1',
        environment: { availability: EnvironmentAvailability.ONLINE, os: 'linux', arch: 'arm64' },
      })
      const wsBOffline = create(WorkspaceSchema, {
        id: 'wrk_b',
        name: 'Workspace B',
        lifecycle: WorkspaceLifecycle.REGISTERED,
        ownerScope: WorkspaceOwnerScope.USER,
        ownerUserId: 'usr_1',
        environment: { availability: EnvironmentAvailability.OFFLINE, os: 'linux', arch: 'arm64' },
      })
      vi.mocked(workspaceClient.listWorkspaces)
        .mockResolvedValueOnce(create(ListWorkspacesResponseSchema, { items: [wsAOffline, wsBOnline] }))
        .mockResolvedValueOnce(create(ListWorkspacesResponseSchema, { items: [wsAOffline, wsBOffline] }))
        .mockResolvedValueOnce(create(ListWorkspacesResponseSchema, { items: [wsAOffline, wsBOnline] }))
        .mockResolvedValue(create(ListWorkspacesResponseSchema, { items: [wsAOffline, wsBOffline] }))

      await act(async () => {
        root.render(
          <QueryClientProvider client={queryClient}>
            <WorkspacesSettingsPage />
          </QueryClientProvider>,
        )
      })
      await act(async () => { await vi.advanceTimersByTimeAsync(100) })

      const m = getMessages('en')
      expect(container.textContent).toContain('Workspace B')
      expect(container.textContent).toContain(m.workspaces_statusOnline())

      // Advance one 5s poll window after out-of-band CLI logout: both workspaces converge to Offline without reload.
      await act(async () => { await vi.advanceTimersByTimeAsync(5_100) })
      expect(container.textContent).not.toContain(m.workspaces_statusOnline())
      expect(container.textContent?.split(m.workspaces_statusOffline()).length).toBe(3)

      // When all registered workspaces are Offline, polling backs off from 5s to 10s (no poll at +6s),
      // When all registered workspaces are Offline, polling backs off from 5s to 10s (no poll at +9.5s),
      // then automatically recovers to Online without reload at the 10s mark.
      const callsAfterOffline = vi.mocked(workspaceClient.listWorkspaces).mock.calls.length
      await act(async () => { await vi.advanceTimersByTimeAsync(9_500) })
      expect(vi.mocked(workspaceClient.listWorkspaces).mock.calls.length).toBe(callsAfterOffline)

      await act(async () => { await vi.advanceTimersByTimeAsync(1_000) })
      expect(vi.mocked(workspaceClient.listWorkspaces).mock.calls.length).toBe(callsAfterOffline + 1)
      expect(container.textContent).toContain(m.workspaces_statusOnline())

      // Once a workspace is Online again, fast 5s polling resumes.
      await act(async () => { await vi.advanceTimersByTimeAsync(5_100) })
      expect(vi.mocked(workspaceClient.listWorkspaces).mock.calls.length).toBe(callsAfterOffline + 2)
      expect(container.textContent).not.toContain(m.workspaces_statusOnline())
    } finally {
      vi.useRealTimers()
    }
  })

  it.each([
    {
      name: 'only disabled workspaces',
      items: [create(WorkspaceSchema, {
        id: 'wrk_disabled',
        name: 'Archived Box',
        lifecycle: WorkspaceLifecycle.DISABLED,
        ownerScope: WorkspaceOwnerScope.USER,
        ownerUserId: 'usr_1',
        environment: { availability: EnvironmentAvailability.OFFLINE, os: 'linux', arch: 'arm64' },
      })],
    },
    { name: 'empty workspace list', items: [] },
  ])('stops polling when there are no registered workspaces ($name)', async ({ items }) => {
    vi.useFakeTimers()
    try {
      queryClient.setQueryData(authKeys.me(), { id: 'usr_1', email: 'alice@example.com' })
      setCurrentTeamId('tnt_1')
      vi.mocked(tenantClient.getCurrentTenant).mockResolvedValue(
        create(GetCurrentTenantResponseSchema, {
          tenant: { id: 'tnt_1', displayName: 'Acme', slug: 'acme', status: 'ACTIVE', suspended: false },
          myRole: 'MEMBER',
          permissions: ['workspace:use'],
        }),
      )
      vi.mocked(workspaceClient.listWorkspaces).mockResolvedValue(
        create(ListWorkspacesResponseSchema, { items }),
      )

      await act(async () => {
        root.render(
          <QueryClientProvider client={queryClient}>
            <WorkspacesSettingsPage />
          </QueryClientProvider>,
        )
      })
      await act(async () => { await vi.advanceTimersByTimeAsync(100) })

      const callsAfterInitial = vi.mocked(workspaceClient.listWorkspaces).mock.calls.length
      expect(callsAfterInitial).toBe(1)
      await act(async () => { await vi.advanceTimersByTimeAsync(30_000) })
      expect(vi.mocked(workspaceClient.listWorkspaces).mock.calls.length).toBe(callsAfterInitial)
    } finally {
      vi.useRealTimers()
    }
  })

  it.each(['copy', 'already exchanged', 'exchange deadline', 'regeneration timeout', 'regeneration throttled', 'regeneration success'])(
    'requires approval, COMPLETE and exact ONLINE after %s', async (mode) => {
    const open = vi.spyOn(window, 'open')
    const originalUrl = document.URL
    const written: string[] = []
    class MockClipboardItem {
      readonly items: Record<string, Promise<Blob>>
      constructor(items: Record<string, Promise<Blob>>) {
        this.items = items
      }
    }
    Object.defineProperty(globalThis, 'ClipboardItem', { value: MockClipboardItem, configurable: true })
    Object.defineProperty(navigator, 'clipboard', {
      value: {
        write: vi.fn<(items: MockClipboardItem[]) => Promise<void>>(async (items) => {
          const blob = await items[0].items['text/plain']
          written.push(await blob.text())
        }),
      },
      configurable: true,
    })

    vi.mocked(tenantClient.getCurrentTenant).mockResolvedValue(
      create(GetCurrentTenantResponseSchema, {
        tenant: { id: 'tnt_1', displayName: 'Acme', slug: 'acme', status: 'ACTIVE', suspended: false },
        myRole: 'OWNER',
        permissions: ['workspace:use', 'workspace:manage'],
      }),
    )
    vi.mocked(workspaceClient.listWorkspaces).mockResolvedValue(
      create(ListWorkspacesResponseSchema, { items: [] }),
    )
    const issue = (enrollmentId: string) => create(CreatePortalEnrollmentResponseSchema, {
      enrollmentId,
      token: VALID_TOKEN,
      protocolVersion: 'portal_v1',
      commandPosix: canonicalPosix(),
      commandPowershell: canonicalPs(),
      exchangeExpiresAt: futureTimestamp(5000),
      installTarget: { baseUrl: 'https://releases.example.invalid/cli', version: '0.0.2-SNAPSHOT.2',
        posixScriptSha: VALID_SHA, windowsScriptSha: VALID_SHA },
    })
    vi.mocked(workspacePairingClient.createPortalEnrollment).mockResolvedValue(issue(handle.enrollmentId))
    const regenerate = mode.startsWith('regeneration')
    const oldPoll = Promise.withResolvers<ReturnType<typeof snapshot>>()
    if (mode === 'copy' || regenerate) {
      vi.mocked(workspacePairingClient.getPortalEnrollment).mockResolvedValueOnce(snapshot(State.ISSUED))
    }
    if (mode === 'regeneration throttled') {
      vi.mocked(workspacePairingClient.getPortalEnrollment).mockResolvedValueOnce(snapshot(State.ISSUED))
    }
    if (mode === 'regeneration success') {
      vi.mocked(workspacePairingClient.getPortalEnrollment).mockReturnValueOnce(oldPoll.promise)
    }
    vi.mocked(workspacePairingClient.getPortalEnrollment)
      .mockResolvedValueOnce(snapshot(State.AWAITING_APPROVAL))
      .mockResolvedValueOnce(snapshot(State.CLAIMED_BOUND))
      .mockResolvedValueOnce(snapshot(State.COMPLETE))
    vi.mocked(workspacePairingClient.decidePortalEnrollment).mockResolvedValue(
      create(DecidePortalEnrollmentResponseSchema, { projection: snapshot(State.APPROVED).projection }),
    )
    vi.mocked(workspaceClient.getWorkspace)
      .mockResolvedValueOnce(create(GetWorkspaceResponseSchema, {
        workspace: { id: 'wks_other', lifecycle: WorkspaceLifecycle.REGISTERED,
          environment: { availability: EnvironmentAvailability.ONLINE } },
      }))
      .mockResolvedValueOnce(
        create(GetWorkspaceResponseSchema, {
          workspace: create(WorkspaceSchema, {
            id: 'wks_new',
            name: 'Lab Studio',
            lifecycle: WorkspaceLifecycle.REGISTERED,
            environment: { availability: EnvironmentAvailability.OFFLINE },
          }),
        }),
      )
      .mockResolvedValueOnce(
        create(GetWorkspaceResponseSchema, {
          workspace: create(WorkspaceSchema, {
            id: 'wks_new',
            name: 'Lab Studio',
            lifecycle: WorkspaceLifecycle.REGISTERED,
            environment: { availability: EnvironmentAvailability.ONLINE, os: 'darwin', arch: 'arm64' },
          }),
        }),
      )

    await act(async () => {
      root.render(
        <QueryClientProvider client={queryClient}>
          <WorkspacesSettingsPage />
        </QueryClientProvider>,
      )
    })

    const m = getMessages('en')
    await vi.waitFor(() => {
      expect(findButtonByText(m.workspaces_connectButton(), container)).not.toBeNull()
    })

    await act(async () => {
      findButtonByText(m.workspaces_connectButton(), container)!.click()
    })
    await vi.waitFor(() => {
      expect(findButtonByText(m.workspaces_connectGenerate())).not.toBeNull()
    })

    vi.useFakeTimers()
    await act(async () => {
      findButtonByText(m.workspaces_connectGenerate())!.click()
    })
    await vi.waitFor(() => {
      expect(findButtonByText(m.workspaces_connectCopyWithCode())).not.toBeNull()
    })

    expect(document.body.innerHTML).not.toContain(VALID_TOKEN)
    expect(JSON.parse(safeSessionGet(PORTAL_HANDLE)!)).toEqual(handle)
    expect(document.body.textContent).toContain(m.workspaces_connectPrivateWarning())
    // POSIX one-copy path must NOT expose any manual two-step toggle or manual paste-code steps.
    expect(document.querySelector('button[aria-expanded]:not([role="combobox"])')).toBeNull()
    expect(findButtonByText(m.workspaces_connectCopyCode())).toBeNull()
    expect(document.body.textContent).not.toContain(m.workspaces_connectStep1Title())
    expect(document.body.textContent).not.toContain(m.workspaces_connectStep2Title())
    expect(document.body.textContent).not.toContain(m.workspaces_connectStep2Hint())

    // Switching to Windows PowerShell forces two-step setup with no one-click copy button.
    await act(async () => {
      findButtonByText(m.workspaces_platformPowerShell())!.click()
    })
    expect(findButtonByText(m.workspaces_connectCopyWithCode())).toBeNull()
    expect(document.body.textContent).toContain(m.workspaces_connectWindowsManualRequired())
    expect(document.body.innerHTML).not.toContain(VALID_TOKEN)

    // Switch back to POSIX and perform the single copy.
    await act(async () => {
      findButtonByText(m.workspaces_platformPosix())!.click()
    })
    if (mode === 'exchange deadline') {
      // Browser clock passes the exchange deadline while a redeemed response is still in flight.
      vi.setSystemTime(Date.now() + 6000)
      await act(async () => { window.dispatchEvent(new Event('focus')) })
      expect(findButtonByText(m.workspaces_connectCopyWithCode())?.disabled).toBe(true)
      expect(safeSessionGet(PORTAL_HANDLE)).not.toBeNull()
      await act(async () => { await vi.advanceTimersByTimeAsync(2000) })
    } else {
      await act(async () => {
        findButtonByText(m.workspaces_connectCopyWithCode())!.click()
        await Promise.resolve()
      })
    }
    if (mode === 'copy' || regenerate) {
      expect(written).toHaveLength(1)
      expect(written[0]).toContain(VALID_TOKEN)
      expect(written[0]).toContain('\\printf')
      if (regenerate) {
        if (mode === 'regeneration success') {
          await act(async () => { await vi.advanceTimersByTimeAsync(2000) })
          expect(workspacePairingClient.getPortalEnrollment).toHaveBeenCalledTimes(2)
          vi.mocked(workspacePairingClient.createPortalEnrollment).mockResolvedValueOnce(issue('wen_new'))
          vi.mocked(workspacePairingClient.cancelPortalEnrollment).mockRejectedValueOnce(new Error('timeout'))
        } else {
          vi.mocked(workspacePairingClient.createPortalEnrollment).mockRejectedValueOnce(
            mode === 'regeneration timeout' ? new Error('timeout') : { code: 'resource_exhausted', status: 429 },
          )
        }
        await act(async () => { findButtonByText(m.workspaces_connectRegenerate())!.click() })
        if (mode === 'regeneration success') {
          expect(workspacePairingClient.getPortalEnrollment).toHaveBeenCalledTimes(3)
          expect(workspacePairingClient.cancelPortalEnrollment).toHaveBeenCalledOnce()
          expect(workspacePairingClient.cancelPortalEnrollment).toHaveBeenCalledWith(
            { enrollmentId: 'wen_new' }, expect.anything(),
          )
          expect(document.body.textContent).toContain('ABCD-EFGH')
          await act(async () => { oldPoll.resolve(snapshot(State.ISSUED)) })
        } else {
          expect(workspacePairingClient.getPortalEnrollment).toHaveBeenCalledTimes(2)
        }
        expect(workspacePairingClient.getPortalEnrollment).toHaveBeenLastCalledWith(
          { enrollmentId: handle.enrollmentId }, expect.anything(),
        )
        expect(JSON.parse(safeSessionGet(PORTAL_HANDLE)!)).toEqual(handle)
        if (mode === 'regeneration throttled') {
          expect(findButtonByText(m.common_copied())?.disabled).toBe(true)
        }
      }
      if (mode === 'copy' || mode === 'regeneration throttled') {
        await act(async () => { await vi.advanceTimersByTimeAsync(2100) })
      }
    } else {
      expect(written).toHaveLength(0)
    }
    expect(document.body.innerHTML).not.toContain(VALID_TOKEN)
    expect(findButtonByText(m.workspaces_connectCopyWithCode())).toBeNull()
    expect(document.body.textContent).toContain('ABCD-EFGH')
    expect(document.body.textContent).toContain('Lab Studio')
    expect(document.body.textContent).toContain(workdir)
    expect(document.body.textContent).toContain(m.workspaces_portalApprovalWarning())
    expect(document.body.textContent).not.toContain(m.workspaces_portalApprovalShared())
    expect(workspacePairingClient.decidePortalEnrollment).not.toHaveBeenCalled()
    await act(async () => { findButtonByText(m.workspaces_portalApprovalApprove())!.click() })
    expect(document.body.textContent).toContain(m.workspaces_connectConnecting())
    expect(document.body.textContent).not.toContain(workdir)
    await act(async () => { await vi.advanceTimersByTimeAsync(2000) })
    expect(workspaceClient.getWorkspace).not.toHaveBeenCalled()
    expect(safeSessionGet(PORTAL_HANDLE)).not.toBeNull()
    await act(async () => { await vi.advanceTimersByTimeAsync(2000) })
    expect(safeSessionGet(PORTAL_HANDLE)).toBeNull()
    expect(workspaceClient.getWorkspace).toHaveBeenCalledTimes(1)
    expect(document.body.textContent).not.toContain(m.workspaces_connectSuccess())
    await act(async () => { await vi.advanceTimersByTimeAsync(2000) })
    expect(document.body.textContent).not.toContain(m.workspaces_connectSuccess())

    // Advance timer so getWorkspace poll observes ONLINE -> confirms Workspace connected and refreshes list.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(2_100)
    })
    expect(document.body.textContent).toContain(m.workspaces_connectSuccess())
    expect(vi.mocked(workspaceClient.listWorkspaces).mock.calls.length).toBeGreaterThanOrEqual(2)
    expect(document.URL).toBe(originalUrl)
    expect(workspacePairingClient.createPortalEnrollment).toHaveBeenCalledTimes(regenerate ? 2 : 1)
    expect(open).not.toHaveBeenCalled()
    open.mockRestore()
  })

  it('keeps an open connect dialog offline even if the workspace disappears from subsequent list pages', async () => {
    vi.useFakeTimers()
    try {
      queryClient.setQueryData(authKeys.me(), { id: 'usr_1', email: 'alice@example.com' })
      setCurrentTeamId('tnt_1')
      vi.mocked(tenantClient.getCurrentTenant).mockResolvedValue(
        create(GetCurrentTenantResponseSchema, {
          tenant: { id: 'tnt_1', displayName: 'Acme', slug: 'acme', status: 'ACTIVE', suspended: false },
          myRole: 'MEMBER',
          permissions: ['workspace:use'],
        }),
      )
      const otherOnline = create(WorkspaceSchema, {
        id: 'wrk_other',
        name: 'Other Online Box',
        lifecycle: WorkspaceLifecycle.REGISTERED,
        ownerScope: WorkspaceOwnerScope.USER,
        ownerUserId: 'usr_1',
        environment: { availability: EnvironmentAvailability.ONLINE, os: 'linux', arch: 'arm64' },
      })
      const targetOnline = create(WorkspaceSchema, {
        id: 'wks_new',
        name: 'Connected Box',
        lifecycle: WorkspaceLifecycle.REGISTERED,
        ownerScope: WorkspaceOwnerScope.USER,
        ownerUserId: 'usr_1',
        environment: { availability: EnvironmentAvailability.ONLINE, os: 'linux', arch: 'arm64' },
      })
      const targetOffline = create(WorkspaceSchema, {
        id: 'wks_new',
        name: 'Connected Box',
        lifecycle: WorkspaceLifecycle.REGISTERED,
        ownerScope: WorkspaceOwnerScope.USER,
        ownerUserId: 'usr_1',
        environment: { availability: EnvironmentAvailability.OFFLINE, os: 'linux', arch: 'arm64' },
      })
      vi.mocked(workspaceClient.listWorkspaces)
        .mockResolvedValueOnce(create(ListWorkspacesResponseSchema, { items: [otherOnline] }))
        .mockResolvedValueOnce(create(ListWorkspacesResponseSchema, { items: [otherOnline, targetOnline] }))
        .mockResolvedValueOnce(create(ListWorkspacesResponseSchema, { items: [otherOnline, targetOffline] }))
        .mockResolvedValue(create(ListWorkspacesResponseSchema, { items: [otherOnline] }))
      vi.mocked(workspacePairingClient.getPortalEnrollment).mockResolvedValueOnce(snapshot(State.COMPLETE))
      vi.mocked(workspaceClient.getWorkspace).mockResolvedValueOnce(
        create(GetWorkspaceResponseSchema, { workspace: targetOnline }),
      )
      safeSessionSet(PORTAL_HANDLE, JSON.stringify(handle))
      vi.mocked(workspacePairingClient.getPortalEnrollment).mockReset()
      vi.mocked(workspacePairingClient.getPortalEnrollment)
        .mockResolvedValueOnce(snapshot(State.CLAIMED_BOUND))
        .mockResolvedValueOnce(snapshot(State.COMPLETE))

      await act(async () => {
        root.render(<QueryClientProvider client={queryClient}><WorkspacesSettingsPage /></QueryClientProvider>)
      })
      await act(async () => { await vi.advanceTimersByTimeAsync(100) })
      await act(async () => { await vi.advanceTimersByTimeAsync(2_100) })

      const m = getMessages('en')
      const dialog = () => document.querySelector('[role="dialog"]')!
      expect(dialog().textContent).toContain(m.workspaces_connectSuccess())

      // Next 5s poll observes target OFFLINE while another workspace remains online.
      await act(async () => { await vi.advanceTimersByTimeAsync(5_100) })
      expect(dialog().textContent).not.toContain(m.workspaces_connectSuccess())
      expect(dialog().textContent).toContain(m.workspaces_statusOffline())

      // Target disappears from the page (deleted or paged off); dialog must NOT revert to connected success.
      await act(async () => { await vi.advanceTimersByTimeAsync(5_100) })
      expect(dialog().textContent).not.toContain(m.workspaces_connectSuccess())
      expect(dialog().textContent).toContain(m.workspaces_statusOffline())
    } finally {
      vi.useRealTimers()
    }
  })

  it.each([State.AWAITING_APPROVAL, State.APPROVED, State.CLAIMED_BOUND, State.DENIED])(
    'restores only after server verification for state %s, then fences rapid team switches', async (state) => {
      safeSessionSet(PORTAL_HANDLE, JSON.stringify(handle))
      vi.mocked(tenantClient.getCurrentTenant).mockResolvedValue(create(GetCurrentTenantResponseSchema, {
        tenant: { id: handle.tenantId }, permissions: ['workspace:use'],
      }))
      vi.mocked(workspaceClient.listWorkspaces).mockResolvedValue(create(ListWorkspacesResponseSchema))
      const pending = Promise.withResolvers<ReturnType<typeof snapshot>>()
      vi.mocked(workspacePairingClient.getPortalEnrollment).mockReturnValueOnce(pending.promise)
      await act(async () => {
        root.render(<QueryClientProvider client={queryClient}><WorkspacesSettingsPage /></QueryClientProvider>)
      })
      await vi.waitFor(() => expect(workspacePairingClient.getPortalEnrollment).toHaveBeenCalledOnce())
      expect(document.querySelector('[role="dialog"]')).toBeNull()
      await act(async () => { pending.resolve(snapshot(state)) })
      if (state === State.DENIED) {
        expect(safeSessionGet(PORTAL_HANDLE)).toBeNull()
        expect(document.querySelector('[role="dialog"]')).toBeNull()
        return
      }
      const m = getMessages('en')
      const text = state === State.AWAITING_APPROVAL ? workdir : m.workspaces_connectConnecting()
      await vi.waitFor(() => expect(document.body.textContent).toContain(text))
      act(() => {
        setCurrentTeamId('tnt_2')
        expect(safeSessionGet(PORTAL_HANDLE)).toBeNull()
        setCurrentTeamId(handle.tenantId)
      })
      expect(document.body.textContent).not.toContain(text)
    },
  )

  it.each([WorkspaceOwnerScope.TENANT, WorkspaceOwnerScope.USER])(
    'restores issued scope %s without inventing locked settings and requires confirmation', async (ownerScope) => {
      safeSessionSet(PORTAL_HANDLE, JSON.stringify(handle))
      vi.mocked(tenantClient.getCurrentTenant).mockResolvedValue(create(GetCurrentTenantResponseSchema, {
        tenant: { id: handle.tenantId }, permissions: ['workspace:use', 'workspace:manage'],
      }))
      vi.mocked(workspaceClient.listWorkspaces).mockResolvedValue(create(ListWorkspacesResponseSchema))
      const recovery = Promise.withResolvers<ReturnType<typeof snapshot>>()
      vi.mocked(workspacePairingClient.getPortalEnrollment)
        .mockReturnValueOnce(recovery.promise)
        .mockResolvedValue(snapshot(State.ISSUED, ownerScope))
      vi.mocked(workspacePairingClient.createPortalEnrollment).mockRejectedValueOnce({ status: 503 })
      await act(async () => {
        root.render(<QueryClientProvider client={queryClient}><WorkspacesSettingsPage /></QueryClientProvider>)
      })
      const m = getMessages('en')
      await vi.waitFor(() => expect(workspacePairingClient.getPortalEnrollment).toHaveBeenCalledOnce())
      await act(async () => { recovery.resolve(snapshot(State.ISSUED, ownerScope)) })
      await act(async () => { findButtonByText(m.workspaces_connectButton(), container)!.click() })
      const scope = ownerScope === WorkspaceOwnerScope.TENANT
        ? m.workspaces_connectScopeTenantOption() : m.workspaces_connectScopeUserOption()
      expect(document.body.textContent).toContain(m.workspaces_portalApprovalConfirmScope({ scope }))
      expect(document.body.textContent).toContain(m.workspaces_portalApprovalRestoreIssued())
      for (const id of ['workspace-connect-name', 'workspace-connect-workdir']) {
        const input = document.getElementById(id) as HTMLInputElement
        expect(input.disabled).toBe(false)
        expect(input.value).toBe('')
      }
      const regenerate = findButtonByText(m.workspaces_connectRegenerate())!
      expect(regenerate.disabled).toBe(true)
      expect(workspacePairingClient.createPortalEnrollment).not.toHaveBeenCalled()
      const confirm = document.querySelector<HTMLInputElement>('form input[type="checkbox"]')!
      await act(async () => { confirm.click() })
      expect(confirm.checked).toBe(true)
      expect(regenerate.disabled).toBe(false)
      const selector = document.getElementById('workspace-connect-scope')!
      expect(selector.textContent).toContain(scope)
      const shared = ownerScope === WorkspaceOwnerScope.TENANT
      const nextScope = shared ? m.workspaces_connectScopeUserOption() : m.workspaces_connectScopeTenantOption()
      await act(async () => {
        selector.focus()
        selector.dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowDown', bubbles: true }))
      })
      const option = [...document.querySelectorAll<HTMLElement>('[role="option"]')]
        .find((item) => item.textContent?.includes(nextScope))!
      await act(async () => { option.click() })
      expect(selector.textContent).toContain(nextScope)
      expect(document.body.textContent).toContain(`${m.workspaces_connectScopeLabel()}: ${scope}`)
      expect(confirm.checked).toBe(false)
      expect(regenerate.disabled).toBe(true)
      await act(async () => { confirm.click() })
      expect(regenerate.disabled).toBe(false)
      await act(async () => { regenerate.click() })
      expect(workspacePairingClient.createPortalEnrollment).toHaveBeenCalledWith(
        { ownerScope: shared ? WorkspaceOwnerScope.USER : WorkspaceOwnerScope.TENANT, displayName: '', workdir: '' },
        expect.anything(),
      )
      expect(document.body.textContent).toContain(m.workspaces_portalApprovalMaintenance())
      expect(JSON.parse(safeSessionGet(PORTAL_HANDLE)!)).toEqual(handle)
    },
  )

  it('discards an account mismatch without querying the saved enrollment', async () => {
    safeSessionSet(PORTAL_HANDLE, JSON.stringify({ ...handle, actorId: 'usr_other' }))
    vi.mocked(tenantClient.getCurrentTenant).mockResolvedValue(create(GetCurrentTenantResponseSchema, {
      tenant: { id: handle.tenantId }, permissions: ['workspace:use'],
    }))
    vi.mocked(workspaceClient.listWorkspaces).mockResolvedValue(create(ListWorkspacesResponseSchema))
    await act(async () => {
      root.render(<QueryClientProvider client={queryClient}><WorkspacesSettingsPage /></QueryClientProvider>)
    })
    await vi.waitFor(() => expect(safeSessionGet(PORTAL_HANDLE)).toBeNull())
    expect(workspacePairingClient.getPortalEnrollment).not.toHaveBeenCalled()
  })

  it('indexes workspaces in settings search and redacts workspace secrets in localized toast errors', () => {
    const m = getMessages('en')
    const hits = searchSettings('workspace', m, {
      mobile: false,
      sections: [{ id: 'workspaces', label: m.settings_workspaces_title() }],
      providers: [],
      models: [],
    })
    expect(hits.some((item) => item.section.id === 'workspaces')).toBe(true)

    const apiError = new MemohApiError({
      code: 'workspace.invalid_input',
      kind: 'invalid_input',
      status: 400,
      message: `invalid token ${VALID_TOKEN}`,
      retryable: false,
      retryAfterMs: null,
      requestId: 'req_1',
      traceId: null,
      fieldViolations: [],
      metadata: {},
      cause: null,
    })
    expect(formatLocalizedApiError(apiError, 'Request failed', { m }).message).not.toContain(VALID_TOKEN)
    expect(formatLocalizedApiError(new UserFacingError(`raw ${VALID_TOKEN}`), 'Safe fallback', { m }).message).toBe('Safe fallback')
  })

  it('localizes session-only enrollment guidance and upgrade/binding error messages across all three locales', async () => {
    await Promise.all([preloadLocale('en'), preloadLocale('zh'), preloadLocale('ja')])

    const makeApiErr = (code: string) =>
      new MemohApiError({
        code,
        kind: 'failed_precondition',
        status: 412,
        message: 'raw backend message',
        retryable: false,
        retryAfterMs: null,
        requestId: 'req_2',
        traceId: null,
        fieldViolations: [],
        metadata: {},
        cause: null,
      })

    const en = getMessages('en')
    expect(en.workspaces_connectConnecting()).toContain('Approved')
    expect(en.errors_workspace_credential_required()).not.toContain('machine credential')
    expect(en.errors_workspace_credential_revoked()).not.toContain('machine credential')

    for (const locale of ['zh', 'ja'] as const) {
      const localized = getMessages(locale)
      expect(localized.workspaces_connectConnecting()).not.toBe(en.workspaces_connectConnecting())
      expect(localized.workspaces_disableDescription()).not.toBe(en.workspaces_disableDescription())
      expect(localized.workspaces_deleteDescription({ name: 'Mac' })).not.toBe(en.workspaces_deleteDescription({ name: 'Mac' }))
      expect(localized.errors_workspace_client_upgrade_required()).not.toBe(
        en.errors_workspace_client_upgrade_required(),
      )
    }

    for (const locale of ['en', 'zh', 'ja'] as const) {
      const m = getMessages(locale)
      expect(
        formatLocalizedApiError(makeApiErr('workspace.client_upgrade_required'), 'fallback', { m }).message,
      ).toBe(m.errors_workspace_client_upgrade_required())
      expect(
        formatLocalizedApiError(makeApiErr('workspace.credential_required'), 'fallback', { m }).message,
      ).toBe(m.errors_workspace_credential_required())
      expect(
        formatLocalizedApiError(makeApiErr('workspace.credential_revoked'), 'fallback', { m }).message,
      ).toBe(m.errors_workspace_credential_revoked())
    }
  })
})
