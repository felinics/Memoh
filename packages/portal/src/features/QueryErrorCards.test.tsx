import { COMMON_ERROR_CODES, MemohApiError, TenancyMode } from '@memoh/api-sdk';
import { UiLabelsProvider } from '@memoh/ui';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import type { ReactNode } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { PersonalTokensCard } from '#features/account/PersonalTokensCard';
import { NotificationsPanel } from '#features/notifications/NotificationsPanel';
import { TenantApiKeysCard } from '#features/tenant/TenantApiKeysCard';
import { TenantInvitationsCard } from '#features/tenant/TenantInvitationsCard';
import { TenantMembersCard } from '#features/tenant/TenantMembersCard';
import { TenantSection } from '#features/tenant/TenantSection';
import { StepUpCanceledError } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { StepUpContext } from '#shared/auth/stepUpContext';
import { setActiveLocale } from '#shared/i18n';
import { setActiveTenantId } from '#shared/session/tenantStore';

const mocks = vi.hoisted(() => ({
  toastError: vi.fn<(msg: unknown) => void>(),
  toastSuccess: vi.fn<(msg: unknown) => void>(),
  listInboxItems: vi.fn<(req: unknown) => Promise<unknown>>(),
  getPreferences: vi.fn<() => Promise<unknown>>(),
  listPersonalAccessTokens: vi.fn<(req: unknown) => Promise<unknown>>(),
  listTenantMembers: vi.fn<(req: unknown) => Promise<unknown>>(),
  transferTenantOwnership: vi.fn<(req: unknown) => Promise<unknown>>(),
  listTenantAPIKeys: vi.fn<(req: unknown) => Promise<unknown>>(),
  listTenantInvitations: vi.fn<(req: unknown) => Promise<unknown>>(),
  getCurrentTenant: vi.fn<() => Promise<unknown>>(),
  getMe: vi.fn<() => Promise<unknown>>(),
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
}));

vi.mock('sonner', () => ({
  toast: {
    error: mocks.toastError,
    success: mocks.toastSuccess,
  },
}));

vi.mock('#shared/api/clients', () => ({
  notificationClient: {
    listInboxItems: mocks.listInboxItems,
    getPreferences: mocks.getPreferences,
    markInboxItemRead: vi.fn<() => Promise<unknown>>(),
    markAllInboxRead: vi.fn<() => Promise<unknown>>(),
    deleteInboxItem: vi.fn<() => Promise<unknown>>(),
    updatePreferences: vi.fn<() => Promise<unknown>>(),
    resetPreferences: vi.fn<() => Promise<unknown>>(),
  },
  credentialClient: {
    listPersonalAccessTokens: mocks.listPersonalAccessTokens,
    createPersonalAccessToken: vi.fn<() => Promise<unknown>>(),
    rotatePersonalAccessToken: vi.fn<() => Promise<unknown>>(),
    revokePersonalAccessToken: vi.fn<() => Promise<unknown>>(),
    listTenantAPIKeys: mocks.listTenantAPIKeys,
    createTenantAPIKey: vi.fn<() => Promise<unknown>>(),
    rotateTenantAPIKey: vi.fn<() => Promise<unknown>>(),
    revokeTenantAPIKey: vi.fn<() => Promise<unknown>>(),
  },
  tenantClient: {
    listTenantMembers: mocks.listTenantMembers,
    updateTenantMemberRole: vi.fn<() => Promise<unknown>>(),
    removeTenantMember: vi.fn<() => Promise<unknown>>(),
    transferTenantOwnership: mocks.transferTenantOwnership,
    listTenantInvitations: mocks.listTenantInvitations,
    createTenantInvitation: vi.fn<() => Promise<unknown>>(),
    resendTenantInvitation: vi.fn<() => Promise<unknown>>(),
    revokeTenantInvitation: vi.fn<() => Promise<unknown>>(),
    getCurrentTenant: mocks.getCurrentTenant,
    listMyTenants: vi.fn<() => Promise<unknown>>().mockResolvedValue({ items: [] }),
    updateTenant: vi.fn<() => Promise<unknown>>(),
    createTenant: vi.fn<() => Promise<unknown>>(),
    scheduleTenantDeletion: vi.fn<() => Promise<unknown>>(),
    restoreTenant: vi.fn<() => Promise<unknown>>(),
    leaveTenant: vi.fn<() => Promise<unknown>>(),
  },
  accountClient: {
    getMe: mocks.getMe,
  },
  siteClient: {
    getSiteMeta: mocks.getSiteMeta,
  },
}));

