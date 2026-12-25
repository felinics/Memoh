import { create, type MessageInitShape } from '@bufbuild/protobuf';
import { TimestampSchema } from '@bufbuild/protobuf/wkt';
import { CredentialKind, TenantAPIKeySchema, type TenantAPIKey } from '@memoh/api-sdk';
import { UiLabelsProvider } from '@memoh/ui';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { PortalScopeProvider } from '#shared/api/scopeContext';
import type { ScopeDomainLabelResolver, ScopeLabelResolver } from '#shared/api/scopes';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { getMessages, setActiveLocale } from '#shared/i18n';
import { setActiveTenantId } from '#shared/session/tenantStore';
import { TenantApiKeysCard } from './TenantApiKeysCard';

const ACTIVE_TENANT_ID = 'tnt_01a2694a0b817b47abe81b5f38a6aae2';

const mocks = vi.hoisted(() => ({
  listTenantAPIKeys: vi.fn<(req: unknown) => Promise<unknown>>(),
  getGrantableScopes: vi.fn<(req: unknown) => Promise<unknown>>(),
  createTenantAPIKey: vi.fn<(req: unknown) => Promise<unknown>>(),
  rotateTenantAPIKey: vi.fn<(req: unknown) => Promise<unknown>>(),
  revokeTenantAPIKey: vi.fn<(req: unknown) => Promise<unknown>>(),
}));

vi.mock('#shared/api/clients', () => ({
  credentialClient: {
    listTenantAPIKeys: mocks.listTenantAPIKeys,
    getGrantableScopes: mocks.getGrantableScopes,
    createTenantAPIKey: mocks.createTenantAPIKey,
    rotateTenantAPIKey: mocks.rotateTenantAPIKey,
    revokeTenantAPIKey: mocks.revokeTenantAPIKey,
  },
}));

function makeTenantApiKey(overrides: MessageInitShape<typeof TenantAPIKeySchema> = {}): TenantAPIKey {
  return create(TenantAPIKeySchema, {
    id: 'key_01a2694a0b817b47abe81b5f38a6aae2',
    tenantId: ACTIVE_TENANT_ID,
    name: 'Existing Runner',
    keyPrefix: 'mc_tk_live_0000aaaa',
    scopes: ['iam:tenant:read'],
    environment: 'live',
    createdAt: create(TimestampSchema, { seconds: 1735689600n, nanos: 0 }),
    ...overrides,
  });
}

function renderCard(
  canManageTenant = true,
  resolvers?: {
    readonly resolveScopeDomain?: ScopeDomainLabelResolver;
    readonly resolveScopeLabel?: ScopeLabelResolver;
  },
) {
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
          <TenantApiKeysCard canManageTenant={canManageTenant} />
        </UiLabelsProvider>
      </PortalScopeProvider>
    </QueryClientProvider>,
  );

  return { ...view, invalidateSpy };
}

function hostKeyDomainResolver(domain: string): string | undefined {
  return domain === 'acme' ? 'Acme Integrations' : undefined;
}

function hostKeyScopeResolver(scope: string): string | undefined {
  return scope === 'acme:widgets:read' ? 'Read Acme widgets' : undefined;
}

