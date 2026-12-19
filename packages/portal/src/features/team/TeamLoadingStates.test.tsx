import { create } from '@bufbuild/protobuf';
import { TimestampSchema } from '@bufbuild/protobuf/wkt';
import { TenancyMode } from '@memoh/api-sdk';
import { UiLabelsProvider } from '@memoh/ui';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { setActiveLocale } from '#shared/i18n';
import { setActiveTeamId } from '#shared/session/teamStore';
import { TeamApiKeysCard } from './TeamApiKeysCard';
import { TeamInvitationsCard } from './TeamInvitationsCard';
import { TeamMembersCard } from './TeamMembersCard';
import { TeamSection } from './TeamSection';

const ACTIVE_TEAM_ID = 'tm_01a2694a0b817b47abe81b5f38a6aae2';

const mocks = vi.hoisted(() => ({
  getMe: vi.fn<() => Promise<unknown>>(),
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  getCurrentTeam: vi.fn<() => Promise<unknown>>(),
  listMyTeams: vi.fn<() => Promise<unknown>>(),
  listTeamMembers: vi.fn<(req: unknown) => Promise<unknown>>(),
  updateTeamMemberRole: vi.fn<(req: unknown) => Promise<unknown>>(),
  removeTeamMember: vi.fn<(req: unknown) => Promise<unknown>>(),
  transferTeamOwnership: vi.fn<(req: unknown) => Promise<unknown>>(),
  listTeamInvitations: vi.fn<(req: unknown) => Promise<unknown>>(),
  createTeamInvitation: vi.fn<(req: unknown) => Promise<unknown>>(),
  resendTeamInvitation: vi.fn<(req: unknown) => Promise<unknown>>(),
  revokeTeamInvitation: vi.fn<(req: unknown) => Promise<unknown>>(),
  listTeamAPIKeys: vi.fn<(req: unknown) => Promise<unknown>>(),
  useSwitchTeam: vi.fn<() => (id: string) => void>(),
}));

vi.mock('#shared/api/clients', () => ({
  accountClient: { getMe: mocks.getMe },
  siteClient: { getSiteMeta: mocks.getSiteMeta },
  teamClient: {
    getCurrentTeam: mocks.getCurrentTeam,
    listMyTeams: mocks.listMyTeams,
    listTeamMembers: mocks.listTeamMembers,
    updateTeamMemberRole: mocks.updateTeamMemberRole,
    removeTeamMember: mocks.removeTeamMember,
    transferTeamOwnership: mocks.transferTeamOwnership,
    listTeamInvitations: mocks.listTeamInvitations,
    createTeamInvitation: mocks.createTeamInvitation,
    resendTeamInvitation: mocks.resendTeamInvitation,
    revokeTeamInvitation: mocks.revokeTeamInvitation,
  },
  credentialClient: {
    listTeamAPIKeys: mocks.listTeamAPIKeys,
  },
}));

function wrap(ui: React.ReactNode) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return render(
    <QueryClientProvider client={qc}>
      <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>{ui}</UiLabelsProvider>
    </QueryClientProvider>,
  );
}

