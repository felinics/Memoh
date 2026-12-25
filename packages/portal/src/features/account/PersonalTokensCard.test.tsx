import { create, type MessageInitShape } from '@bufbuild/protobuf';
import { TimestampSchema } from '@bufbuild/protobuf/wkt';
import { CredentialKind, PersonalAccessTokenSchema, TenancyMode, type PersonalAccessToken } from '@memoh/api-sdk';
import { UiLabelsProvider } from '@memoh/ui';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { PortalScopeProvider } from '#shared/api/scopeContext';
import type { ScopeDomainLabelResolver, ScopeLabelResolver } from '#shared/api/scopes';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { getMessages, setActiveLocale } from '#shared/i18n';
import { PersonalTokensCard } from './PersonalTokensCard';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  listMyTenants: vi.fn<() => Promise<unknown>>(),
  listPersonalAccessTokens: vi.fn<(req: unknown) => Promise<unknown>>(),
  getGrantableScopes: vi.fn<(req: unknown) => Promise<unknown>>(),
  createPersonalAccessToken: vi.fn<(req: unknown) => Promise<unknown>>(),
  rotatePersonalAccessToken: vi.fn<(req: unknown) => Promise<unknown>>(),
  revokePersonalAccessToken: vi.fn<(req: unknown) => Promise<unknown>>(),
}));

vi.mock('#shared/api/clients', () => ({
  siteClient: {
    getSiteMeta: mocks.getSiteMeta,
  },
  tenantClient: {
    listMyTenants: mocks.listMyTenants,
  },
  credentialClient: {
    listPersonalAccessTokens: mocks.listPersonalAccessTokens,
    getGrantableScopes: mocks.getGrantableScopes,
    createPersonalAccessToken: mocks.createPersonalAccessToken,
    rotatePersonalAccessToken: mocks.rotatePersonalAccessToken,
    revokePersonalAccessToken: mocks.revokePersonalAccessToken,
  },
}));

function makePersonalAccessToken(
  overrides: MessageInitShape<typeof PersonalAccessTokenSchema> = {},
): PersonalAccessToken {
  return create(PersonalAccessTokenSchema, {
    id: 'pat_01a2694a0b817b47abe81b5f38a6aae2',
    userId: 'usr_01a2694a0b817b47abe81b5f38a6aae2',
    name: 'Existing Workstation',
    tokenPrefix: 'mc_pat_live_0000aaaa',
    scopes: ['iam:self:read', 'iam:tenant:read'],
    environment: 'live',
    createdAt: create(TimestampSchema, { seconds: 1735689600n, nanos: 0 }),
    expiresAt: create(TimestampSchema, { seconds: 4_102_444_800n, nanos: 0 }),
    ...overrides,
  });
}

function renderCard(resolvers?: {
  readonly resolveScopeDomain?: ScopeDomainLabelResolver;
  readonly resolveScopeLabel?: ScopeLabelResolver;
}) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const invalidateSpy = vi.spyOn(qc, 'invalidateQueries');

  const view = render(
    <QueryClientProvider client={qc}>
      <PortalScopeProvider
        resolveScopeDomain={resolvers?.resolveScopeDomain}
        resolveScopeLabel={resolvers?.resolveScopeLabel}
      >
        <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>
          <PersonalTokensCard />
        </UiLabelsProvider>
      </PortalScopeProvider>
    </QueryClientProvider>,
  );

  return { ...view, invalidateSpy };
}

function hostScopeDomainResolver(domain: string): string | undefined {
  return domain === 'acme' ? 'Acme Automation' : undefined;
}

function hostScopeLabelResolver(scope: string): string | undefined {
  return scope === 'acme:widgets:read' ? 'Read Acme widgets' : undefined;
}