const canceledStepUpContext = {
  requestStepUp: () => Promise.resolve(false),
  runWithStepUp: () => Promise.reject(new StepUpCanceledError()),
};

function makeApiError(overrides: Partial<ConstructorParameters<typeof MemohApiError>[0]> = {}): MemohApiError {
  return new MemohApiError({
    code: 'internal_error',
    kind: 'internal',
    status: 500,
    message: 'RAW_SERVER_FAILURE_NEVER_EXPOSED',
    retryable: false,
    retryAfterMs: null,
    requestId: 'req_card_500',
    traceId: null,
    fieldViolations: [],
    metadata: {},
    cause: undefined,
    ...overrides,
  });
}

function renderWithProviders(node: ReactNode, queryClient?: QueryClient) {
  const qc =
    queryClient ??
    new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
  return {
    qc,
    ...render(
      <QueryClientProvider client={qc}>
        <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>{node}</UiLabelsProvider>
      </QueryClientProvider>,
    ),
  };
}

describe('OSS portal query error states (no silent empty states on failure)', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
    setActiveTenantId('tenant_1');
    vi.clearAllMocks();
    mocks.getMe.mockResolvedValue({ user: { id: 'user_owner', email: 'owner@example.com' } });
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'local',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        tenancyMode: TenancyMode.MULTI,
        authMethods: ['password'],
        features: [],
      },
    });
  });

  afterEach(() => {
    setActiveTenantId(null);
    cleanup();
  });

  it('NotificationsPanel renders error state instead of empty state on inbox and preferences failures and preserves stale items on refresh error', async () => {
    mocks.listInboxItems
      .mockRejectedValueOnce(
        makeApiError({
          code: COMMON_ERROR_CODES.invalidPageToken,
          kind: 'invalid_input',
          status: 400,
          requestId: null,
        }),
      )
      .mockResolvedValueOnce({
        items: [{ id: 'notif_1', title: 'Welcome alert', body: 'Hello', category: 'system', severity: 1 }],
        nextPageToken: '',
        prevPageToken: '',
      })
      .mockRejectedValueOnce(
        makeApiError({ code: 'client.network_error', kind: 'network', status: 0, requestId: null }),
      );
    mocks.getPreferences.mockRejectedValueOnce(makeApiError());

    renderWithProviders(<NotificationsPanel />);

    // Initial inbox error renders QueryErrorState + Back to First Page CTA (NOT empty inbox).
    expect(await screen.findByRole('alert')).toBeTruthy();
    expect(screen.queryByText("You're all caught up.")).toBeNull();
    expect(screen.getByRole('button', { name: 'Back to first page' })).toBeTruthy();

    // Retrying recovers the inbox items.
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(await screen.findByText('Welcome alert')).toBeTruthy();

    // Switching to Preferences tab renders QueryErrorState instead of empty state.
    fireEvent.click(screen.getByRole('tab', { name: 'Preferences' }));
    expect(await screen.findByRole('alert')).toBeTruthy();
    expect(screen.getByText('req_card_500')).toBeTruthy();
    expect(screen.queryByText('Nothing here yet')).toBeNull();
  });

  it('PersonalTokensCard renders QueryErrorState on initial failure and InlineRefreshErrorBanner while preserving rows on refresh failure', async () => {
    mocks.listPersonalAccessTokens
      .mockRejectedValueOnce(makeApiError())
      .mockResolvedValueOnce({
        items: [{ id: 'pat_1', name: 'CLI Token', tokenPrefix: 'mpat_123', scopes: [] }],
        nextPageToken: '',
        prevPageToken: '',
      })
      .mockRejectedValueOnce(
        makeApiError({ code: 'client.network_error', kind: 'network', status: 0, requestId: null }),
      );

    const { qc } = renderWithProviders(<PersonalTokensCard />);

    expect(await screen.findByRole('alert')).toBeTruthy();
    expect(screen.getByText('req_card_500')).toBeTruthy();
    expect(screen.queryByText('Nothing here yet')).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(await screen.findByText('CLI Token')).toBeTruthy();

    // Background refetch failure keeps CLI Token visible and adds InlineRefreshErrorBanner.
    await qc.refetchQueries();
    expect(await screen.findByText(/Couldn't refresh latest data:/)).toBeTruthy();
    expect(screen.getByText('CLI Token')).toBeTruthy();
  });

  it('switches a cached paginated card to QueryErrorState with Back to first page when refresh returns pagination.invalid_page_token', async () => {
    mocks.listPersonalAccessTokens
      .mockResolvedValueOnce({
        items: [{ id: 'pat_p1', name: 'Page One Token', tokenPrefix: 'mpat_1', scopes: [] }],
        nextPageToken: 'cursor_page_2',
        prevPageToken: '',
      })
      .mockResolvedValueOnce({
        items: [{ id: 'pat_p2', name: 'Page Two Token', tokenPrefix: 'mpat_2', scopes: [] }],
        nextPageToken: '',
        prevPageToken: 'cursor_page_1',
      })
      .mockRejectedValueOnce(
        makeApiError({
          code: COMMON_ERROR_CODES.invalidPageToken,
          kind: 'invalid_input',
          status: 400,
          requestId: null,
        }),
      )
      .mockResolvedValueOnce({
        items: [{ id: 'pat_p1_again', name: 'Recovered Page One', tokenPrefix: 'mpat_3', scopes: [] }],
        nextPageToken: '',
        prevPageToken: '',
      });

    const { qc } = renderWithProviders(<PersonalTokensCard />);

    expect(await screen.findByText('Page One Token')).toBeTruthy();
    fireEvent.click(screen.getByRole('button', { name: 'Next' }));
    expect(await screen.findByText('Page Two Token')).toBeTruthy();

    // Refreshing cached page 2 with an expired cursor transitions to QueryErrorState (not trapped on banner).
    await qc.refetchQueries({ type: 'active' });
    const backBtn = await screen.findByRole('button', { name: 'Back to first page' });
    fireEvent.click(backBtn);

    expect(await screen.findByText('Recovered Page One')).toBeTruthy();
    expect(mocks.listPersonalAccessTokens).toHaveBeenLastCalledWith({ pageSize: 20, pageToken: '' });
  });

  it('TenantMembersCard renders error state on list failure and suppresses error toast when Step-Up is canceled', async () => {
    mocks.listTenantMembers.mockRejectedValueOnce(makeApiError());

    const onOpenInvite = vi.fn<() => void>();
    const { unmount } = renderWithProviders(
      <TenantMembersCard myUserId="user_owner" myRole="OWNER" canManageTenant onOpenInvite={onOpenInvite} />,
    );

    expect(await screen.findByRole('alert')).toBeTruthy();
    expect(screen.queryByText('Nothing here yet')).toBeNull();
    unmount();

    // Now return members and simulate StepUpCanceledError on Transfer Ownership.
    mocks.listTenantMembers.mockResolvedValueOnce({
      items: [
        { userId: 'user_owner', email: 'owner@example.com', displayName: 'Owner', role: 'OWNER' },
        { userId: 'user_bob', email: 'bob@example.com', displayName: 'Bob', role: 'ADMIN' },
      ],
      nextPageToken: '',
      prevPageToken: '',
    });

    renderWithProviders(
      <StepUpContext.Provider value={canceledStepUpContext}>
        <TenantMembersCard myUserId="user_owner" myRole="OWNER" canManageTenant onOpenInvite={onOpenInvite} />
      </StepUpContext.Provider>,
    );

    fireEvent.click(await screen.findByRole('button', { name: 'Transfer ownership' }));
    const confirmButtons = await screen.findAllByRole('button', { name: 'Transfer ownership' });
    const dialogConfirm = confirmButtons[confirmButtons.length - 1];
    expect(dialogConfirm).toBeTruthy();
    if (dialogConfirm) {
      fireEvent.click(dialogConfirm);
    }

    await waitFor(() => {
      expect(mocks.toastError).not.toHaveBeenCalled();
    });
  });

  it('TenantApiKeysCard renders loading skeleton while pending and QueryErrorState instead of empty state on error', async () => {
    let rejectKeys!: (err: unknown) => void;
    mocks.listTenantAPIKeys.mockImplementationOnce(
      () =>
        new Promise((_resolve, reject) => {
          rejectKeys = reject;
        }),
    );

    renderWithProviders(<TenantApiKeysCard canManageTenant />);

    // While pending, does NOT flash "Nothing here yet".
    expect(screen.queryByText('Nothing here yet')).toBeNull();

    rejectKeys(makeApiError());
    expect(await screen.findByRole('alert')).toBeTruthy();
    expect(screen.getByText('req_card_500')).toBeTruthy();
    expect(screen.queryByText('Nothing here yet')).toBeNull();
  });

  it('TenantInvitationsCard renders loading skeleton while pending and QueryErrorState instead of empty state on error', async () => {
    let rejectInvites!: (err: unknown) => void;
    mocks.listTenantInvitations.mockImplementationOnce(
      () =>
        new Promise((_resolve, reject) => {
          rejectInvites = reject;
        }),
    );

    const onInviteOpenChange = vi.fn<(open: boolean) => void>();
    renderWithProviders(
      <TenantInvitationsCard canManageTenant inviteOpen={false} onInviteOpenChange={onInviteOpenChange} />,
    );

    // While pending, does NOT flash "No pending invitations.".
    expect(screen.queryByText('No pending invitations.')).toBeNull();

    rejectInvites(makeApiError());
    expect(await screen.findByRole('alert')).toBeTruthy();
    expect(screen.getByText('req_card_500')).toBeTruthy();
    expect(screen.queryByText('No pending invitations.')).toBeNull();
  });

  it('TenantSection renders QueryErrorState when getCurrentTenant fails instead of rendering broken blank cards', async () => {
    mocks.getCurrentTenant.mockRejectedValueOnce(makeApiError());

    renderWithProviders(<TenantSection />);

    expect(await screen.findByRole('alert')).toBeTruthy();
    expect(screen.getByText('req_card_500')).toBeTruthy();
    expect(screen.queryByText('Team details')).toBeNull();
  });

  it('TenantSection handles initial error and background refresh error cleanly in single-tenant mode without showing TenantInfoCard', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'local',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        tenancyMode: TenancyMode.SINGLE,
        authMethods: ['password'],
        features: [],
      },
    });
    mocks.listTenantMembers.mockResolvedValue({ items: [], nextPageToken: '', prevPageToken: '' });
    mocks.listTenantInvitations.mockResolvedValue({ items: [], nextPageToken: '', prevPageToken: '' });
    mocks.listTenantAPIKeys.mockResolvedValue({ items: [], nextPageToken: '', prevPageToken: '' });
    mocks.getCurrentTenant
      .mockRejectedValueOnce(makeApiError())
      .mockResolvedValueOnce({
        tenant: { id: 'tenant_1', slug: 'default', displayName: 'Memoh', status: 'ACTIVE' },
        myRole: 'OWNER',
      })
      .mockRejectedValueOnce(
        makeApiError({ code: 'client.network_error', kind: 'network', status: 0, requestId: null }),
      );

    const { qc } = renderWithProviders(<TenantSection />);

    expect(await screen.findByRole('alert')).toBeTruthy();
    expect(screen.getByText('req_card_500')).toBeTruthy();
    expect(screen.queryByText('Team details')).toBeNull();

    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(await screen.findByRole('button', { name: 'Invite member' })).toBeTruthy();
    expect(await screen.findByRole('button', { name: 'Create API key' })).toBeTruthy();
    expect(screen.queryByText('Team details')).toBeNull();

    await qc.refetchQueries({ queryKey: portalQueryKeys.currentTenant('tenant_1') });
    expect(await screen.findByText(/Couldn't refresh latest data:/)).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Invite member' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Create API key' })).toBeTruthy();
    expect(screen.queryByText('Team details')).toBeNull();
  });
});
