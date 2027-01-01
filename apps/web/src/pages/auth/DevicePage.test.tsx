// @vitest-environment happy-dom
import { create } from '@bufbuild/protobuf'
import { timestampFromDate } from '@bufbuild/protobuf/wkt'
import {
  InspectDeviceAuthorizationResponseSchema,
  InspectNativeLoginResponseSchema,
  TenantMembershipSchema,
  TenantSchema,
} from '@memoh/api-sdk'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { act, type ChangeEvent, type ReactNode } from 'react'
import { createRoot, type Root } from 'react-dom/client'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { PlatformApiError, type apiErrorStatus, type isPlatformApiErrorReason } from '@/data/transport/errors'
import { DevicePage, parseDevicePageParams } from './DevicePage'

type AsyncMock = (...args: unknown[]) => Promise<unknown>
type VoidMock = (...args: unknown[]) => void

const {
  routerState,
  sessionState,
  sessionListeners,
  authClientMock,
  nativeSessionClientMock,
  assertBrowserSessionActorMock,
  toastApiErrorMock,
  MESSAGES,
} = vi.hoisted(() => ({
  routerState: { searchStr: '' },
  sessionState: {
    authVersion: 1,
    currentUser: { id: 'usr_owner_1', email: 'owner@example.com' },
    patTeams: [
      { team_id: 'team_a', name: 'Team Alpha' },
      { team_id: 'team_b', name: 'Team Beta' },
    ],
  },
  sessionListeners: new Set<() => void>(),
  authClientMock: {
    inspectDeviceAuthorization: vi.fn<AsyncMock>(),
    approveDeviceAuthorization: vi.fn<AsyncMock>(),
    denyDeviceAuthorization: vi.fn<AsyncMock>(),
  },
  nativeSessionClientMock: {
    inspectNativeLogin: vi.fn<AsyncMock>(),
    approveNativeLogin: vi.fn<AsyncMock>(),
    denyNativeLogin: vi.fn<AsyncMock>(),
  },
  assertBrowserSessionActorMock: vi.fn<AsyncMock>(),
  toastApiErrorMock: vi.fn<VoidMock>(),
  MESSAGES: {
    auth_signedInAs: ({ account }: { account: string }) => `Signed in as ${account}`,
    auth_deviceSessionChanged: () => 'Your sign-in changed. Reload this page to review the request again before deciding.',
    auth_deviceTitle: () => 'Authorize CLI device',
    auth_deviceSubtitle: () => 'Review the requested CLI permissions before granting access to your account.',
    auth_deviceCodeLabel: () => 'User code',
    auth_deviceLookup: () => 'Review request',
    auth_deviceClientName: () => 'Client',
    auth_deviceRequestedScopes: () => 'Requested permissions',
    auth_deviceScopedTenant: () => 'Scoped team',
    auth_deviceAllTenants: () => 'All your teams',
    auth_deviceExpiresAt: () => 'Expires at',
    auth_deviceApprove: () => 'Approve access',
    auth_deviceDeny: () => 'Deny',
    auth_deviceApproved: () => 'Device authorized. You can return to your terminal.',
    auth_deviceDenied: () => 'Device authorization denied.',
    auth_deviceExpired: () => 'This authorization request has expired. Start a new request from your device and try again.',
    auth_deviceNativeTitle: () => 'Sign in on this device',
    auth_deviceNativeSubtitle: () => 'Confirm this request to grant this device a full account sign-in session.',
    auth_deviceNativeFullSessionTitle: () => 'Full account session (not a restricted PAT)',
    auth_deviceNativeFullSessionDesc: () =>
      'Approving gives this device the same full account session as your web sign-in, shared by the local desktop app and new standard terminals—not a scope-limited personal access token.',
    auth_deviceNativeLogoutNotice: () =>
      'Signing out from any entry on this device signs out all linked entries on this device, without affecting your other devices.',
    auth_deviceNativeSource: () => 'Request source',
    auth_deviceNativeTeam: () => 'Active team',
    auth_deviceNativeApprove: () => 'Approve sign-in',
    auth_deviceNativeApproved: () => 'Device signed in. You can return to your app or terminal.',
    auth_deviceNativeDenied: () => 'Device sign-in request denied.',
    common_reloadPage: () => 'Reload page',
    common_loadFailed: () => 'Load failed',
    auth_deviceDecisionFailed: () => 'Decision not submitted',
    credential_scope_iam_self_read: () => 'Read own profile & teams',
    credential_scope_workspace_use: () => 'Use workspaces',
  },
}))

