import { create } from '@bufbuild/protobuf';
import { TenantMemberSchema, TenantMembershipSchema, TenantSchema, TenancyMode } from '@memoh/api-sdk';
import { UiLabelsProvider } from '@memoh/ui';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { setActiveLocale } from '#shared/i18n';
import { getActiveTenantId, setActiveTenantId } from '#shared/session/tenantStore';
import { HomePage } from './HomePage';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  listMyTenants: vi.fn<() => Promise<unknown>>(),
  createTenant: vi.fn<(req: unknown) => Promise<unknown>>(),
}));

vi.mock('#shared/api/clients', () => ({
  siteClient: { getSiteMeta: mocks.getSiteMeta },
  tenantClient: {
    listMyTenants: mocks.listMyTenants,
    createTenant: mocks.createTenant,
  },
}));

function renderHome() {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  qc.setQueryData(portalQueryKeys.me, { user: { id: 'usr_1' } });
  return {
    qc,
    ...render(
      <QueryClientProvider client={qc}>
        <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>
          <HomePage />
        </UiLabelsProvider>
      </QueryClientProvider>,
    ),
  };
}

describe('HomePage zero-tenant guidance', () => {
  beforeEach(() => {
    window.sessionStorage.clear();
    window.localStorage.clear();
    setActiveLocale('en-US');
    setActiveTenantId(null);
    vi.clearAllMocks();
  });

  afterEach(() => {
    setActiveTenantId(null);
    cleanup();
  });

  it('shows guided empty state with Create tenant dialog when multi-tenant user has zero tenants', async () => {
    const user = userEvent.setup();
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: { tenancyMode: TenancyMode.MULTI, authMethods: ['password'], features: [] },
    });
    mocks.listMyTenants.mockResolvedValue({ items: [] });
    const createdMembership = create(TenantMembershipSchema, {
      tenant: create(TenantSchema, { id: 'tnt_first', slug: 'acme-abc123', displayName: 'Acme', status: 'ACTIVE' }),
      member: create(TenantMemberSchema, { tenantId: 'tnt_first', role: 'OWNER' }),
    });
    mocks.createTenant.mockResolvedValue({ membership: createdMembership });

    renderHome();

    expect(await screen.findByText('No team yet')).toBeTruthy();
    await user.click(screen.getByRole('button', { name: 'Create team' }));

    const dialog = await screen.findByRole('dialog');
    await user.type(within(dialog).getByLabelText('Team name'), 'Acme');
    await user.click(within(dialog).getByRole('button', { name: 'Create' }));

    await waitFor(() => {
      expect(mocks.createTenant).toHaveBeenCalledWith({ displayName: 'Acme' });
      expect(getActiveTenantId()).toBe('tnt_first');
    });
  });

  it('renders the normal home stage canvas when user belongs to an active tenant', async () => {
    setActiveTenantId('tnt_existing', { userId: 'usr_1' });
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: { tenancyMode: TenancyMode.MULTI, authMethods: ['password'], features: [] },
    });
    mocks.listMyTenants.mockResolvedValue({
      items: [
        create(TenantMembershipSchema, {
          tenant: create(TenantSchema, { id: 'tnt_existing', slug: 'acme', displayName: 'Acme', status: 'ACTIVE' }),
          member: create(TenantMemberSchema, { tenantId: 'tnt_existing', role: 'OWNER' }),
        }),
      ],
    });

    renderHome();

    expect(await screen.findByText('Home')).toBeTruthy();
    expect(screen.queryByText('No team yet')).toBeNull();
  });
});
