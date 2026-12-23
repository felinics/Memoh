import { create } from '@bufbuild/protobuf';
import { TimestampSchema } from '@bufbuild/protobuf/wkt';
import { TenancyMode } from '@memoh/api-sdk';
import { UiLabelsProvider } from '@memoh/ui';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { setActiveLocale } from '#shared/i18n';
import { setActiveTenantId } from '#shared/session/tenantStore';
import { TenantApiKeysCard } from './TenantApiKeysCard';
import { TenantInvitationsCard } from './TenantInvitationsCard';
import { TenantMembersCard } from './TenantMembersCard';
import { TenantSection } from './TenantSection';

const ACTIVE_TENANT_ID = 'tnt_01a2694a0b817b47abe81b5f38a6aae2';

const mocks = vi.hoisted(() => ({
  getMe: vi.fn<() => Promise<unknown>>(),
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  getCurrentTenant: vi.fn<() => Promise<unknown>>(),
  listMyTenants: vi.fn<() => Promise<unknown>>(),
  listTenantMembers: vi.fn<(req: { pageToken: string; pageSize: number }) => Promise<unknown>>(),
  updateTenantMemberRole: vi.fn<(req: unknown) => Promise<unknown>>(),
  removeTenantMember: vi.fn<(req: unknown) => Promise<unknown>>(),
  transferTenantOwnership: vi.fn<(req: unknown) => Promise<unknown>>(),
  listTenantInvitations: vi.fn<(req: unknown) => Promise<unknown>>(),
  createTenantInvitation: vi.fn<(req: unknown) => Promise<unknown>>(),
  resendTenantInvitation: vi.fn<(req: unknown) => Promise<unknown>>(),
  revokeTenantInvitation: vi.fn<(req: unknown) => Promise<unknown>>(),
  listTenantAPIKeys: vi.fn<(req: unknown) => Promise<unknown>>(),
  useSwitchTenant: vi.fn<() => (id: string) => void>(),
}));