describe('PersonalTokensCard', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
    vi.clearAllMocks();
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: {
        tenancyMode: TenancyMode.SINGLE,
        authMethods: ['password'],
        features: [],
      },
    });
    mocks.listMyTenants.mockResolvedValue({
      items: [],
    });
    mocks.listPersonalAccessTokens.mockResolvedValue({
      items: [],
      nextPageToken: '',
      prevPageToken: '',
    });
    mocks.getGrantableScopes.mockResolvedValue({
      scopes: ['iam:self:read', 'iam:tenant:read', 'iam:tenant:write', 'notifications:inbox:read'],
    });
  });

  afterEach(() => {
    cleanup();
  });

  it('requires both team scope and an action without adding permissions automatically', async () => {
    mocks.getGrantableScopes.mockResolvedValue({ scopes: ['iam:tenant:read', 'workspace:write', 'workspace:team'] });
    const user = userEvent.setup();
    renderCard();
    await user.click(screen.getByRole('button', { name: 'Create token' }));
    const dialog = within(await screen.findByRole('dialog'));
    const write = await dialog.findByRole('checkbox', { name: /workspace:write/ });
    const team = dialog.getByRole('checkbox', { name: /workspace:team/ });
    const createButton = dialog.getByRole<HTMLButtonElement>('button', { name: 'Create' });
    await user.type(dialog.getByLabelText(/Name/), 'runner');
    await user.click(write);
    expect(createButton.disabled).toBe(true);
    expect(team.getAttribute('aria-checked')).toBe('false');
    expect(dialog.getByText('Select team workspaces and at least one workspace action together.')).toBeTruthy();
    await user.click(team);
    expect(createButton.disabled).toBe(false);
    expect(dialog.queryByText('Select team workspaces and at least one workspace action together.')).toBeNull();
    await user.click(write);
    expect(createButton.disabled).toBe(true);
    expect(dialog.getByText('Select team workspaces and at least one workspace action together.')).toBeTruthy();
    await user.click(team);
    expect(createButton.disabled).toBe(false);
    expect(dialog.queryByText('Select team workspaces and at least one workspace action together.')).toBeNull();
    expect(mocks.createPersonalAccessToken).not.toHaveBeenCalled();
  });

  it('creates a personal access token with default scopes and 90-day expiry without an environment selector', async () => {
    const user = userEvent.setup();
    const rawToken = 'mc_pat_live_exampleRawSecretValue654321';
    mocks.createPersonalAccessToken.mockResolvedValue({
      token: makePersonalAccessToken({ name: 'CLI workstation' }),
      rawToken,
    });

    const { invalidateSpy } = renderCard();

    await user.click(screen.getByRole('button', { name: 'Create token' }));
    const dialog = await screen.findByRole('dialog');

    await waitFor(() => {
      expect(mocks.getGrantableScopes).toHaveBeenCalledWith({
        kind: CredentialKind.PERSONAL_ACCESS_TOKEN,
        scopedTenantId: '',
      });
    });

    expect(within(dialog).queryByLabelText(/environment/i)).toBeNull();
    expect(within(dialog).queryByLabelText('Team scope')).toBeNull();
    expect(await within(dialog).findByText('Identity & Team')).toBeTruthy();
    expect(within(dialog).getByText('Notifications')).toBeTruthy();

    const expirySelect = within(dialog).getByRole('combobox', { name: 'Expiration' });
    expect(expirySelect.textContent).toContain('90 days');

    const createButton = within(dialog).getByRole<HTMLButtonElement>('button', { name: 'Create' });
    expect(createButton.disabled).toBe(true);

    await user.type(within(dialog).getByLabelText(/Name/), '  CLI workstation  ');
    expect(createButton.disabled).toBe(false);

    await user.click(createButton);

    await waitFor(() => {
      expect(mocks.createPersonalAccessToken).toHaveBeenCalledTimes(1);
    });
    const [requestArg] = mocks.createPersonalAccessToken.mock.calls[0] ?? [];
    expect(requestArg).toMatchObject({
      name: 'CLI workstation',
      scopes: ['iam:self:read', 'iam:tenant:read'],
    });
    expect(requestArg).not.toHaveProperty('environment');
    expect(requestArg).not.toHaveProperty('scopedTenantId');
    expect(requestArg).toHaveProperty('expiresAt');

    expect(
      await within(dialog).findByText('Copy this secret now. For security reasons it will never be displayed again.'),
    ).toBeTruthy();
    const secretInput = within(dialog).getByLabelText<HTMLInputElement>('Personal access tokens');
    expect(secretInput.value).toBe(rawToken);
    expect(secretInput.closest('[data-sentry-block]')).toBeTruthy();
    expect(invalidateSpy).toHaveBeenCalledWith({
      queryKey: portalQueryKeys.patsRoot,
    });
  });

  it('refetches grantable scopes when PAT tenant scope changes and prunes disallowed scopes automatically', async () => {
    const user = userEvent.setup();
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: {
        tenancyMode: TenancyMode.MULTI,
        authMethods: ['password'],
        features: ['iam.multi_tenant'],
      },
    });
    mocks.listMyTenants.mockResolvedValue({
      items: [
        { tenant: { id: 'tenant_owner', slug: 'alpha', displayName: 'Alpha' }, member: { role: 'OWNER' } },
        { tenant: { id: 'tenant_member', slug: 'beta', displayName: 'Beta' }, member: { role: 'MEMBER' } },
      ],
    });
    mocks.getGrantableScopes.mockImplementation(async (req: unknown) => {
      const scopedTenantId =
        typeof req === 'object' && req !== null && 'scopedTenantId' in req ? Reflect.get(req, 'scopedTenantId') : '';
      if (scopedTenantId === 'tenant_member') {
        return { scopes: ['iam:member:read', 'iam:self:read', 'iam:tenant:read'] };
      }
      return {
        scopes: ['iam:self:read', 'iam:tenant:read', 'iam:tenant:write', 'notifications:inbox:read'],
      };
    });
    mocks.createPersonalAccessToken.mockResolvedValue({
      token: makePersonalAccessToken({ name: 'Beta Scoped PAT', scopedTenantId: 'tenant_member' }),
      rawToken: 'mc_pat_live_scopedSecret',
    });

    renderCard();

    await user.click(screen.getByRole('button', { name: 'Create token' }));
    const dialog = await screen.findByRole('dialog');

    const tenantScopeSelect = await within(dialog).findByRole('combobox', { name: 'Team scope' });
    expect(tenantScopeSelect.textContent).toContain('All teams');

    // Select an extra scope only available in unscoped mode.
    const tenantWriteCheckbox = await within(dialog).findByRole('checkbox', { name: /iam:tenant:write/ });
    await user.click(tenantWriteCheckbox);
    expect(tenantWriteCheckbox.getAttribute('aria-checked')).toBe('true');

    // Switch tenant scope to tenant_member; iam:tenant:write must be pruned automatically.
    await user.click(tenantScopeSelect);
    await user.click(await screen.findByRole('option', { name: 'Beta' }));

    await waitFor(() => {
      expect(mocks.getGrantableScopes).toHaveBeenCalledWith({
        kind: CredentialKind.PERSONAL_ACCESS_TOKEN,
        scopedTenantId: 'tenant_member',
      });
    });
    await waitFor(() => {
      expect(within(dialog).queryByRole('checkbox', { name: /iam:tenant:write/ })).toBeNull();
    });
    expect(
      within(dialog)
        .getByRole('checkbox', { name: /iam:self:read/ })
        .getAttribute('aria-checked'),
    ).toBe('true');
    expect(
      within(dialog)
        .getByRole('checkbox', { name: /iam:tenant:read/ })
        .getAttribute('aria-checked'),
    ).toBe('true');

    await user.type(within(dialog).getByLabelText(/Name/), 'Beta Scoped PAT');
    await user.click(within(dialog).getByRole('combobox', { name: 'Expiration' }));
    await user.click(await screen.findByRole('option', { name: '180 days' }));
    await user.click(within(dialog).getByRole('button', { name: 'Create' }));

    await waitFor(() => {
      expect(mocks.createPersonalAccessToken).toHaveBeenCalledTimes(1);
    });
    const [requestArg] = mocks.createPersonalAccessToken.mock.calls[0] ?? [];
    expect(requestArg).toMatchObject({
      name: 'Beta Scoped PAT',
      scopedTenantId: 'tenant_member',
      scopes: ['iam:self:read', 'iam:tenant:read'],
    });
  });

  it('renders tenant scope badge, scope badges, and expiry without redundant environment text, plus per-row loading', async () => {
    const user = userEvent.setup();
    mocks.getSiteMeta.mockResolvedValue({
      capabilities: {
        tenancyMode: TenancyMode.MULTI,
        authMethods: ['password'],
        features: ['iam.multi_tenant'],
      },
    });
    mocks.listMyTenants.mockResolvedValue({
      items: [{ tenant: { id: 'tenant_alpha', slug: 'alpha', displayName: 'Alpha' }, member: { role: 'OWNER' } }],
    });
    mocks.listPersonalAccessTokens.mockResolvedValue({
      items: [
        makePersonalAccessToken({
          id: 'pat_1',
          name: 'Laptop CLI',
          tokenPrefix: 'mc_pat_test_1111aaaa',
          environment: 'test',
          scopedTenantId: 'tenant_alpha',
          scopes: ['iam:self:read', 'iam:tenant:read'],
        }),
        makePersonalAccessToken({
          id: 'pat_2',
          name: 'Backup CLI',
          tokenPrefix: 'mc_pat_live_9999ijkl',
          scopes: ['iam:self:read'],
        }),
      ],
      nextPageToken: '',
      prevPageToken: '',
    });

    renderCard();

    expect(await screen.findByText('Laptop CLI')).toBeTruthy();
    expect(await screen.findByText('Team: Alpha')).toBeTruthy();
    const en = getMessages('en-US');
    const selfReadBadges = screen.getAllByText(en.credential_scope_iam_self_read());
    expect(selfReadBadges.length).toBeGreaterThanOrEqual(2);
    expect(selfReadBadges[0]?.getAttribute('title')).toBe('iam:self:read');
    expect(screen.getByText(en.credential_scope_iam_tenant_read()).getAttribute('title')).toBe('iam:tenant:read');
    expect(screen.queryByText('iam:self:read')).toBeNull();
    const description = screen.getByText(/mc_pat_test_1111aaaa…/);
    expect(description.textContent).not.toContain('·');
    expect(description.textContent).not.toContain(', test,');
    expect(description.textContent).toContain('2 scopes');
    expect(description.textContent).toContain('Expires');

    let resolveRevoke!: (val: unknown) => void;
    mocks.revokePersonalAccessToken.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveRevoke = resolve;
        }),
    );

    const revokeButtons = screen.getAllByRole<HTMLButtonElement>('button', { name: 'Revoke' });
    const rotateButtons = screen.getAllByRole<HTMLButtonElement>('button', { name: 'Rotate' });
    await user.click(revokeButtons[0]);
    expect(mocks.revokePersonalAccessToken).not.toHaveBeenCalled();

    const confirmDialog = await screen.findByRole('alertdialog');
    await user.click(within(confirmDialog).getByRole('button', { name: 'Revoke' }));

    await waitFor(() => {
      expect(revokeButtons[0]?.getAttribute('data-loading')).toBe('true');
      expect(revokeButtons[1]?.getAttribute('data-loading')).toBeNull();
      expect(revokeButtons[1]?.disabled).toBe(true);
      expect(rotateButtons[0]?.disabled).toBe(true);
    });

    resolveRevoke({});
  });

  it('applies host scope resolvers to PAT list badges and scope picker with clean raw-code fallback', async () => {
    const user = userEvent.setup();
    mocks.listPersonalAccessTokens.mockResolvedValue({
      items: [
        makePersonalAccessToken({
          id: 'pat_custom',
          name: 'Custom Host PAT',
          scopes: ['acme:widgets:read', 'unknown:ops:run'],
        }),
      ],
      nextPageToken: '',
      prevPageToken: '',
    });
    mocks.getGrantableScopes.mockResolvedValue({
      scopes: ['acme:widgets:read', 'iam:self:read', 'unknown:ops:run'],
    });

    renderCard({
      resolveScopeDomain: hostScopeDomainResolver,
      resolveScopeLabel: hostScopeLabelResolver,
    });

    expect(await screen.findByText('Custom Host PAT')).toBeTruthy();
    expect(screen.getByText('Read Acme widgets').getAttribute('title')).toBe('acme:widgets:read');
    expect(screen.getByText('unknown:ops:run').getAttribute('title')).toBe('unknown:ops:run');

    await user.click(screen.getByRole('button', { name: 'Create token' }));
    const dialog = await screen.findByRole('dialog');
    expect(await within(dialog).findByText('Acme Automation')).toBeTruthy();
    expect(within(dialog).getByText('Read Acme widgets')).toBeTruthy();
    expect(within(dialog).getByText('Unknown')).toBeTruthy();
  });

  it('titles the secret reveal dialog as Token rotated when rotating an existing token', async () => {
    const user = userEvent.setup();
    mocks.listPersonalAccessTokens.mockResolvedValue({
      items: [makePersonalAccessToken({ id: 'pat_rot', name: 'Build Runner', scopes: ['iam:self:read'] })],
      nextPageToken: '',
      prevPageToken: '',
    });
    mocks.rotatePersonalAccessToken.mockResolvedValueOnce({ rawToken: 'memoh_pat_rotated_secret' });

    renderCard();

    expect(await screen.findByText('Build Runner')).toBeTruthy();
    await user.click(screen.getByRole('button', { name: 'Rotate' }));
    const confirmDialog = await screen.findByRole('alertdialog');
    await user.click(within(confirmDialog).getByRole('button', { name: 'Rotate' }));

    const secretDialog = await screen.findByRole('dialog');
    expect(within(secretDialog).getByText('Token rotated')).toBeTruthy();
    expect(within(secretDialog).queryByText('Create token')).toBeNull();
    expect(within(secretDialog).getByDisplayValue('memoh_pat_rotated_secret')).toBeTruthy();
  });
});