describe('TenantApiKeysCard', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
    setActiveTenantId(ACTIVE_TENANT_ID);
    vi.clearAllMocks();
    mocks.listTenantAPIKeys.mockResolvedValue({
      items: [],
      nextPageToken: '',
      prevPageToken: '',
    });
    mocks.getGrantableScopes.mockResolvedValue({
      scopes: ['acme:widgets:read', 'iam:member:read', 'iam:tenant:read', 'iam:tenant:write'],
    });
  });

  afterEach(() => {
    cleanup();
  });

  it('requires both team scope and an action without adding permissions automatically', async () => {
    mocks.getGrantableScopes.mockResolvedValue({ scopes: ['iam:tenant:read', 'workspace:write', 'workspace:team'] });
    const user = userEvent.setup();
    renderCard();
    await user.click(screen.getByRole('button', { name: 'Create API key' }));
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
    expect(mocks.createTenantAPIKey).not.toHaveBeenCalled();
  });

  it('creates an API key with dynamic scopes and expiration without an environment selector, reveals secret once, and invalidates list', async () => {
    const user = userEvent.setup();
    const rawKey = 'mc_tk_live_exampleRawSecretValue123456';
    mocks.createTenantAPIKey.mockResolvedValue({
      key: makeTenantApiKey({ name: 'CI Runner', scopes: ['iam:tenant:read', 'acme:widgets:read'] }),
      rawKey,
    });

    const { invalidateSpy } = renderCard();

    await user.click(screen.getByRole('button', { name: 'Create API key' }));
    const dialog = await screen.findByRole('dialog');

    await waitFor(() => {
      expect(mocks.getGrantableScopes).toHaveBeenCalledWith({
        kind: CredentialKind.TENANT_API_KEY,
      });
    });

    // No environment selector is shown; dynamic OSS + unknown host scopes are grouped cleanly.
    expect(within(dialog).queryByLabelText(/environment/i)).toBeNull();
    expect(await within(dialog).findByText('Identity & Team')).toBeTruthy();
    expect(within(dialog).getByText('Acme')).toBeTruthy();
    expect(within(dialog).getByText('acme:widgets:read')).toBeTruthy();

    // Default scope iam:tenant:read is checked.
    const tenantReadCheckbox = within(dialog).getByRole('checkbox', { name: /iam:tenant:read/ });
    expect(tenantReadCheckbox.getAttribute('aria-checked')).toBe('true');

    const createButton = within(dialog).getByRole<HTMLButtonElement>('button', { name: 'Create' });
    expect(createButton.disabled).toBe(true);

    // Unchecking the last scope shows inline validation and keeps Create disabled.
    await user.type(within(dialog).getByLabelText(/Name/), '  CI Runner  ');
    await user.click(tenantReadCheckbox);
    expect(await within(dialog).findByText('Select at least one permission.')).toBeTruthy();
    expect(createButton.disabled).toBe(true);

    // Quick Reset to default restores iam:tenant:read, and adding unknown scope works cleanly.
    await user.click(within(dialog).getByRole('button', { name: 'Reset to default' }));
    expect(tenantReadCheckbox.getAttribute('aria-checked')).toBe('true');
    await user.click(within(dialog).getByRole('checkbox', { name: /acme:widgets:read/ }));
    expect(createButton.disabled).toBe(false);

    // Select 90-day expiration.
    await user.click(within(dialog).getByRole('combobox', { name: 'Expiration' }));
    await user.click(await screen.findByRole('option', { name: '90 days' }));
    await user.click(createButton);

    await waitFor(() => {
      expect(mocks.createTenantAPIKey).toHaveBeenCalledTimes(1);
    });
    const [requestArg] = mocks.createTenantAPIKey.mock.calls[0] ?? [];
    expect(requestArg).toMatchObject({
      name: 'CI Runner',
      scopes: ['iam:tenant:read', 'acme:widgets:read'],
    });
    expect(requestArg).not.toHaveProperty('environment');
    expect(requestArg).toHaveProperty('expiresAt');

    expect(
      await within(dialog).findByText('Copy this secret now. For security reasons it will never be displayed again.'),
    ).toBeTruthy();
    const secretInput = within(dialog).getByLabelText<HTMLInputElement>('Team API keys');
    expect(secretInput.value).toBe(rawKey);
    expect(secretInput.closest('[data-sentry-block]')).toBeTruthy();
    expect(invalidateSpy).toHaveBeenCalledWith({
      queryKey: portalQueryKeys.tenantApiKeysRoot(ACTIVE_TENANT_ID),
    });
  });

  it('omits expiresAt when No expiration is chosen and retries grantable scopes on error', async () => {
    const user = userEvent.setup();
    mocks.getGrantableScopes
      .mockRejectedValueOnce(new Error('scope service unavailable'))
      .mockResolvedValueOnce({ scopes: ['iam:tenant:read', 'iam:tenant:write'] });
    mocks.createTenantAPIKey.mockResolvedValue({
      key: makeTenantApiKey({ name: 'Permanent Key' }),
      rawKey: 'mc_tk_live_permanentSecret',
    });

    renderCard();

    await user.click(screen.getByRole('button', { name: 'Create API key' }));
    const dialog = await screen.findByRole('dialog');

    expect(await within(dialog).findByText('Unable to load available permissions.')).toBeTruthy();
    expect(within(dialog).queryByText('scope service unavailable')).toBeNull();
    await user.click(within(dialog).getByRole('button', { name: 'Retry' }));
    expect(await within(dialog).findByRole('checkbox', { name: /iam:tenant:read/ })).toBeTruthy();

    await user.click(within(dialog).getByRole('button', { name: 'Select all' }));
    await user.type(within(dialog).getByLabelText(/Name/), 'Permanent Key');
    await user.click(within(dialog).getByRole('button', { name: 'Create' }));

    await waitFor(() => {
      expect(mocks.createTenantAPIKey).toHaveBeenCalledWith({
        name: 'Permanent Key',
        scopes: ['iam:tenant:read', 'iam:tenant:write'],
      });
    });
  });

  it('renders skeletons while pending (no empty flash), shows scopes and expiration on rows, and tracks per-row actions', async () => {
    const user = userEvent.setup();
    let resolveList!: (val: unknown) => void;
    mocks.listTenantAPIKeys.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveList = resolve;
        }),
    );

    renderCard(true);
    expect(screen.queryByText('Nothing here yet')).toBeNull();

    resolveList({
      items: [
        makeTenantApiKey({
          id: 'key_1',
          name: 'Build Pipeline',
          keyPrefix: 'mc_tk_test_1111aaaa',
          environment: 'test',
          scopes: ['iam:tenant:read', 'iam:tenant:write', 'iam:member:read', 'iam:member:write'],
          expiresAt: create(TimestampSchema, { seconds: 4_102_444_800n, nanos: 0 }),
        }),
        makeTenantApiKey({
          id: 'key_2',
          name: 'Deploy Key',
          keyPrefix: 'mc_tk_live_2222bbbb',
          scopes: ['iam:tenant:read'],
        }),
      ],
      nextPageToken: 'next_page',
      prevPageToken: '',
    });

    expect(await screen.findByText('Build Pipeline')).toBeTruthy();
    const en = getMessages('en-US');
    const tenantReadBadges = screen.getAllByText(en.credential_scope_iam_tenant_read());
    expect(tenantReadBadges.length).toBeGreaterThanOrEqual(2);
    expect(tenantReadBadges[0]?.getAttribute('title')).toBe('iam:tenant:read');
    expect(screen.getByText(en.credential_scope_iam_tenant_write()).getAttribute('title')).toBe('iam:tenant:write');
    expect(screen.queryByText('iam:tenant:read')).toBeNull();
    const description = screen.getByText(/mc_tk_test_1111aaaa…/);
    expect(description.textContent).not.toContain('·');
    expect(description.textContent).not.toContain(', test,');
    expect(description.textContent).toContain('4 scopes');
    expect(description.textContent).toContain('Expires');
    const overflowBadge = screen.getByText('+1');
    expect(overflowBadge).toBeTruthy();
    expect(overflowBadge.getAttribute('title')).toContain(en.credential_scope_iam_member_write());

    // Clicking Rotate on row 1 spins only row 1's Rotate and disables all row actions.
    let resolveRotate!: (val: unknown) => void;
    mocks.rotateTenantAPIKey.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveRotate = resolve;
        }),
    );
    const rotateButtons = screen.getAllByRole<HTMLButtonElement>('button', { name: 'Rotate' });
    const revokeButtons = screen.getAllByRole<HTMLButtonElement>('button', { name: 'Revoke' });
    await user.click(rotateButtons[0]);
    expect(mocks.rotateTenantAPIKey).not.toHaveBeenCalled();

    const confirmDialog = await screen.findByRole('alertdialog');
    await user.click(within(confirmDialog).getByRole('button', { name: 'Rotate' }));

    await waitFor(() => {
      expect(rotateButtons[0]?.getAttribute('data-loading')).toBe('true');
      expect(rotateButtons[1]?.getAttribute('data-loading')).toBeNull();
      expect(rotateButtons[1]?.disabled).toBe(true);
      expect(revokeButtons[0]?.disabled).toBe(true);
    });

    resolveRotate({ key: makeTenantApiKey({ id: 'key_1_new' }), rawKey: 'mc_tk_live_rotated' });
    expect(await screen.findByRole('dialog')).toBeTruthy();
  });

  it('shows error banner with Retry when list query fails and preserves previous page on pagination', async () => {
    const user = userEvent.setup();
    mocks.listTenantAPIKeys.mockRejectedValueOnce(new Error('network blip')).mockResolvedValueOnce({
      items: [makeTenantApiKey({ id: 'key_p1', name: 'Page One Key' })],
      nextPageToken: 'tok_2',
      prevPageToken: '',
    });

    renderCard(false);

    expect(await screen.findByRole('alert')).toBeTruthy();
    expect(screen.queryByText('network blip')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Create API key' })).toBeNull();

    await user.click(screen.getByRole('button', { name: 'Retry' }));
    expect(await screen.findByText('Page One Key')).toBeTruthy();

    let resolvePage2!: (val: unknown) => void;
    mocks.listTenantAPIKeys.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolvePage2 = resolve;
        }),
    );
    await user.click(screen.getByRole('button', { name: 'Next' }));
    // Previous page row remains visible while next page loads.
    expect(screen.getByText('Page One Key')).toBeTruthy();
    resolvePage2({
      items: [makeTenantApiKey({ id: 'key_p2', name: 'Page Two Key' })],
      nextPageToken: '',
      prevPageToken: 'tok_1',
    });
    expect(await screen.findByText('Page Two Key')).toBeTruthy();
  });

  it('applies host scope resolvers to Tenant API key row badges and scope picker', async () => {
    const user = userEvent.setup();
    mocks.listTenantAPIKeys.mockResolvedValue({
      items: [
        makeTenantApiKey({
          id: 'key_custom',
          name: 'Custom Host Key',
          scopes: ['acme:widgets:read', 'unknown:ops:run'],
        }),
      ],
      nextPageToken: '',
      prevPageToken: '',
    });

    renderCard(true, {
      resolveScopeDomain: hostKeyDomainResolver,
      resolveScopeLabel: hostKeyScopeResolver,
    });

    expect(await screen.findByText('Custom Host Key')).toBeTruthy();
    expect(screen.getByText('Read Acme widgets').getAttribute('title')).toBe('acme:widgets:read');
    expect(screen.getByText('unknown:ops:run').getAttribute('title')).toBe('unknown:ops:run');

    await user.click(screen.getByRole('button', { name: 'Create API key' }));
    const dialog = await screen.findByRole('dialog');
    expect(await within(dialog).findByText('Acme Integrations')).toBeTruthy();
    expect(within(dialog).getByText('Read Acme widgets')).toBeTruthy();
  });
});