function emitSessionChange(nextVersion: number) {
  sessionState.authVersion = nextVersion
  for (const listener of sessionListeners) listener()
}

vi.mock('@tanstack/react-router', () => ({
  useRouterState: <T,>(opts: { select: (state: { location: { searchStr: string } }) => T }) =>
    opts.select({ location: { searchStr: routerState.searchStr } }),
}))

vi.mock('@/data/v2', () => ({
  authClient: authClientMock,
  nativeSessionClient: nativeSessionClientMock,
}))

vi.mock('@/data', async () => {
  const errors = await vi.importActual<{
    apiErrorStatus: typeof apiErrorStatus
    isPlatformApiErrorReason: typeof isPlatformApiErrorReason
  }>('@/data/transport/errors')
  return {
    apiErrorStatus: errors.apiErrorStatus,
    isPlatformApiErrorReason: errors.isPlatformApiErrorReason,
    authKeys: { all: ['auth'] as const },
    assertBrowserSessionActor: (...args: unknown[]) => assertBrowserSessionActorMock(...args),
    getAuthRequestVersion: () => sessionState.authVersion,
    onBrowserSessionChange: (listener: () => void) => {
      sessionListeners.add(listener)
      return () => { sessionListeners.delete(listener) }
    },
    useCurrentUserQuery: () => ({ data: sessionState.currentUser }),
    useTeamsQuery: () => ({ data: sessionState.patTeams }),
  }
})

vi.mock('@/infra/chunk-recovery', () => ({
  reloadCurrentPage: vi.fn<VoidMock>(),
}))

vi.mock('@/shared/feedback/toast-error', () => ({
  formatLocalizedApiError: (_err: unknown, fallback: string) => ({ message: fallback }),
  toastApiError: (...args: unknown[]) => toastApiErrorMock(...args),
}))

vi.mock('@/infra/i18n', () => ({
  useLocale: () => ({ locale: 'en' }),
  useMessages: () => MESSAGES,
}))

vi.mock('./AuthFullscreenLayout', () => ({
  AuthFullscreenLayout: ({ title, subtitle, children }: { title: string; subtitle?: string; children: ReactNode }) => (
    <section>
      <h1>{title}</h1>
      {subtitle && <p>{subtitle}</p>}
      {children}
    </section>
  ),
}))

vi.mock('@memohai/ui', () => ({
  Button: ({
    children,
    onClick,
    disabled,
    type = 'button',
  }: {
    children: ReactNode
    onClick?: () => void
    disabled?: boolean
    type?: 'button' | 'submit' | 'reset'
  }) => (
    <button type={type} disabled={disabled} onClick={onClick}>{children}</button>
  ),
  CalloutBanner: ({
    title,
    description,
    details,
  }: {
    title?: ReactNode
    description?: ReactNode
    details?: ReactNode
  }) => (
    <div data-testid="callout">
      {title && <strong>{title}</strong>}
      {description && <p>{description}</p>}
      {details}
    </div>
  ),
  Input: ({
    id,
    value,
    onChange,
    placeholder,
  }: {
    id?: string
    value?: string
    onChange?: (event: ChangeEvent<HTMLInputElement>) => void
    placeholder?: string
  }) => (
    <input id={id} value={value} onChange={onChange} placeholder={placeholder} />
  ),
  Select: ({
    label,
    value,
    disabled,
    options,
    onValueChange,
  }: {
    label: string
    value: string
    disabled?: boolean
    options: readonly { value: string; label: string }[]
    onValueChange: (value: string) => void
  }) => (
    <select
      aria-label={label}
      disabled={disabled}
      value={value}
      onChange={event => onValueChange(event.target.value)}
    >
      {options.map(option => (
        <option key={option.value} value={option.value}>{option.label}</option>
      ))}
    </select>
  ),
  Spinner: () => <span data-testid="spinner">Loading</span>,
}))

