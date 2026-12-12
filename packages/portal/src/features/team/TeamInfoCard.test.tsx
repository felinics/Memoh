import { create, type MessageInitShape } from '@bufbuild/protobuf';
import { MemohApiError, TeamSchema, type Team } from '@memoh/api-sdk';
import { UiLabelsProvider } from '@memoh/ui';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { TEAM_SLUG_TAKEN_CODE } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { setActiveLocale } from '#shared/i18n';
import { setActiveTeamId } from '#shared/session/teamStore';
import { TeamInfoCard, type TeamInfoCardProps } from './TeamInfoCard';

const mocks = vi.hoisted(() => ({
  updateTeam: vi.fn<(req: unknown) => Promise<unknown>>(),
  createTeam: vi.fn<(req: unknown) => Promise<unknown>>(),
  switchTeam: vi.fn<(teamId: string) => void>(),
}));

vi.mock('#shared/api/clients', () => ({
  teamClient: {
    updateTeam: mocks.updateTeam,
    createTeam: mocks.createTeam,
  },
}));

vi.mock('#shared/auth/useAuth', () => ({
  useSwitchTeam: () => mocks.switchTeam,
}));

function makeTeam(overrides: MessageInitShape<typeof TeamSchema> = {}): Team {
  return create(TeamSchema, {
    id: 'tm_01a2694a0b817b47abe81b5f38a6aae2',
    displayName: 'Acme Corp',
    slug: '01a2694a-0b81-7b47-abe8-1b5f38a6aae2',
    status: 'ACTIVE',
    ...overrides,
  });
}

function makeSlugTakenError(): MemohApiError {
  return new MemohApiError({
    code: TEAM_SLUG_TAKEN_CODE,
    kind: 'conflict',
    status: 409,
    message: 'team slug is already taken',
    retryable: false,
    retryAfterMs: null,
    requestId: null,
    traceId: null,
    fieldViolations: [],
    metadata: {},
    cause: undefined,
  });
}

function renderCard(props: Partial<TeamInfoCardProps> = {}) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const invalidateSpy = vi.spyOn(qc, 'invalidateQueries');
  const merged: TeamInfoCardProps = {
    team: makeTeam(),
    myRole: 'OWNER',
    canManageTeam: true,
    multiTenant: true,
    ...props,
  };

  const view = render(
    <QueryClientProvider client={qc}>
      <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>
        <TeamInfoCard {...merged} />
      </UiLabelsProvider>
    </QueryClientProvider>,
  );

  return { ...view, invalidateSpy };
}

