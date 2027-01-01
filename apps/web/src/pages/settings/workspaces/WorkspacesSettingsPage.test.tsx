// @vitest-environment happy-dom
import { create } from '@bufbuild/protobuf'
import {
  ConnectTokenStatus,
  CreateConnectTokenResponseSchema,
  EnvironmentAvailability,
  GetConnectStatusResponseSchema,
  GetCurrentTenantResponseSchema,
  GetMeResponseSchema,
  GetWorkspaceResponseSchema,
  ListWorkspacesResponseSchema,
  MemohApiError,
  WorkspaceLifecycle,
  WorkspaceOwnerScope,
  WorkspaceSchema,
} from '@memoh/api-sdk'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act } from 'react'
import { createRoot } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { authKeys, setCurrentTeamId, setupApiClient, UserFacingError, type PlatformUserProfile } from '@/data'
import { accountClient, tenantClient, workspaceClient, workspacePairingClient } from '@/data/v2'
import { getMessages, preloadLocale } from '@/infra/i18n'
import { formatLocalizedApiError } from '@/shared/feedback/toast-error'
import { searchSettings } from '../settings-search'
import { WorkspacesSettingsPage } from './WorkspacesSettingsPage'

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
      createConnectToken: vi.fn<(...args: unknown[]) => Promise<unknown>>(),
      getConnectStatus: vi.fn<(...args: unknown[]) => Promise<unknown>>(),
    },
  }
})

const VALID_SHA = '0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef'
const VALID_TOKEN = 'mc_enr_dev_0123456789ABCDEFGHIJKL'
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
  act(() => root.unmount())
  container.remove()
  document.body.innerHTML = ''
  queryClient.clear()
  setCurrentTeamId('')
  vi.unstubAllGlobals()
  vi.clearAllMocks()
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
    expect(container.textContent).toContain('darwin / arm64')
    expect(container.textContent).toContain(m.workspaces_statusOnline())
    expect(container.textContent).toContain('Build Runner')
    expect(container.textContent).toContain('linux / amd64')
    expect(container.textContent).toContain(m.workspaces_statusOffline())
    expect(container.textContent).toContain('Archived Box')
    expect(container.textContent).toContain(m.workspaces_statusDisabled())

    // Member has manage menu only on the two private workspaces, not on the tenant-shared runner.
    const actionTriggers = container.querySelectorAll(`button[aria-label="${m.workspaces_actionsLabel()}"]`)
    expect(actionTriggers).toHaveLength(2)
  })

  it('never renders mc_enr_ in DOM, copies POSIX printf command once, and polls until server confirms ONLINE', async () => {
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
    vi.mocked(workspacePairingClient.createConnectToken).mockResolvedValue(
      create(CreateConnectTokenResponseSchema, {
        enrollmentId: 'wen_live',
        token: VALID_TOKEN,
        serverOrigin: ORIGIN,
        command: canonicalPosix(),
        powershellCommand: canonicalPs(),
        expiresAt: futureTimestamp(),
        ownerScope: WorkspaceOwnerScope.USER,
      }),
    )
    vi.mocked(workspacePairingClient.getConnectStatus)
      .mockResolvedValueOnce(
        create(GetConnectStatusResponseSchema, {
          enrollmentId: 'wen_live',
          status: ConnectTokenStatus.PENDING,
          expiresAt: futureTimestamp(),
        }),
      )
      .mockResolvedValueOnce(
        create(GetConnectStatusResponseSchema, {
          enrollmentId: 'wen_live',
          status: ConnectTokenStatus.REDEEMED,
          workspaceId: 'wrk_new',
          workspaceName: 'Lab Studio',
        }),
      )
    vi.mocked(workspaceClient.getWorkspace)
      .mockResolvedValueOnce(
        create(GetWorkspaceResponseSchema, {
          workspace: create(WorkspaceSchema, {
            id: 'wrk_new',
            name: 'Lab Studio',
            lifecycle: WorkspaceLifecycle.REGISTERED,
            environment: { availability: EnvironmentAvailability.OFFLINE },
          }),
        }),
      )
      .mockResolvedValueOnce(
        create(GetWorkspaceResponseSchema, {
          workspace: create(WorkspaceSchema, {
            id: 'wrk_new',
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

    await act(async () => {
      findButtonByText(m.workspaces_connectGenerate())!.click()
    })
    await vi.waitFor(() => {
      expect(findButtonByText(m.workspaces_connectCopyWithCode())).not.toBeNull()
    })

    // Security invariant: mc_enr_ token must NEVER appear anywhere in DOM.
    expect(document.body.innerHTML).not.toContain('mc_enr_')
    expect(document.body.textContent).not.toContain('mc_enr_')
    expect(document.body.textContent).toContain(m.workspaces_connectPrivateWarning())

    // Switching to Windows PowerShell forces two-step setup with no one-click copy button.
    await act(async () => {
      findButtonByText(m.workspaces_platformPowerShell())!.click()
    })
    expect(findButtonByText(m.workspaces_connectCopyWithCode())).toBeNull()
    expect(document.body.textContent).toContain(m.workspaces_connectWindowsManualRequired())
    expect(document.body.innerHTML).not.toContain('mc_enr_')

    // Switch back to POSIX and perform the single copy.
    await act(async () => {
      findButtonByText(m.workspaces_platformPosix())!.click()
    })
    vi.useFakeTimers()
    await act(async () => {
      findButtonByText(m.workspaces_connectCopyWithCode())!.click()
      await Promise.resolve()
    })
    expect(written).toHaveLength(1)
    expect(written[0]).toContain(VALID_TOKEN)
    expect(document.body.innerHTML).not.toContain('mc_enr_')

    // Advance timer so GetConnectStatus poll observes REDEEMED -> transitions to Connecting view.
    // REDEEMED must NOT report connected while the registered workspace is still OFFLINE.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(2_100)
    })
    expect(document.body.textContent).toContain(m.workspaces_connectConnecting())
    expect(document.body.textContent).not.toContain(m.workspaces_connectSuccess())
    expect(document.body.textContent).toContain('Lab Studio')

    // Advance timer so getWorkspace poll observes ONLINE -> confirms Workspace connected and refreshes list.
    await act(async () => {
      await vi.advanceTimersByTimeAsync(2_100)
    })
    expect(document.body.textContent).toContain(m.workspaces_connectSuccess())
    expect(vi.mocked(workspaceClient.listWorkspaces).mock.calls.length).toBeGreaterThanOrEqual(2)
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
    expect(en.workspaces_connectConnecting()).toContain('Workspace registered')
    expect(en.workspaces_disableDescription()).toContain('session bindings are kept')
    expect(en.workspaces_deleteDescription()).toContain('revokes its active session binding')
    expect(en.errors_workspace_credential_required()).not.toContain('machine credential')
    expect(en.errors_workspace_credential_revoked()).not.toContain('machine credential')

    for (const locale of ['zh', 'ja'] as const) {
      const localized = getMessages(locale)
      expect(localized.workspaces_connectConnecting()).not.toBe(en.workspaces_connectConnecting())
      expect(localized.workspaces_disableDescription()).not.toBe(en.workspaces_disableDescription())
      expect(localized.workspaces_deleteDescription()).not.toBe(en.workspaces_deleteDescription())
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
