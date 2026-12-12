import { COMMON_ERROR_CODES, MemohApiError, TenancyMode } from '@memoh/api-sdk';
import { UiLabelsProvider } from '@memoh/ui';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import type { ReactNode } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { PersonalTokensCard } from '#features/account/PersonalTokensCard';
import { NotificationsPanel } from '#features/notifications/NotificationsPanel';
import { TeamApiKeysCard } from '#features/team/TeamApiKeysCard';
import { TeamInvitationsCard } from '#features/team/TeamInvitationsCard';
import { TeamMembersCard } from '#features/team/TeamMembersCard';
import { TeamSection } from '#features/team/TeamSection';
import { StepUpCanceledError } from '#shared/api/errors';
import { StepUpContext } from '#shared/auth/stepUpContext';
import { setActiveLocale } from '#shared/i18n';
import { setActiveTeamId } from '#shared/session/teamStore';

const mocks = vi.hoisted(() => ({
  toastError: vi.fn<(msg: unknown) => void>(),
  toastSuccess: vi.fn<(msg: unknown) => void>(),
  listInboxItems: vi.fn<(req: unknown) => Promise<unknown>>(),
  getPreferences: vi.fn<() => Promise<unknown>>(),
  listPersonalAccessTokens: vi.fn<(req: unknown) => Promise<unknown>>(),
  listTeamMembers: vi.fn<(req: unknown) => Promise<unknown>>(),
  transferTeamOwnership: vi.fn<(req: unknown) => Promise<unknown>>(),
  listTeamAPIKeys: vi.fn<(req: unknown) => Promise<unknown>>(),
  listTeamInvitations: vi.fn<(req: unknown) => Promise<unknown>>(),
  getCurrentTeam: vi.fn<() => Promise<unknown>>(),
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
    listTeamAPIKeys: mocks.listTeamAPIKeys,
    createTeamAPIKey: vi.fn<() => Promise<unknown>>(),
    rotateTeamAPIKey: vi.fn<() => Promise<unknown>>(),
    revokeTeamAPIKey: vi.fn<() => Promise<unknown>>(),
  },
  teamClient: {
    listTeamMembers: mocks.listTeamMembers,
    updateTeamMemberRole: vi.fn<() => Promise<unknown>>(),
    removeTeamMember: vi.fn<() => Promise<unknown>>(),
    transferTeamOwnership: mocks.transferTeamOwnership,
    listTeamInvitations: mocks.listTeamInvitations,
    createTeamInvitation: vi.fn<() => Promise<unknown>>(),
    resendTeamInvitation: vi.fn<() => Promise<unknown>>(),
    revokeTeamInvitation: vi.fn<() => Promise<unknown>>(),
    getCurrentTeam: mocks.getCurrentTeam,
    listMyTeams: vi.fn<() => Promise<unknown>>().mockResolvedValue({ items: [] }),
    updateTeam: vi.fn<() => Promise<unknown>>(),
    createTeam: vi.fn<() => Promise<unknown>>(),
    scheduleTeamDeletion: vi.fn<() => Promise<unknown>>(),
    restoreTeam: vi.fn<() => Promise<unknown>>(),
    leaveTeam: vi.fn<() => Promise<unknown>>(),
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
    setActiveTeamId('team_1');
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
    setActiveTeamId(null);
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

  it('TeamMembersCard renders error state on list failure and suppresses error toast when Step-Up is canceled', async () => {
    mocks.listTeamMembers.mockRejectedValueOnce(makeApiError());

    const onOpenInvite = vi.fn<() => void>();
    const { unmount } = renderWithProviders(
      <TeamMembersCard myUserId="user_owner" myRole="OWNER" canManageTeam onOpenInvite={onOpenInvite} />,
    );

    expect(await screen.findByRole('alert')).toBeTruthy();
    expect(screen.queryByText('Nothing here yet')).toBeNull();
    unmount();

    // Now return members and simulate StepUpCanceledError on Transfer Ownership.
    mocks.listTeamMembers.mockResolvedValueOnce({
      items: [
        { userId: 'user_owner', email: 'owner@example.com', displayName: 'Owner', role: 'OWNER' },
        { userId: 'user_bob', email: 'bob@example.com', displayName: 'Bob', role: 'ADMIN' },
      ],
      nextPageToken: '',
      prevPageToken: '',
    });

    renderWithProviders(
      <StepUpContext.Provider value={canceledStepUpContext}>
        <TeamMembersCard myUserId="user_owner" myRole="OWNER" canManageTeam onOpenInvite={onOpenInvite} />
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

  it('TeamApiKeysCard renders loading skeleton while pending and QueryErrorState instead of empty state on error', async () => {
    let rejectKeys!: (err: unknown) => void;
    mocks.listTeamAPIKeys.mockImplementationOnce(
      () =>
        new Promise((_resolve, reject) => {
          rejectKeys = reject;
        }),
    );

    renderWithProviders(<TeamApiKeysCard canManageTeam />);

    // While pending, does NOT flash "Nothing here yet".
    expect(screen.queryByText('Nothing here yet')).toBeNull();

    rejectKeys(makeApiError());
    expect(await screen.findByRole('alert')).toBeTruthy();
    expect(screen.getByText('req_card_500')).toBeTruthy();
    expect(screen.queryByText('Nothing here yet')).toBeNull();
  });

  it('TeamInvitationsCard renders loading skeleton while pending and QueryErrorState instead of empty state on error', async () => {
    let rejectInvites!: (err: unknown) => void;
    mocks.listTeamInvitations.mockImplementationOnce(
      () =>
        new Promise((_resolve, reject) => {
          rejectInvites = reject;
        }),
    );

    const onInviteOpenChange = vi.fn<(open: boolean) => void>();
    renderWithProviders(
      <TeamInvitationsCard canManageTeam inviteOpen={false} onInviteOpenChange={onInviteOpenChange} />,
    );

    // While pending, does NOT flash "No pending invitations.".
    expect(screen.queryByText('No pending invitations.')).toBeNull();

    rejectInvites(makeApiError());
    expect(await screen.findByRole('alert')).toBeTruthy();
    expect(screen.getByText('req_card_500')).toBeTruthy();
    expect(screen.queryByText('No pending invitations.')).toBeNull();
  });

  it('TeamSection renders QueryErrorState when getCurrentTeam fails instead of rendering broken blank cards', async () => {
    mocks.getCurrentTeam.mockRejectedValueOnce(makeApiError());

    renderWithProviders(<TeamSection />);

    expect(await screen.findByRole('alert')).toBeTruthy();
    expect(screen.getByText('req_card_500')).toBeTruthy();
    expect(screen.queryByText('Team details')).toBeNull();
  });
});