vi.mock('#shared/api/clients', () => ({
  accountClient: { getMe: mocks.getMe },
  siteClient: { getSiteMeta: mocks.getSiteMeta },
  tenantClient: {
    getCurrentTenant: mocks.getCurrentTenant,
    listMyTenants: mocks.listMyTenants,
    listTenantMembers: mocks.listTenantMembers,
    updateTenantMemberRole: mocks.updateTenantMemberRole,
    removeTenantMember: mocks.removeTenantMember,
    transferTenantOwnership: mocks.transferTenantOwnership,
    listTenantInvitations: mocks.listTenantInvitations,
    createTenantInvitation: mocks.createTenantInvitation,
    resendTenantInvitation: mocks.resendTenantInvitation,
    revokeTenantInvitation: mocks.revokeTenantInvitation,
  },
  credentialClient: {
    listTenantAPIKeys: mocks.listTenantAPIKeys,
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

describe('Tenant loading states', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
    setActiveTenantId(ACTIVE_TENANT_ID);
    vi.clearAllMocks();
    mocks.getMe.mockResolvedValue({ user: { id: 'usr_owner', email: 'owner@example.com' } });
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: {
        tenancyMode: TenancyMode.MULTI,
        authMethods: ['password'],
        features: ['iam.multi_tenant'],
      },
    });
    mocks.listMyTenants.mockResolvedValue({
      items: [
        {
          tenant: { id: ACTIVE_TENANT_ID, slug: 'acme', displayName: 'Acme Corp', status: 'ACTIVE' },
          member: { tenantId: ACTIVE_TENANT_ID, userId: 'usr_owner', role: 'OWNER' },
        },
      ],
    });
    mocks.listTenantMembers.mockResolvedValue({ items: [], nextPageToken: '', prevPageToken: '' });
    mocks.listTenantInvitations.mockResolvedValue({ items: [], nextPageToken: '', prevPageToken: '' });
    mocks.listTenantAPIKeys.mockResolvedValue({ items: [], nextPageToken: '', prevPageToken: '' });
  });

  afterEach(() => {
    cleanup();
    setActiveTenantId(null);
  });

  it('never flashes Leave tenant or unhydrated inputs for OWNER while currentTenantQuery is pending', async () => {
    let resolveTenant!: (val: unknown) => void;
    mocks.getCurrentTenant.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveTenant = resolve;
        }),
    );

    const { container } = wrap(<TenantSection />);

    // Wait for siteMeta to mount TenantLifecycleCard; Leave tenant must never appear while currentTenant is pending.
    await waitFor(() => {
      expect(screen.getByText('Team management')).toBeTruthy();
    });
    expect(screen.queryByRole('button', { name: 'Leave team' })).toBeNull();
    expect(screen.queryByLabelText('Team name')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Edit team name' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Edit slug' })).toBeNull();
    expect(screen.queryByText('Team ID')).toBeNull();

    resolveTenant({
      tenant: { id: ACTIVE_TENANT_ID, displayName: 'Acme Corp', slug: 'acme', status: 'ACTIVE' },
      myRole: 'OWNER',
    });

    expect(await screen.findByRole('button', { name: 'Schedule team deletion' })).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Leave team' })).toBeNull();
    expect(screen.getByText('Acme Corp')).toBeTruthy();
    expect(screen.getByText('@acme')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Edit team name' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Edit slug' })).toBeTruthy();
    expect(screen.queryByLabelText('Team name')).toBeNull();

    // Bottom Team ID row renders below TenantLifecycleCard with unmasked label and masked InlineCopyText value.
    const teamIdLabel = screen.getByText('Team ID');
    const teamIdValue = screen.getByText(ACTIVE_TENANT_ID);
    const lifecycleAnchor = container.querySelector('[data-deeplink-anchor="team.lifecycle"]');
    expect(teamIdLabel.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(teamIdValue.closest('[data-sentry-unmask]')).toBeNull();
    expect(teamIdValue.closest('[data-slot="inline-copy-text"]')).toBeTruthy();
    expect(lifecycleAnchor).toBeTruthy();
    expect(
      (lifecycleAnchor?.compareDocumentPosition(teamIdLabel) ?? 0) & Node.DOCUMENT_POSITION_FOLLOWING,
    ).toBeTruthy();
  });

  it('renders compact TenantInfoCard and bottom Team ID row while omitting slug in single-tenant deployments', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: {
        tenancyMode: TenancyMode.SINGLE,
        authMethods: ['password'],
        features: [],
      },
    });
    mocks.getCurrentTenant.mockResolvedValue({
      tenant: { id: ACTIVE_TENANT_ID, displayName: 'Acme Corp', slug: 'acme', status: 'ACTIVE' },
      myRole: 'OWNER',
    });

    const { container } = wrap(<TenantSection />);

    expect(await screen.findByText('Members')).toBeTruthy();
    expect(await screen.findByText('Acme Corp')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Edit team name' })).toBeTruthy();
    expect(screen.queryByText('@acme')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Edit slug' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Create team' })).toBeNull();
    expect(screen.getByText('Team ID')).toBeTruthy();
    expect(screen.getByText(ACTIVE_TENANT_ID)).toBeTruthy();
    expect(container.querySelector('[data-deeplink-anchor="team.general"]')).toBeTruthy();
  });

  it('disables member role Select and sibling actions while updating member role and keeps previous page on pagination', async () => {
    const user = userEvent.setup();
    mocks.listTenantMembers.mockResolvedValue({
      items: [
        {
          userId: 'usr_owner',
          email: 'owner@example.com',
          displayName: 'Owner',
          role: 'OWNER',
          avatarUrl: '/avatars/u/owner.png',
        },
        { userId: 'usr_bob', email: 'bob@example.com', displayName: 'Bob', role: 'MEMBER' },
      ],
      nextPageToken: 'tok_page2',
      prevPageToken: '',
    });

    let resolveRole!: (val: unknown) => void;
    mocks.updateTenantMemberRole.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveRole = resolve;
        }),
    );

    const membersView = wrap(
      <TenantMembersCard myUserId="usr_owner" myRole="OWNER" canManageTenant onOpenInvite={() => undefined} />,
    );

    const roleSelect = await screen.findByRole<HTMLButtonElement>('combobox', { name: 'Role' });
    const transferBtn = screen.getByRole<HTMLButtonElement>('button', { name: 'Transfer ownership' });
    const removeBtn = screen.getByRole<HTMLButtonElement>('button', { name: 'Remove' });

    expect(screen.getByText('Members (2)')).toBeTruthy();
    expect(screen.getByText('You')).toBeTruthy();
    expect(membersView.container.querySelector('img[src="/avatars/u/owner.png"]')).toBeTruthy();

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
    mocks.listTenantMembers.mockImplementationOnce(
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

  it.each([
    { remaining: 0, expectedPage: '', visibleMember: 'Alice' },
    { remaining: 1, expectedPage: 'page2', visibleMember: 'Carol' },
  ])(
    'returns to the first page only when removal empties the last page ($remaining left)',
    async ({ remaining, expectedPage, visibleMember }) => {
      const user = userEvent.setup();
      const owner = { userId: 'usr_owner', displayName: 'Alice', role: 'OWNER' };
      const bob = { userId: 'usr_bob', displayName: 'Bob', role: 'MEMBER' };
      const carol = { userId: 'usr_carol', displayName: 'Carol', role: 'MEMBER' };
      let lastPage = remaining ? [bob, carol] : [bob];
      mocks.listTenantMembers.mockImplementation(async ({ pageToken }) => {
        return pageToken
          ? { items: lastPage, nextPageToken: '', prevPageToken: lastPage.length ? 'page1' : '' }
          : { items: [owner], nextPageToken: lastPage.length ? 'page2' : '', prevPageToken: '' };
      });
      mocks.removeTenantMember.mockImplementationOnce(async () => {
        lastPage = lastPage.filter((member) => member.userId !== bob.userId);
        return {};
      });

      wrap(<TenantMembersCard myUserId="usr_owner" myRole="OWNER" canManageTenant onOpenInvite={() => undefined} />);
      await user.click(await screen.findByRole('button', { name: 'Next' }));
      expect(await screen.findByText('Bob')).toBeTruthy();
      await user.click(screen.getAllByRole('button', { name: 'Remove' })[0]);
      const dialog = await screen.findByRole('alertdialog');
      await user.click(within(dialog).getByRole('button', { name: 'Remove' }));

      expect(mocks.removeTenantMember).toHaveBeenCalledWith({ userId: bob.userId });
      await waitFor(() => expect(screen.queryByText('Bob')).toBeNull());
      expect(await screen.findByText(visibleMember)).toBeTruthy();
      expect(mocks.listTenantMembers).toHaveBeenLastCalledWith({ pageSize: 25, pageToken: expectedPage });
    },
  );

  it('renders invitation skeletons on initial load (no empty flash) and tracks per-row Resend/Revoke', async () => {
    const user = userEvent.setup();
    let resolveInvites!: (val: unknown) => void;
    mocks.listTenantInvitations.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveInvites = resolve;
        }),
    );

    wrap(<TenantInvitationsCard canManageTenant inviteOpen={false} onInviteOpenChange={() => undefined} />);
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
    mocks.resendTenantInvitation.mockImplementationOnce(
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

  it('locks invite dialog close and inputs while createTenantInvitation is pending', async () => {
    const user = userEvent.setup();
    const onInviteOpenChange = vi.fn<(open: boolean) => void>();
    let resolveCreate!: (val: unknown) => void;
    mocks.createTenantInvitation.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveCreate = resolve;
        }),
    );

    wrap(<TenantInvitationsCard canManageTenant inviteOpen onInviteOpenChange={onInviteOpenChange} />);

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

  it('renders zero-tenant empty state in TenantSection and zero infinite skeletons in tenant sub-cards when activeTenantId is null', async () => {
    setActiveTenantId(null);
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: { tenancyMode: TenancyMode.MULTI, authMethods: ['password'], features: [] },
    });

    const sectionView = wrap(<TenantSection />);
    expect(await screen.findByText('No active team')).toBeTruthy();
    expect(await screen.findByRole('button', { name: 'Create team' })).toBeTruthy();
    expect(sectionView.container.querySelectorAll('.ui-skeleton').length).toBe(0);
    expect(screen.queryByText('Members')).toBeNull();
    expect(screen.queryByText('Pending invitations')).toBeNull();
    expect(screen.queryByText('Team API keys')).toBeNull();
    cleanup();

    const cardsView = wrap(
      <>
        <TenantMembersCard myUserId="usr_1" myRole="" canManageTenant={false} onOpenInvite={() => undefined} />
        <TenantInvitationsCard canManageTenant={false} inviteOpen={false} onInviteOpenChange={() => undefined} />
        <TenantApiKeysCard canManageTenant={false} />
      </>,
    );
    expect(cardsView.container.querySelectorAll('.ui-skeleton').length).toBe(0);
    expect(mocks.listTenantMembers).not.toHaveBeenCalled();
    expect(mocks.listTenantInvitations).not.toHaveBeenCalled();
    expect(mocks.listTenantAPIKeys).not.toHaveBeenCalled();
    cleanup();

    mocks.getSiteMeta.mockResolvedValue({
      capabilities: { tenancyMode: TenancyMode.SINGLE, authMethods: ['password'], features: [] },
    });
    const singleEmptyView = wrap(<TenantSection />);
    expect(await screen.findByText('No active team')).toBeTruthy();
    await waitFor(() => {
      expect(mocks.getSiteMeta).toHaveBeenCalled();
    });
    expect(screen.queryByRole('button', { name: 'Create team' })).toBeNull();
    expect(singleEmptyView.container.querySelectorAll('.ui-skeleton').length).toBe(0);
  });

  it('renders Restore tenant card from ListMyTenants without calling GetCurrentTenant for PENDING_DELETION owner', async () => {
    mocks.listMyTenants.mockResolvedValue({
      items: [
        {
          tenant: { id: ACTIVE_TENANT_ID, slug: 'acme', displayName: 'Acme Corp', status: 'PENDING_DELETION' },
          member: { tenantId: ACTIVE_TENANT_ID, userId: 'usr_owner', role: 'OWNER' },
        },
      ],
    });

    wrap(<TenantSection />);

    expect(await screen.findByRole('button', { name: 'Restore team' })).toBeTruthy();
    expect(screen.queryByText('Members')).toBeNull();
    expect(screen.queryByText('Pending invitations')).toBeNull();
    expect(screen.queryByText('Team API keys')).toBeNull();
    const teamIdLabel = screen.getByText('Team ID');
    const teamIdValue = screen.getByText(ACTIVE_TENANT_ID);
    expect(teamIdLabel.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(teamIdValue.closest('[data-sentry-unmask]')).toBeNull();
    expect(teamIdValue.closest('[data-slot="inline-copy-text"]')).toBeTruthy();
  });

  it('renders compact team identity and Team ID while hiding slug and lifecycle management in single-tenant mode', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: {
        tenancyMode: TenancyMode.SINGLE,
        authMethods: ['password'],
        features: [],
      },
    });
    mocks.listMyTenants.mockResolvedValue({
      items: [
        {
          tenant: { id: ACTIVE_TENANT_ID, slug: 'default', displayName: 'Memoh', status: 'ACTIVE' },
          member: { tenantId: ACTIVE_TENANT_ID, userId: 'usr_owner', role: 'OWNER' },
        },
      ],
    });
    mocks.getCurrentTenant.mockResolvedValue({
      tenant: { id: ACTIVE_TENANT_ID, slug: 'default', displayName: 'Memoh', status: 'ACTIVE' },
      myRole: 'OWNER',
    });
    mocks.listTenantMembers.mockResolvedValue({
      items: [
        { userId: 'usr_owner', email: 'owner@example.com', displayName: 'Owner', role: 'OWNER' },
        { userId: 'usr_bob', email: 'bob@example.com', displayName: 'Bob', role: 'MEMBER' },
      ],
      nextPageToken: '',
      prevPageToken: '',
    });
    mocks.listTenantInvitations.mockResolvedValue({
      items: [
        {
          id: 'inv_1',
          email: 'invitee@example.com',
          role: 'MEMBER',
          status: 'PENDING',
          expiresAt: create(TimestampSchema, { seconds: 4_102_444_800n, nanos: 0 }),
        },
      ],
      nextPageToken: '',
      prevPageToken: '',
    });

    const ownerView = wrap(<TenantSection />);

    expect(await screen.findByText('Members (2)')).toBeTruthy();
    expect(await screen.findByText('Pending invitations')).toBeTruthy();
    expect(await screen.findByText('Team API keys')).toBeTruthy();
    expect(await screen.findByRole('button', { name: 'Invite member' })).toBeTruthy();
    expect(await screen.findByRole('button', { name: 'Transfer ownership' })).toBeTruthy();
    expect(await screen.findByRole('button', { name: 'Remove' })).toBeTruthy();
    expect(await screen.findByRole('button', { name: 'Resend' })).toBeTruthy();
    expect(await screen.findByRole('button', { name: 'Revoke' })).toBeTruthy();
    expect(await screen.findByRole('button', { name: 'Create API key' })).toBeTruthy();

    expect(screen.getByText('Memoh')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Edit team name' })).toBeTruthy();
    expect(screen.getByText('Team ID')).toBeTruthy();
    expect(screen.getByText(ACTIVE_TENANT_ID)).toBeTruthy();
    expect(screen.queryByLabelText('Slug')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Edit slug' })).toBeNull();
    expect(screen.queryByText('@default')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Create team' })).toBeNull();
    expect(screen.queryByText('Team management')).toBeNull();
    expect(ownerView.container.querySelector('[data-deeplink-anchor="team.general"]')).toBeTruthy();
    expect(ownerView.container.querySelector('[data-deeplink-anchor="team.members"]')).toBeTruthy();
    cleanup();

    mocks.getMe.mockResolvedValue({ user: { id: 'usr_admin', email: 'admin@example.com' } });
    mocks.listMyTenants.mockResolvedValue({
      items: [
        {
          tenant: { id: ACTIVE_TENANT_ID, slug: 'default', displayName: 'Memoh', status: 'ACTIVE' },
          member: { tenantId: ACTIVE_TENANT_ID, userId: 'usr_admin', role: 'ADMIN' },
        },
      ],
    });
    mocks.getCurrentTenant.mockResolvedValue({
      tenant: { id: ACTIVE_TENANT_ID, slug: 'default', displayName: 'Memoh', status: 'ACTIVE' },
      myRole: 'ADMIN',
    });
    mocks.listTenantMembers.mockResolvedValue({
      items: [
        { userId: 'usr_owner', email: 'owner@example.com', displayName: 'Owner', role: 'OWNER' },
        { userId: 'usr_admin', email: 'admin@example.com', displayName: 'Admin', role: 'ADMIN' },
        { userId: 'usr_bob', email: 'bob@example.com', displayName: 'Bob', role: 'MEMBER' },
      ],
      nextPageToken: '',
      prevPageToken: '',
    });

    const adminView = wrap(<TenantSection />);

    expect(await screen.findByText('Members (3)')).toBeTruthy();
    expect(await screen.findByRole('button', { name: 'Invite member' })).toBeTruthy();
    expect(await screen.findByRole('button', { name: 'Remove' })).toBeTruthy();
    expect(await screen.findByRole('button', { name: 'Resend' })).toBeTruthy();
    expect(await screen.findByRole('button', { name: 'Revoke' })).toBeTruthy();
    expect(await screen.findByRole('button', { name: 'Create API key' })).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Transfer ownership' })).toBeNull();
    expect(screen.getByText('Memoh')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Edit team name' })).toBeTruthy();
    expect(screen.queryByText('@default')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Edit slug' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Create team' })).toBeNull();
    expect(screen.queryByText('Team management')).toBeNull();
    expect(adminView.container.querySelector('[data-deeplink-anchor="team.general"]')).toBeTruthy();
    expect(adminView.container.querySelector('[data-deeplink-anchor="team.members"]')).toBeTruthy();
  });
});