async function flush() {
  await act(async () => {
    await Promise.resolve()
    await Promise.resolve()
    await Promise.resolve()
  })
  if (vi.isFakeTimers()) {
    await act(async () => {
      await vi.advanceTimersByTimeAsync(0)
    })
  } else {
    await act(async () => {
      await new Promise(resolve => setTimeout(resolve, 0))
    })
  }
}

function makeNativeInspectResponse(expiresAt = new Date(Date.now() + 5 * 60_000)) {
  const alpha = create(TenantMembershipSchema, {
    tenant: create(TenantSchema, { id: 'tnt_alpha', slug: 'alpha', displayName: 'Alpha Studio' }),
  })
  const beta = create(TenantMembershipSchema, {
    tenant: create(TenantSchema, { id: 'tnt_beta', slug: 'beta', displayName: 'Beta Lab' }),
  })
  return create(InspectNativeLoginResponseSchema, {
    clientName: 'Memoh Desktop (macOS)',
    expiresAt: timestampFromDate(expiresAt),
    availableTeams: [alpha, beta],
    currentTeam: alpha,
    clientIpMasked: '203.0.113.x',
    userAgentSummary: 'memoh-daemon/2.0 (darwin/arm64)',
  })
}

describe('parseDevicePageParams', () => {
  it('keeps legacy PAT mode unless mode=native is explicitly present', () => {
    expect(parseDevicePageParams('')).toEqual({ code: '', mode: 'pat' })
    expect(parseDevicePageParams('?user_code=abcd-efgh')).toEqual({ code: 'ABCD-EFGH', mode: 'pat' })
    expect(parseDevicePageParams('?code=abcd-efgh&mode=other')).toEqual({ code: 'ABCD-EFGH', mode: 'pat' })
    expect(parseDevicePageParams('?mode=native&user_code=wxyz-1234')).toEqual({ code: 'WXYZ-1234', mode: 'native' })
    expect(parseDevicePageParams('?mode=NATIVE')).toEqual({ code: '', mode: 'native' })
  })
})