describe('TeamInfoCard', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
    setActiveTeamId('tm_01a2694a0b817b47abe81b5f38a6aae2');
    vi.clearAllMocks();
  });

  afterEach(() => {
    cleanup();
  });

  it('normalizes and saves slug-only updates and invalidates team queries', async () => {
    const user = userEvent.setup();
    mocks.updateTeam.mockResolvedValue({
      team: makeTeam({ slug: 'acme-cloud' }),
    });

    const { invalidateSpy } = renderCard();

    const saveButton = screen.getByRole<HTMLButtonElement>('button', { name: 'Save' });
    expect(saveButton.disabled).toBe(true);

    const slugInput = screen.getByLabelText<HTMLInputElement>('Slug');
    expect(slugInput.value).toBe('01a2694a-0b81-7b47-abe8-1b5f38a6aae2');

    await user.clear(slugInput);
    await user.type(slugInput, '  Acme-Cloud  ');
    expect(saveButton.disabled).toBe(false);

    await user.click(saveButton);

    await waitFor(() => {
      expect(mocks.updateTeam).toHaveBeenCalledWith({ slug: 'acme-cloud' });
    });
    expect(invalidateSpy).toHaveBeenCalledWith({
      queryKey: portalQueryKeys.currentTeam('tm_01a2694a0b817b47abe81b5f38a6aae2'),
    });
    expect(invalidateSpy).toHaveBeenCalledWith({
      queryKey: portalQueryKeys.myTeams,
    });
  });

  it('submits both displayName and slug when both fields change', async () => {
    const user = userEvent.setup();
    mocks.updateTeam.mockResolvedValue({
      team: makeTeam({ displayName: 'Acme Labs', slug: 'acme-labs' }),
    });

    renderCard();

    const nameInput = screen.getByLabelText<HTMLInputElement>('Team name');
    const slugInput = screen.getByLabelText<HTMLInputElement>('Slug');

    await user.clear(nameInput);
    await user.type(nameInput, 'Acme Labs');
    await user.clear(slugInput);
    await user.type(slugInput, 'acme-labs');
    await user.click(screen.getByRole('button', { name: 'Save' }));

    await waitFor(() => {
      expect(mocks.updateTeam).toHaveBeenCalledWith({
        displayName: 'Acme Labs',
        slug: 'acme-labs',
      });
    });
  });

  it.each([
    ['too short', 'a'],
    ['leading hyphen', '-acme'],
    ['trailing hyphen', 'acme-'],
    ['underscore', 'acme_labs'],
    ['too long', 'a'.repeat(64)],
  ])('rejects invalid slug (%s) before calling updateTeam', async (_label, invalidSlug) => {
    const user = userEvent.setup();
    renderCard();

    const slugInput = screen.getByLabelText<HTMLInputElement>('Slug');
    const saveButton = screen.getByRole<HTMLButtonElement>('button', { name: 'Save' });

    await user.clear(slugInput);
    await user.type(slugInput, invalidSlug);
    await user.click(saveButton);

    expect(await screen.findByText('Use 2–63 lowercase letters, numbers, or interior hyphens.')).toBeTruthy();
    expect(slugInput.getAttribute('aria-invalid')).toBe('true');
    expect(mocks.updateTeam).not.toHaveBeenCalled();
  });

  it('maps iam.team_slug_taken to an inline slug error on update', async () => {
    const user = userEvent.setup();
    mocks.updateTeam.mockRejectedValue(makeSlugTakenError());

    renderCard();

    const slugInput = screen.getByLabelText<HTMLInputElement>('Slug');
    await user.clear(slugInput);
    await user.type(slugInput, 'taken-team');
    await user.click(screen.getByRole('button', { name: 'Save' }));

    expect(await screen.findByText('This slug is already in use. Choose another one.')).toBeTruthy();
    expect(slugInput.getAttribute('aria-invalid')).toBe('true');
  });

  it('creates a team with displayName only and lets the backend derive the slug', async () => {
    const user = userEvent.setup();
    mocks.createTeam.mockResolvedValue({
      membership: {
        team: makeTeam({ id: 'tm_new_1', displayName: 'New Team', slug: 'new-team-k9m4px' }),
      },
    });

    const { invalidateSpy } = renderCard();

    await user.click(screen.getByRole('button', { name: 'Create team' }));
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).queryByLabelText('Slug')).toBeNull();

    await user.type(within(dialog).getByLabelText('Team name'), 'New Team');
    await user.click(within(dialog).getByRole('button', { name: 'Create' }));

    await waitFor(() => {
      expect(mocks.createTeam).toHaveBeenCalledWith({ displayName: 'New Team' });
    });
    expect(mocks.switchTeam).toHaveBeenCalledWith('tm_new_1', { persistRemote: false });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: portalQueryKeys.myTeams });
  });

  it('renders disabled fields without Save action for non-manager members', () => {
    renderCard({ myRole: 'MEMBER', canManageTeam: false });

    expect(screen.getByLabelText<HTMLInputElement>('Team name').disabled).toBe(true);
    expect(screen.getByLabelText<HTMLInputElement>('Slug').disabled).toBe(true);
    expect(screen.queryByRole('button', { name: 'Save' })).toBeNull();
  });
});