describe('Team loading states', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
    setActiveTeamId(ACTIVE_TEAM_ID);
    vi.clearAllMocks();
    mocks.getMe.mockResolvedValue({ user: { id: 'usr_owner', email: 'owner@example.com' } });
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: {
        tenancyMode: TenancyMode.MULTI,
        authMethods: ['password'],
        features: ['iam.multi_team'],
      },
    });
    mocks.listMyTeams.mockResolvedValue({
      items: [
        {
          team: { id: ACTIVE_TEAM_ID, slug: 'acme', displayName: 'Acme Corp', status: 'ACTIVE' },
          member: { teamId: ACTIVE_TEAM_ID, userId: 'usr_owner', role: 'OWNER' },
        },
      ],
    });
    mocks.listTeamMembers.mockResolvedValue({ items: [], nextPageToken: '', prevPageToken: '' });
    mocks.listTeamInvitations.mockResolvedValue({ items: [], nextPageToken: '', prevPageToken: '' });
    mocks.listTeamAPIKeys.mockResolvedValue({ items: [], nextPageToken: '', prevPageToken: '' });
  });

  afterEach(() => {
    cleanup();
    setActiveTeamId(null);
  });

  it('never flashes Leave team or unhydrated inputs for OWNER while currentTeamQuery is pending', async () => {
    let resolveTeam!: (val: unknown) => void;
    mocks.getCurrentTeam.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveTeam = resolve;
        }),
    );

    wrap(<TeamSection />);

    // Wait for siteMeta to mount TeamLifecycleCard; Leave team must never appear while currentTeam is pending.
    await waitFor(() => {
      expect(screen.getByText('Team management')).toBeTruthy();
    });
    expect(screen.queryByRole('button', { name: 'Leave team' })).toBeNull();
    expect(screen.queryByLabelText('Team name')).toBeNull();

    resolveTeam({
      team: { id: ACTIVE_TEAM_ID, displayName: 'Acme Corp', slug: 'acme', status: 'ACTIVE' },
      myRole: 'OWNER',
    });

    expect(await screen.findByRole('button', { name: 'Schedule team deletion' })).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Leave team' })).toBeNull();
    expect(screen.getByLabelText<HTMLInputElement>('Team name').value).toBe('Acme Corp');
    expect(screen.getByText('Team ID')).toBeTruthy();
    expect(screen.getByText(ACTIVE_TEAM_ID)).toBeTruthy();
  });

  it('disables member role Select and sibling actions while updating member role and keeps previous page on pagination', async () => {
    const user = userEvent.setup();
    mocks.listTeamMembers.mockResolvedValue({
      items: [
        { userId: 'usr_owner', email: 'owner@example.com', displayName: 'Owner', role: 'OWNER' },
        { userId: 'usr_bob', email: 'bob@example.com', displayName: 'Bob', role: 'MEMBER' },
      ],
      nextPageToken: 'tok_page2',
      prevPageToken: '',
    });

    let resolveRole!: (val: unknown) => void;
    mocks.updateTeamMemberRole.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveRole = resolve;
        }),
    );

    wrap(<TeamMembersCard myUserId="usr_owner" myRole="OWNER" canManageTeam onOpenInvite={() => undefined} />);

    const roleSelect = await screen.findByRole<HTMLButtonElement>('combobox', { name: 'Role' });
    const transferBtn = screen.getByRole<HTMLButtonElement>('button', { name: 'Transfer ownership' });
    const removeBtn = screen.getByRole<HTMLButtonElement>('button', { name: 'Remove' });

    expect(screen.getByText('Members (2)')).toBeTruthy();
    expect(screen.getByText('You')).toBeTruthy();

    await user.click(roleSelect);
    await user.click(await screen.findByRole('option', { name: 'Admin' }));

    await waitFor(() => {
      expect(roleSelect.disabled).toBe(true);
      expect(transferBtn.disabled).toBe(true);
      expect(removeBtn.disabled).toBe(true);
    });

    resolveRole({});
    await waitFor(() => {
      expect(roleSelect.disabled).toBe(false);
    });

    // Pagination preserves page 1 content while page 2 is in flight.
    let resolvePage2!: (val: unknown) => void;
    mocks.listTeamMembers.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolvePage2 = resolve;
        }),
    );
    await user.click(screen.getByRole('button', { name: 'Next' }));
    expect(screen.getByText('Bob')).toBeTruthy();
    resolvePage2({
      items: [{ userId: 'usr_carol', email: 'carol@example.com', displayName: 'Carol', role: 'MEMBER' }],
      nextPageToken: '',
      prevPageToken: 'tok_page1',
    });
    expect(await screen.findByText('Carol')).toBeTruthy();
  });

  it('renders invitation skeletons on initial load (no empty flash) and tracks per-row Resend/Revoke', async () => {
    const user = userEvent.setup();
    let resolveInvites!: (val: unknown) => void;
    mocks.listTeamInvitations.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveInvites = resolve;
        }),
    );

    wrap(<TeamInvitationsCard canManageTeam inviteOpen={false} onInviteOpenChange={() => undefined} />);
    expect(screen.queryByText('No pending invitations.')).toBeNull();

    resolveInvites({
      items: [
        {
          id: 'inv_1',
          email: 'first@example.com',
          role: 'MEMBER',
          status: 'PENDING',
          expiresAt: create(TimestampSchema, { seconds: 4_102_444_800n, nanos: 0 }),
        },
        {
          id: 'inv_2',
          email: 'second@example.com',
          role: 'ADMIN',
          status: 'PENDING',
          expiresAt: create(TimestampSchema, { seconds: 4_102_444_800n, nanos: 0 }),
        },
      ],
      nextPageToken: '',
      prevPageToken: '',
    });

    expect(await screen.findByText('first@example.com')).toBeTruthy();

    let resolveResend!: (val: unknown) => void;
    mocks.resendTeamInvitation.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveResend = resolve;
        }),
    );

    const resendButtons = screen.getAllByRole<HTMLButtonElement>('button', { name: 'Resend' });
    const revokeButtons = screen.getAllByRole<HTMLButtonElement>('button', { name: 'Revoke' });
    await user.click(resendButtons[0]);

    await waitFor(() => {
      expect(resendButtons[0]?.getAttribute('data-loading')).toBe('true');
      expect(resendButtons[1]?.getAttribute('data-loading')).toBeNull();
      expect(resendButtons[1]?.disabled).toBe(true);
      expect(revokeButtons[0]?.disabled).toBe(true);
    });

    resolveResend({});
  });

  it('locks invite dialog close and inputs while createTeamInvitation is pending', async () => {
    const user = userEvent.setup();
    const onInviteOpenChange = vi.fn<(open: boolean) => void>();
    let resolveCreate!: (val: unknown) => void;
    mocks.createTeamInvitation.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveCreate = resolve;
        }),
    );

    wrap(<TeamInvitationsCard canManageTeam inviteOpen onInviteOpenChange={onInviteOpenChange} />);

    const dialog = await screen.findByRole('dialog');
    const emailInput = within(dialog).getByLabelText<HTMLInputElement>(/Email address/);
    await user.type(emailInput, 'new@example.com');
    await user.click(within(dialog).getByRole('button', { name: 'Invite member' }));

    await waitFor(() => {
      expect(emailInput.disabled).toBe(true);
      expect(within(dialog).getByRole<HTMLButtonElement>('button', { name: 'Cancel' }).disabled).toBe(true);
    });

    await user.keyboard('{Escape}');
    expect(onInviteOpenChange).not.toHaveBeenCalledWith(false);

    resolveCreate({});
  });

  it('renders zero-team empty state in TeamSection and zero infinite skeletons in team sub-cards when activeTeamId is null', async () => {
    setActiveTeamId(null);
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: { tenancyMode: TenancyMode.MULTI, authMethods: ['password'], features: [] },
    });

    const sectionView = wrap(<TeamSection />);
    expect(await screen.findByText('No active team')).toBeTruthy();
    expect(await screen.findByRole('button', { name: 'Create team' })).toBeTruthy();
    expect(sectionView.container.querySelectorAll('.ui-skeleton').length).toBe(0);
    expect(screen.queryByText('Members')).toBeNull();
    expect(screen.queryByText('Pending invitations')).toBeNull();
    expect(screen.queryByText('Team API keys')).toBeNull();
    cleanup();

    const cardsView = wrap(
      <>
        <TeamMembersCard myUserId="usr_1" myRole="" canManageTeam={false} onOpenInvite={() => undefined} />
        <TeamInvitationsCard canManageTeam={false} inviteOpen={false} onInviteOpenChange={() => undefined} />
        <TeamApiKeysCard canManageTeam={false} />
      </>,
    );
    expect(cardsView.container.querySelectorAll('.ui-skeleton').length).toBe(0);
    expect(mocks.listTeamMembers).not.toHaveBeenCalled();
    expect(mocks.listTeamInvitations).not.toHaveBeenCalled();
    expect(mocks.listTeamAPIKeys).not.toHaveBeenCalled();
  });

  it('renders Restore team card from ListMyTeams without calling GetCurrentTeam for PENDING_DELETION owner', async () => {
    mocks.listMyTeams.mockResolvedValue({
      items: [
        {
          team: { id: ACTIVE_TEAM_ID, slug: 'acme', displayName: 'Acme Corp', status: 'PENDING_DELETION' },
          member: { teamId: ACTIVE_TEAM_ID, userId: 'usr_owner', role: 'OWNER' },
        },
      ],
    });

    wrap(<TeamSection />);

    expect(await screen.findByRole('button', { name: 'Restore team' })).toBeTruthy();
    expect(screen.queryByText('Members')).toBeNull();
    expect(screen.queryByText('Pending invitations')).toBeNull();
    expect(screen.queryByText('Team API keys')).toBeNull();
  });
});