describe('DevicePage', () => {
  let container: HTMLDivElement
  let root: Root
  let queryClient: QueryClient

  beforeEach(() => {
    Reflect.set(globalThis, 'IS_REACT_ACT_ENVIRONMENT', true)
    routerState.searchStr = ''
    sessionState.authVersion = 1
    sessionState.currentUser = { id: 'usr_owner_1', email: 'owner@example.com' }
    sessionState.patTeams = [
      { team_id: 'team_a', name: 'Team Alpha' },
      { team_id: 'team_b', name: 'Team Beta' },
    ]
    sessionListeners.clear()
    vi.resetAllMocks()
    assertBrowserSessionActorMock.mockResolvedValue(undefined)
    authClientMock.approveDeviceAuthorization.mockResolvedValue({})
    authClientMock.denyDeviceAuthorization.mockResolvedValue({})
    nativeSessionClientMock.approveNativeLogin.mockResolvedValue({})
    nativeSessionClientMock.denyNativeLogin.mockResolvedValue({})
    container = document.createElement('div')
    document.body.appendChild(container)
    root = createRoot(container)
    queryClient = new QueryClient({ defaultOptions: { queries: { retry: false } } })
  })

  afterEach(async () => {
    await act(async () => {
      root.unmount()
    })
    container.remove()
    queryClient.clear()
    vi.useRealTimers()
  })

  async function renderPage() {
    await act(async () => {
      root.render(
        <QueryClientProvider client={queryClient}>
          <DevicePage />
        </QueryClientProvider>,
      )
    })
    await flush()
  }

  function clickButton(label: string) {
    const button = Array.from(container.querySelectorAll('button')).find(el => el.textContent === label)
    expect(button).toBeTruthy()
    button!.click()
  }

  it('preserves legacy PAT device authorization flow when mode=native is absent', async () => {
    routerState.searchStr = '?user_code=PAT1-2345'
    authClientMock.inspectDeviceAuthorization.mockResolvedValue(
      create(InspectDeviceAuthorizationResponseSchema, {
        clientName: 'memohctl',
        requestedScopes: ['iam:self:read', 'workspace:use'],
        scopedTenantId: '',
        expiresAt: timestampFromDate(new Date(Date.now() + 5 * 60_000)),
      }),
    )

    await renderPage()

    expect(authClientMock.inspectDeviceAuthorization).toHaveBeenCalledWith(
      { userCode: 'PAT1-2345' },
      expect.objectContaining({ signal: expect.any(AbortSignal) }),
    )
    expect(nativeSessionClientMock.inspectNativeLogin).not.toHaveBeenCalled()
    expect(container.textContent).toContain('Authorize CLI device')
    expect(container.textContent).toContain('memohctl')
    expect(container.textContent).toContain('iam:self:read')
    expect(container.textContent).not.toContain('Full account session')

    const select = container.querySelector('select')
    if (!(select instanceof HTMLSelectElement)) throw new Error('Expected team select')
    await act(async () => {
      select.value = 'team_a'
      select.dispatchEvent(new Event('change', { bubbles: true }))
    })
    await act(async () => {
      clickButton('Approve access')
    })
    await flush()

    expect(authClientMock.approveDeviceAuthorization).toHaveBeenCalledWith(
      { userCode: 'PAT1-2345', scopedTenantId: 'team_a' },
      expect.objectContaining({ signal: expect.any(AbortSignal) }),
    )
    expect(nativeSessionClientMock.approveNativeLogin).not.toHaveBeenCalled()
    expect(container.textContent).toContain('Device authorized. You can return to your terminal.')
  })

  it('never silently upgrades manual user_code lookup without mode=native', async () => {
    routerState.searchStr = ''
    authClientMock.inspectDeviceAuthorization.mockResolvedValue(
      create(InspectDeviceAuthorizationResponseSchema, {
        clientName: 'memohctl',
        requestedScopes: ['iam:self:read'],
        scopedTenantId: '',
        expiresAt: timestampFromDate(new Date(Date.now() + 5 * 60_000)),
      }),
    )

    await renderPage()

    const input = container.querySelector('input#device-code')
    const form = container.querySelector('form')
    if (!(input instanceof HTMLInputElement) || !(form instanceof HTMLFormElement)) {
      throw new Error('Expected device code form')
    }
    await act(async () => {
      Object.getOwnPropertyDescriptor(HTMLInputElement.prototype, 'value')?.set?.call(input, 'abcd-efgh')
      input.dispatchEvent(new Event('input', { bubbles: true }))
    })
    await act(async () => {
      form.dispatchEvent(new Event('submit', { bubbles: true, cancelable: true }))
    })
    await flush()

    expect(authClientMock.inspectDeviceAuthorization).toHaveBeenCalledWith(
      { userCode: 'ABCD-EFGH' },
      expect.objectContaining({ signal: expect.any(AbortSignal) }),
    )
    expect(nativeSessionClientMock.inspectNativeLogin).not.toHaveBeenCalled()
  })

  it('renders full native login impact, source summary, team selection, and approves via nativeSessionClient', async () => {
    routerState.searchStr = '?mode=native&user_code=NATV-5678'
    nativeSessionClientMock.inspectNativeLogin.mockResolvedValue(makeNativeInspectResponse())

    await renderPage()

    expect(nativeSessionClientMock.inspectNativeLogin).toHaveBeenCalledWith(
      { userCode: 'NATV-5678' },
      expect.objectContaining({ signal: expect.any(AbortSignal) }),
    )
    expect(authClientMock.inspectDeviceAuthorization).not.toHaveBeenCalled()
    expect(container.textContent).toContain('Sign in on this device')
    expect(container.textContent).toContain('Full account session (not a restricted PAT)')
    expect(container.textContent).toContain('Signing out from any entry on this device signs out all linked entries on this device, without affecting your other devices.')
    expect(container.textContent).toContain('Memoh Desktop (macOS)')
    expect(container.textContent).toContain('memoh-daemon/2.0 (darwin/arm64) · 203.0.113.x')
    expect(container.textContent).toContain('Signed in as owner@example.com')

    const select = container.querySelector('select')
    if (!(select instanceof HTMLSelectElement)) throw new Error('Expected native team select')
    expect(select.value).toBe('tnt_alpha')
    expect(Array.from(select.options).map(option => option.textContent)).toEqual([
      'Alpha Studio (tnt_alpha)',
      'Beta Lab (tnt_beta)',
    ])
    expect(container.querySelector('code')?.textContent).toBe('tnt_alpha')
    await act(async () => {
      select.value = 'tnt_beta'
      select.dispatchEvent(new Event('change', { bubbles: true }))
    })
    expect(container.querySelector('code')?.textContent).toBe('tnt_beta')
    await act(async () => {
      clickButton('Approve sign-in')
    })
    await flush()

    expect(nativeSessionClientMock.approveNativeLogin).toHaveBeenCalledWith(
      { userCode: 'NATV-5678', tenantId: 'tnt_beta' },
      expect.objectContaining({ signal: expect.any(AbortSignal) }),
    )
    expect(authClientMock.approveDeviceAuthorization).not.toHaveBeenCalled()
    expect(container.textContent).toContain('Device signed in. You can return to your app or terminal.')
  })

  it('displays exact team ID alongside team name in single-team native approval mode', async () => {
    routerState.searchStr = '?mode=native&user_code=NATV-ONE1'
    const alpha = create(TenantMembershipSchema, {
      tenant: create(TenantSchema, { id: 'tnt_alpha', slug: 'alpha', displayName: 'Alpha Studio' }),
    })
    nativeSessionClientMock.inspectNativeLogin.mockResolvedValue(
      create(InspectNativeLoginResponseSchema, {
        clientName: 'Memoh setup: bind wks_123 to tnt_alpha',
        expiresAt: timestampFromDate(new Date(Date.now() + 5 * 60_000)),
        availableTeams: [alpha],
        currentTeam: alpha,
        clientIpMasked: '203.0.113.x',
        userAgentSummary: 'memoh-daemon/2.0 (linux/amd64)',
      }),
    )

    await renderPage()

    expect(container.querySelector('select')).toBeNull()
    expect(container.textContent).toContain('Memoh setup: bind wks_123 to tnt_alpha')
    expect(container.textContent).toContain('Alpha Studio')
    expect(container.querySelector('code')?.textContent).toBe('tnt_alpha')
  })

  it('renders team ID once without duplication when single native team has no display name or slug', async () => {
    routerState.searchStr = '?mode=native&user_code=NATV-SOLO'
    const solo = create(TenantMembershipSchema, {
      tenant: create(TenantSchema, { id: 'tnt_solo', slug: '', displayName: '' }),
    })
    nativeSessionClientMock.inspectNativeLogin.mockResolvedValue(
      create(InspectNativeLoginResponseSchema, {
        clientName: 'Memoh setup: bind wks_456 to tnt_solo',
        expiresAt: timestampFromDate(new Date(Date.now() + 5 * 60_000)),
        availableTeams: [solo],
        currentTeam: solo,
      }),
    )

    await renderPage()

    const code = container.querySelector('code')
    expect(code?.textContent).toBe('tnt_solo')
    expect(code?.parentElement?.textContent).toBe('tnt_solo')
  })

  it('denies native device login via nativeSessionClient', async () => {
    routerState.searchStr = '?mode=native&user_code=NATV-DENY'
    nativeSessionClientMock.inspectNativeLogin.mockResolvedValue(makeNativeInspectResponse())

    await renderPage()

    await act(async () => {
      clickButton('Deny')
    })
    await flush()

    expect(nativeSessionClientMock.denyNativeLogin).toHaveBeenCalledWith(
      { userCode: 'NATV-DENY' },
      expect.objectContaining({ signal: expect.any(AbortSignal) }),
    )
    expect(authClientMock.denyDeviceAuthorization).not.toHaveBeenCalled()
    expect(container.textContent).toContain('Device sign-in request denied.')
  })

  it('rejects stale native approval when browser session version changes', async () => {
    routerState.searchStr = '?mode=native&user_code=NATV-STALE'
    nativeSessionClientMock.inspectNativeLogin.mockResolvedValue(makeNativeInspectResponse())

    await renderPage()

    await act(async () => {
      emitSessionChange(2)
    })
    await flush()

    expect(container.textContent).toContain('Your sign-in changed.')
    expect(nativeSessionClientMock.approveNativeLogin).not.toHaveBeenCalled()
  })

  it('rejects stale native approval on click when auth version advances before submit', async () => {
    routerState.searchStr = '?mode=native&user_code=NATV-VERSION'
    nativeSessionClientMock.inspectNativeLogin.mockResolvedValue(makeNativeInspectResponse())

    await renderPage()

    sessionState.authVersion = 9
    await act(async () => {
      clickButton('Approve sign-in')
    })
    await flush()

    expect(nativeSessionClientMock.approveNativeLogin).not.toHaveBeenCalled()
    expect(container.textContent).toContain('Your sign-in changed.')
  })

  it('rejects stale native approval when actor verification detects account switch', async () => {
    routerState.searchStr = '?mode=native&user_code=NATV-ACTOR'
    nativeSessionClientMock.inspectNativeLogin.mockResolvedValue(makeNativeInspectResponse())

    await renderPage()

    assertBrowserSessionActorMock.mockRejectedValueOnce(
      new PlatformApiError(403, 'Account changed', { reason: 'ACCOUNT_CHANGED' }),
    )
    await act(async () => {
      clickButton('Approve sign-in')
    })
    await flush()

    expect(nativeSessionClientMock.approveNativeLogin).not.toHaveBeenCalled()
    expect(container.textContent).toContain('Your sign-in changed.')
  })

  it('blocks approval and shows expired notice once native request expires', async () => {
    vi.useFakeTimers()
    vi.setSystemTime(new Date('2026-12-31T10:00:00.000Z'))
    routerState.searchStr = '?mode=native&user_code=NATV-EXP'
    nativeSessionClientMock.inspectNativeLogin.mockResolvedValue(
      makeNativeInspectResponse(new Date('2026-12-31T10:00:05.000Z')),
    )

    await renderPage()

    await act(async () => {
      await vi.advanceTimersByTimeAsync(5_001)
    })

    expect(container.textContent).toContain('This authorization request has expired.')
    const approveButton = Array.from(container.querySelectorAll('button')).find(
      el => el.textContent === 'Approve sign-in',
    )
    if (!(approveButton instanceof HTMLButtonElement)) throw new Error('Expected approve button')
    expect(approveButton.disabled).toBe(true)
    await act(async () => {
      approveButton.click()
    })
    expect(nativeSessionClientMock.approveNativeLogin).not.toHaveBeenCalled()
  })
})
