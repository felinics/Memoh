import { create } from '@bufbuild/protobuf';
import { TeamMemberSchema, TeamMembershipSchema, TeamSchema, TenancyMode } from '@memoh/api-sdk';
import { UiLabelsProvider } from '@memoh/ui';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { setActiveLocale } from '#shared/i18n';
import { getActiveTeamId, setActiveTeamId } from '#shared/session/teamStore';
import { WorkspaceHomePage } from './WorkspaceHomePage';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  listMyTeams: vi.fn<() => Promise<unknown>>(),
  createTeam: vi.fn<(req: unknown) => Promise<unknown>>(),
}));

vi.mock('#shared/api/clients', () => ({
  siteClient: { getSiteMeta: mocks.getSiteMeta },
  teamClient: {
    listMyTeams: mocks.listMyTeams,
    createTeam: mocks.createTeam,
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
          <WorkspaceHomePage />
        </UiLabelsProvider>
      </QueryClientProvider>,
    ),
  };
}

describe('WorkspaceHomePage zero-team guidance', () => {
  beforeEach(() => {
    window.sessionStorage.clear();
    window.localStorage.clear();
    setActiveLocale('en-US');
    setActiveTeamId(null);
    vi.clearAllMocks();
  });

  afterEach(() => {
    setActiveTeamId(null);
    cleanup();
  });

  it('shows guided empty state with Create team dialog when multi-tenant user has zero teams', async () => {
    const user = userEvent.setup();
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: { tenancyMode: TenancyMode.MULTI, authMethods: ['password'], features: [] },
    });
    mocks.listMyTeams.mockResolvedValue({ items: [] });
    const createdMembership = create(TeamMembershipSchema, {
      team: create(TeamSchema, { id: 'tm_first', slug: 'acme-abc123', displayName: 'Acme', status: 'ACTIVE' }),
      member: create(TeamMemberSchema, { teamId: 'tm_first', role: 'OWNER' }),
    });
    mocks.createTeam.mockResolvedValue({ membership: createdMembership });

    renderHome();

    expect(await screen.findByText('No team yet')).toBeTruthy();
    await user.click(screen.getByRole('button', { name: 'Create team' }));

    const dialog = await screen.findByRole('dialog');
    await user.type(within(dialog).getByLabelText('Team name'), 'Acme');
    await user.click(within(dialog).getByRole('button', { name: 'Create' }));

    await waitFor(() => {
      expect(mocks.createTeam).toHaveBeenCalledWith({ displayName: 'Acme' });
      expect(getActiveTeamId()).toBe('tm_first');
    });
  });

  it('renders the normal workspace stage canvas when user belongs to an active team', async () => {
    setActiveTeamId('tm_existing', { userId: 'usr_1' });
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: { tenancyMode: TenancyMode.MULTI, authMethods: ['password'], features: [] },
    });
    mocks.listMyTeams.mockResolvedValue({
      items: [
        create(TeamMembershipSchema, {
          team: create(TeamSchema, { id: 'tm_existing', slug: 'acme', displayName: 'Acme', status: 'ACTIVE' }),
          member: create(TeamMemberSchema, { teamId: 'tm_existing', role: 'OWNER' }),
        }),
      ],
    });

    renderHome();

    expect(await screen.findByText('Workspace')).toBeTruthy();
    expect(screen.queryByText('No team yet')).toBeNull();
  });
});
