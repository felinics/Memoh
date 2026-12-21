import { create } from '@bufbuild/protobuf';
import {
  AuthOutcome,
  LegalDocumentSchema,
  MemohApiError,
  PendingSignupSchema,
  SignupTenantMode,
  type PendingSignup,
} from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import {
  Outlet,
  RouterProvider,
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  useLocation,
} from '@tanstack/react-router';
import { act, cleanup, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  ADMISSION_DENIED_CODE,
  EMAIL_TAKEN_CODE,
  INITIAL_SETUP_ALREADY_DONE_CODE,
  LEGAL_ACCEPTANCE_REQUIRED_CODE,
  SIGNUP_TICKET_INVALID_CODE,
  TENANT_INVITATION_NOT_FOUND_CODE,
} from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import {
  PENDING_OAUTH_METHOD_STORAGE_KEY,
  readLastAuthMethod,
  setPendingOAuthMethod,
} from '#shared/auth/lastAuthMethod';
import { getMessages, setActiveLocale, type PortalMessages } from '#shared/i18n';
import { PORTAL_LOGIN_STORAGE_KEY } from '#shared/session/sessionSync';
import { getActiveTenantId, setActiveTenantId } from '#shared/session/tenantStore';
import { SignupCompletePage } from './SignupCompletePage';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  getMe: vi.fn<() => Promise<unknown>>(),
  getPendingSignup: vi.fn<() => Promise<unknown>>(),
  completeSignup: vi.fn<(req: unknown) => Promise<unknown>>(),
  cancelPendingSignup: vi.fn<() => Promise<unknown>>(),
}));

vi.mock('#shared/api/clients', () => ({
  siteClient: {
    getSiteMeta: mocks.getSiteMeta,
  },
  accountClient: {
    getMe: mocks.getMe,
  },
  authClient: {
    getPendingSignup: mocks.getPendingSignup,
    completeSignup: mocks.completeSignup,
    cancelPendingSignup: mocks.cancelPendingSignup,
  },
}));

function makeApiError(overrides: Partial<ConstructorParameters<typeof MemohApiError>[0]>): MemohApiError {
  return new MemohApiError({
    code: 'internal_error',
    kind: 'internal',
    status: 500,
    message: 'Unexpected error',
    retryable: false,
    retryAfterMs: null,
    requestId: null,
    traceId: null,
    fieldViolations: [],
    metadata: {},
    cause: undefined,
    ...overrides,
  });
}

function makeLegalDoc(type: string, version: string, url: string) {
  return create(LegalDocumentSchema, { type, version, url });
}

function makePendingSignup(overrides: Partial<PendingSignup> = {}): PendingSignup {
  return create(PendingSignupSchema, {
    email: 'alice@example.com',
    authMethod: 'OAUTH',
    oauthProvider: 'google',
    suggestedDisplayName: 'Alice Chen',
    suggestedTenantName: 'Personal',
    tenantMode: SignupTenantMode.CREATE_PERSONAL,
    invitedTenantName: '',
    invitedRole: '',
    locale: 'en-US',
    returnTo: '/notifications',
    requiredLegalDocuments: [
      makeLegalDoc('terms_of_service', '2026-12-01', 'https://example.com/legal/terms'),
      makeLegalDoc('acceptable_use_policy', '2026-12-01', 'https://example.com/legal/aup'),
      makeLegalDoc('privacy_policy', '2026-12-01', 'https://example.com/legal/privacy'),
    ],
    ...overrides,
  });
}

function RouteEcho({ testId }: { readonly testId: string }) {
  const location = useLocation();
  return <div data-testid={testId}>{`${location.pathname}${location.searchStr}`}</div>;
}

function renderSignupComplete(options?: { readonly initialEntry?: string }) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const invalidateSpy = vi.spyOn(qc, 'invalidateQueries');

  const rootRoute = createRootRoute({
    component: () => <Outlet />,
  });
  const signupCompleteRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/signup/complete',
    component: SignupCompletePage,
  });
  const loginRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/login',
    component: () => <RouteEcho testId="login-route" />,
  });
  const notificationsRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/notifications',
    component: () => <RouteEcho testId="notifications-route" />,
  });
  const homeRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/',
    component: () => <RouteEcho testId="home-route" />,
  });

  const router = createRouter({
    routeTree: rootRoute.addChildren([signupCompleteRoute, loginRoute, notificationsRoute, homeRoute]),
    history: createMemoryHistory({
      initialEntries: [options?.initialEntry ?? '/signup/complete'],
    }),
  });

  const view = render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );

  return { ...view, queryClient: qc, invalidateSpy };
}

describe('SignupCompletePage', () => {
  beforeEach(() => {
    window.localStorage.clear();
    window.sessionStorage.clear();
    setActiveLocale('en-US');
    setActiveTenantId(null);
    vi.clearAllMocks();
    mocks.getSiteMeta.mockResolvedValue({ edition: 'oss' });
  });

  afterEach(() => {
    setActiveTenantId(null);
    cleanup();
  });

  it('completes OAuth new-tenant signup inside AuthShell with structured legal rows and zero extra inputs', async () => {
    const user = userEvent.setup();
    mocks.getPendingSignup.mockResolvedValue({
      pendingSignup: makePendingSignup(),
    });
    mocks.completeSignup.mockResolvedValue({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTenantId: 'tenant_new_1',
      returnTo: '/notifications',
    });

    const { container, queryClient, invalidateSpy } = renderSignupComplete();
    queryClient.setQueryData(portalQueryKeys.siteMeta, { edition: 'oss' });
    queryClient.setQueryData(portalQueryKeys.me, { user: { id: 'stale_user' } });
    queryClient.setQueryData(portalQueryKeys.myTenants, { items: [{ tenant: { id: 'stale_tenant' } }] });

    expect(await screen.findByText('alice@example.com')).toBeTruthy();
    expect(screen.queryByRole('dialog')).toBeNull();
    expect(container.querySelector('.login-scope')).toBeTruthy();
    expect(container.querySelector('.login-doc-list')).toBeTruthy();
    const collapse = container.querySelector('.login-collapse');
    expect(collapse?.querySelector('.login-identity-pill')).toBeTruthy();
    for (const el of collapse?.querySelectorAll('*') ?? []) {
      expect(el.getAttribute('class') ?? '').not.toMatch(/(?:^|\s)(?:[a-z0-9:-]+:)?(?:-mt-|mt-\[-)/);
    }
    expect(mocks.getSiteMeta).not.toHaveBeenCalled();

    expect(screen.queryByRole('textbox')).toBeNull();
    expect(screen.queryByRole('checkbox')).toBeNull();

    const tosLink = screen.getByRole('link', { name: 'Terms of Service' });
    const aupLink = screen.getByRole('link', { name: 'Acceptable Use Policy' });
    const privacyLink = screen.getByRole('link', { name: 'Privacy Policy' });
    expect(tosLink.getAttribute('href')).toBe('https://example.com/legal/terms');
    expect(tosLink.getAttribute('target')).toBe('_blank');
    expect(tosLink.getAttribute('rel')).toBe('noopener noreferrer');
    expect(tosLink.className).toContain('login-doc-row');
    expect(aupLink.getAttribute('href')).toBe('https://example.com/legal/aup');
    expect(privacyLink.getAttribute('href')).toBe('https://example.com/legal/privacy');

    const agreeButton = screen.getByRole<HTMLButtonElement>('button', { name: 'Agree & create account' });
    const cancelButton = screen.getByRole('button', { name: 'Cancel' });
    expect(agreeButton.disabled).toBe(false);
    expect(tosLink.compareDocumentPosition(agreeButton) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(agreeButton.compareDocumentPosition(cancelButton) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();

    await user.click(agreeButton);

    await waitFor(() => {
      expect(mocks.completeSignup).toHaveBeenCalledWith({
        displayName: '',
        tenantDisplayName: '',
        locale: 'en-US',
        acceptedAgreements: [
          { type: 'terms_of_service', version: '2026-12-01' },
          { type: 'acceptable_use_policy', version: '2026-12-01' },
          { type: 'privacy_policy', version: '2026-12-01' },
        ],
      });
    });

    expect(await screen.findByTestId('notifications-route')).toBeTruthy();
    expect(getActiveTenantId()).toBe('tenant_new_1');
    expect(queryClient.getQueryData(portalQueryKeys.me)).toBeUndefined();
    expect(queryClient.getQueryData(portalQueryKeys.myTenants)).toBeUndefined();
    expect(queryClient.getQueryData(portalQueryKeys.siteMeta)).toEqual({ edition: 'oss' });
    expect(invalidateSpy).not.toHaveBeenCalledWith({ queryKey: portalQueryKeys.siteMeta });
  });

  it('displays invited tenant context in tenant-invite mode and submits empty display names', async () => {
    const user = userEvent.setup();
    mocks.getPendingSignup.mockResolvedValue({
      pendingSignup: makePendingSignup({
        tenantMode: SignupTenantMode.JOIN_INVITED_TENANT,
        invitedTenantName: 'Acme Engineering',
        invitedRole: 'MEMBER',
        suggestedTenantName: 'Ignored Tenant',
        returnTo: '/',
      }),
    });
    mocks.completeSignup.mockResolvedValue({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTenantId: 'tenant_inv_1',
      returnTo: '/',
    });

    renderSignupComplete();

    expect(await screen.findByText('Joining team')).toBeTruthy();
    expect(mocks.getSiteMeta).toHaveBeenCalledTimes(1);
    expect(screen.getByText('Acme Engineering (Member)')).toBeTruthy();
    expect(screen.queryByRole('textbox')).toBeNull();

    await user.click(screen.getByRole('button', { name: 'Agree & create account' }));

    await waitFor(() => {
      expect(mocks.completeSignup).toHaveBeenCalledWith(
        expect.objectContaining({
          displayName: '',
          tenantDisplayName: '',
        }),
      );
    });
    expect(await screen.findByTestId('home-route')).toBeTruthy();
  });

  it('invalidates siteMeta on single-tenant bootstrap completion without requiring extra fields', async () => {
    const user = userEvent.setup();
    mocks.getPendingSignup.mockResolvedValue({
      pendingSignup: makePendingSignup({
        tenantMode: SignupTenantMode.BOOTSTRAP_INSTANCE,
        suggestedTenantName: 'Main Tenant',
        requiredLegalDocuments: [],
        returnTo: '/',
      }),
    });
    mocks.completeSignup.mockResolvedValue({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTenantId: 'tenant_boot',
      returnTo: '/',
    });

    const { invalidateSpy } = renderSignupComplete();

    expect(await screen.findByText('alice@example.com')).toBeTruthy();
    expect(screen.queryByRole('textbox')).toBeNull();
    expect(screen.queryByRole('checkbox')).toBeNull();

    const submitButton = screen.getByRole<HTMLButtonElement>('button', { name: 'Create account' });
    expect(submitButton.disabled).toBe(false);

    await user.click(submitButton);

    await waitFor(() => {
      expect(mocks.completeSignup).toHaveBeenCalledWith(
        expect.objectContaining({
          displayName: '',
          tenantDisplayName: '',
          acceptedAgreements: [],
        }),
      );
    });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: portalQueryKeys.siteMeta });
    expect(await screen.findByTestId('home-route')).toBeTruthy();
  });

  it('supports zero-required-agreements confirmation mode cleanly without legal list', async () => {
    const user = userEvent.setup();
    mocks.getPendingSignup.mockResolvedValue({
      pendingSignup: makePendingSignup({
        requiredLegalDocuments: [],
        returnTo: '/',
      }),
    });
    mocks.completeSignup.mockResolvedValue({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTenantId: 'tenant_1',
      returnTo: '/',
    });

    const { container } = renderSignupComplete();

    expect(await screen.findByText('alice@example.com')).toBeTruthy();
    expect(container.querySelector('.login-doc-list')).toBeNull();
    expect(screen.queryByRole('checkbox')).toBeNull();
    expect(screen.getByRole('button', { name: 'Cancel' })).toBeTruthy();

    const submitButton = screen.getByRole<HTMLButtonElement>('button', { name: 'Create account' });
    expect(submitButton.disabled).toBe(false);
    await user.click(submitButton);

    await waitFor(() => {
      expect(mocks.completeSignup).toHaveBeenCalledWith(
        expect.objectContaining({
          acceptedAgreements: [],
        }),
      );
    });
    expect(await screen.findByTestId('home-route')).toBeTruthy();
  });

  it('renders expired-ticket recovery state when GetPendingSignup returns iam.signup_ticket_invalid', async () => {
    const user = userEvent.setup();
    mocks.getPendingSignup.mockRejectedValue(
      makeApiError({
        code: SIGNUP_TICKET_INVALID_CODE,
        kind: 'permission_denied',
        status: 403,
        message: 'signup ticket expired',
      }),
    );

    renderSignupComplete({ initialEntry: '/signup/complete?return_to=%2Fnotifications' });

    expect(await screen.findByText(/Your signup session has expired/)).toBeTruthy();

    await user.click(screen.getByRole('button', { name: 'Back to sign in' }));
    const loginEcho = await screen.findByTestId('login-route');
    expect(loginEcho.textContent).toBe('/login?return_to=%2Fnotifications');
  });

  it('renders retry recovery state on transient network failure and hydrates on retry', async () => {
    const user = userEvent.setup();
    mocks.getPendingSignup
      .mockRejectedValueOnce(
        makeApiError({
          code: 'client.network_error',
          kind: 'network',
          status: 0,
          message: 'offline',
        }),
      )
      .mockResolvedValueOnce({
        pendingSignup: makePendingSignup(),
      });

    renderSignupComplete();

    expect(await screen.findByText(/Unable to load signup details/)).toBeTruthy();
    await user.click(screen.getByRole('button', { name: 'Retry' }));
    expect(await screen.findByText('alice@example.com')).toBeTruthy();
  });

  it('cancels pending signup via CancelPendingSignup and navigates to /login even if already expired', async () => {
    const user = userEvent.setup();
    mocks.getPendingSignup.mockResolvedValue({
      pendingSignup: makePendingSignup(),
    });
    mocks.cancelPendingSignup.mockRejectedValue(
      makeApiError({
        code: SIGNUP_TICKET_INVALID_CODE,
        kind: 'permission_denied',
        status: 403,
        message: 'already expired',
      }),
    );

    renderSignupComplete();

    await user.click(await screen.findByRole('button', { name: 'Cancel' }));

    await waitFor(() => {
      expect(mocks.cancelPendingSignup).toHaveBeenCalledTimes(1);
    });
    expect(await screen.findByTestId('login-route')).toBeTruthy();
  });

  it('recovers from stale legal document versions by refetching docs in-place', async () => {
    const user = userEvent.setup();
    mocks.getPendingSignup
      .mockResolvedValueOnce({
        pendingSignup: makePendingSignup({
          requiredLegalDocuments: [
            makeLegalDoc('terms_of_service', '2026-12-01', 'https://example.com/legal/terms-v1'),
          ],
        }),
      })
      .mockResolvedValueOnce({
        pendingSignup: makePendingSignup({
          requiredLegalDocuments: [
            makeLegalDoc('terms_of_service', '2026-12-15', 'https://example.com/legal/terms-v2'),
          ],
        }),
      });

    mocks.completeSignup
      .mockRejectedValueOnce(
        makeApiError({
          code: LEGAL_ACCEPTANCE_REQUIRED_CODE,
          kind: 'invalid_input',
          status: 400,
          message: 'updated terms required',
        }),
      )
      .mockResolvedValueOnce({
        outcome: AuthOutcome.AUTHENTICATED,
        activeTenantId: 'tenant_updated',
        returnTo: '/notifications',
      });

    renderSignupComplete();

    await user.click(await screen.findByRole('button', { name: 'Agree & create account' }));

    expect(await screen.findByText(/The required documents have been updated/)).toBeTruthy();
    await waitFor(() => {
      expect(screen.getByRole('link', { name: 'Terms of Service' }).getAttribute('href')).toBe(
        'https://example.com/legal/terms-v2',
      );
    });

    await user.click(screen.getByRole('button', { name: 'Agree & create account' }));

    await waitFor(() => {
      expect(mocks.completeSignup).toHaveBeenLastCalledWith(
        expect.objectContaining({
          displayName: '',
          tenantDisplayName: '',
          acceptedAgreements: [{ type: 'terms_of_service', version: '2026-12-15' }],
        }),
      );
    });
    expect(await screen.findByTestId('notifications-route')).toBeTruthy();
  });

  it('surfaces localized invalid_input notice without leaking raw backend English', async () => {
    const user = userEvent.setup();
    mocks.getPendingSignup.mockResolvedValue({
      pendingSignup: makePendingSignup({ requiredLegalDocuments: [] }),
    });
    mocks.completeSignup.mockRejectedValueOnce(
      makeApiError({
        code: 'iam.invalid_input',
        kind: 'invalid_input',
        status: 400,
        message: 'raw backend English validation failed',
        fieldViolations: [
          {
            field: 'locale',
            code: 'invalid_format',
            description: 'raw backend English description',
            params: {},
          },
        ],
      }),
    );

    renderSignupComplete();

    await user.click(await screen.findByRole('button', { name: 'Create account' }));
    expect(await screen.findByText(/Invalid format/)).toBeTruthy();
    expect(screen.queryByText(/raw backend English/)).toBeNull();
  });

  it('transitions to terminal error state on concurrent signup (iam.email_taken) and admission denial without leaking raw backend English', async () => {
    const user = userEvent.setup();
    mocks.getPendingSignup.mockResolvedValue({
      pendingSignup: makePendingSignup({ requiredLegalDocuments: [] }),
    });
    mocks.completeSignup.mockRejectedValueOnce(
      makeApiError({
        code: EMAIL_TAKEN_CODE,
        kind: 'conflict',
        status: 409,
        message: 'email already registered',
      }),
    );

    renderSignupComplete();
    await user.click(await screen.findByRole('button', { name: 'Create account' }));
    expect(await screen.findByText(/An account with this email already exists/)).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Back to sign in' })).toBeTruthy();

    cleanup();

    mocks.completeSignup.mockRejectedValueOnce(
      makeApiError({
        code: ADMISSION_DENIED_CODE,
        kind: 'permission_denied',
        status: 403,
        message: 'RAW_BACKEND_ADMISSION_DETAIL_NEVER_SHOWN',
      }),
    );

    renderSignupComplete();
    await user.click(await screen.findByRole('button', { name: 'Create account' }));
    expect(await screen.findByText('Registration is not permitted under the current site policy.')).toBeTruthy();
    expect(screen.queryByText(/RAW_BACKEND_ADMISSION_DETAIL_NEVER_SHOWN/)).toBeNull();
    expect(screen.getByRole('button', { name: 'Back to sign in' })).toBeTruthy();
  });

  it('sanitizes unsafe return_to values and neutralizes unsafe javascript: legal document URLs', async () => {
    const user = userEvent.setup();
    mocks.getPendingSignup.mockResolvedValue({
      pendingSignup: makePendingSignup({
        returnTo: 'https://evil.example/phish',
        requiredLegalDocuments: [
          makeLegalDoc('terms_of_service', '2026-12-01', 'javascript:alert(1)'),
          makeLegalDoc('community_guidelines', '2026-12-01', 'https://example.com/guidelines'),
        ],
      }),
    });
    mocks.completeSignup.mockResolvedValue({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTenantId: 'tenant_safe',
      returnTo: 'https://evil.example/phish',
    });

    renderSignupComplete({ initialEntry: '/signup/complete?return_to=%2Fsignup%2Fcomplete' });

    expect(await screen.findByText('Terms of Service')).toBeTruthy();
    expect(screen.queryByRole('link', { name: 'Terms of Service' })).toBeNull();
    expect(screen.getByRole('link', { name: 'Community Guidelines' }).getAttribute('href')).toBe(
      'https://example.com/guidelines',
    );

    await user.click(screen.getByRole('button', { name: 'Agree & create account' }));

    expect(await screen.findByTestId('home-route')).toBeTruthy();
  });

  it.each(['zh-CN', 'ja-JP'] as const)(
    'renders localized structured legal document list and button-bound lead in %s',
    async (targetLocale) => {
      mocks.getPendingSignup.mockResolvedValue({
        pendingSignup: makePendingSignup(),
      });

      setActiveLocale(targetLocale);
      const resolved: PortalMessages = getMessages(targetLocale);
      renderSignupComplete();

      expect(await screen.findByText('alice@example.com')).toBeTruthy();
      expect(screen.getByRole('heading', { level: 1, name: resolved.auth_signupCompleteTitle() })).toBeTruthy();
      expect(screen.getByText(resolved.auth_signupConsentListLead())).toBeTruthy();
      expect(screen.getByRole('link', { name: resolved.auth_legalDocTypes_terms_of_service() })).toBeTruthy();
      expect(screen.getByRole('link', { name: resolved.auth_legalDocTypes_acceptable_use_policy() })).toBeTruthy();
      expect(screen.getByRole('link', { name: resolved.auth_legalDocTypes_privacy_policy() })).toBeTruthy();
      expect(screen.getByRole('button', { name: resolved.auth_signupConsentAgreeSubmit() })).toBeTruthy();
    },
  );

  it('keeps dynamic user email and invited tenant names masked while unmasking static AuthShell chrome', async () => {
    mocks.getPendingSignup.mockResolvedValue({
      pendingSignup: makePendingSignup({
        email: 'private-invitee@example.com',
        tenantMode: SignupTenantMode.JOIN_INVITED_TENANT,
        invitedTenantName: 'Secret Holdings Inc',
        invitedRole: 'ADMIN',
      }),
    });

    renderSignupComplete();

    const emailValue = await screen.findByText('private-invitee@example.com');
    const tenantMentions = screen.getAllByText(/Secret Holdings Inc/);
    const heading = screen.getByRole('heading', { level: 1 });
    const submitButton = screen.getByRole('button', { name: 'Agree & create account' });
    const leadText = screen.getByText('By clicking "Agree & create account", you agree to:');

    expect(heading.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(submitButton.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(leadText.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(emailValue.closest('[data-sentry-unmask]')).toBeNull();
    expect(tenantMentions.length).toBeGreaterThanOrEqual(1);
    for (const el of tenantMentions) {
      expect(el.closest('[data-sentry-unmask]')).toBeNull();
    }
  });

  it('redirects to /login?outcome=INVITE_REQUIRED when CompleteSignup admission tightens and exposes language switcher', async () => {
    const user = userEvent.setup();
    mocks.getPendingSignup.mockResolvedValue({
      pendingSignup: makePendingSignup({ requiredLegalDocuments: [] }),
    });
    mocks.completeSignup.mockResolvedValue({
      outcome: AuthOutcome.INVITE_REQUIRED,
    });

    renderSignupComplete();

    expect(await screen.findByText('alice@example.com')).toBeTruthy();
    expect(screen.getByRole('combobox', { name: 'Display language' })).toBeTruthy();

    await user.click(screen.getByRole('button', { name: 'Create account' }));

    const loginEcho = await screen.findByTestId('login-route');
    expect(loginEcho.textContent).toBe('/login?outcome=INVITE_REQUIRED&return_to=%2Fnotifications');
  });

  it('surfaces tenant invitation expiry on CompleteSignup as an invitation error rather than an expired signup ticket', async () => {
    const user = userEvent.setup();
    mocks.getPendingSignup.mockResolvedValue({
      pendingSignup: makePendingSignup({
        tenantMode: SignupTenantMode.JOIN_INVITED_TENANT,
        invitedTenantName: 'Acme Corp',
        invitedRole: 'MEMBER',
        requiredLegalDocuments: [],
      }),
    });
    mocks.completeSignup.mockRejectedValueOnce(
      makeApiError({
        code: TENANT_INVITATION_NOT_FOUND_CODE,
        kind: 'not_found',
        status: 404,
        message: 'tenant invitation not found or no longer eligible',
      }),
    );

    renderSignupComplete();
    await user.click(await screen.findByRole('button', { name: 'Create account' }));

    const alert = await screen.findByRole('alert');
    expect(alert.textContent).toBe(getMessages('en-US').error_code_iam_tenant_invitation_not_found());
    expect(screen.queryByText(/Your signup session has expired/)).toBeNull();
    expect(screen.getByRole('button', { name: 'Back to sign in' })).toBeTruthy();
  });

  it('persists pending OAuth method on signup completion, clears it on cancel, and syncs cross-tab session start', async () => {
    const user = userEvent.setup();
    setPendingOAuthMethod('github');
    mocks.getPendingSignup.mockResolvedValue({
      pendingSignup: makePendingSignup({ requiredLegalDocuments: [], oauthProvider: 'github' }),
    });
    mocks.completeSignup.mockResolvedValueOnce({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTenantId: 'tenant_oauth_1',
      returnTo: '/notifications',
    });

    renderSignupComplete();
    await user.click(await screen.findByRole('button', { name: 'Create account' }));
    expect(await screen.findByTestId('notifications-route')).toBeTruthy();
    expect(readLastAuthMethod()).toBe('oauth_github');
    expect(window.sessionStorage.getItem(PENDING_OAUTH_METHOD_STORAGE_KEY)).toBeNull();
    cleanup();

    // Cancel clears pending OAuth marker without overwriting last-used auth method.
    window.localStorage.clear();
    setPendingOAuthMethod('google');
    mocks.cancelPendingSignup.mockResolvedValueOnce({});
    renderSignupComplete();
    await user.click(await screen.findByRole('button', { name: 'Cancel' }));
    expect(await screen.findByTestId('login-route')).toBeTruthy();
    expect(readLastAuthMethod()).toBeNull();
    expect(window.sessionStorage.getItem(PENDING_OAUTH_METHOD_STORAGE_KEY)).toBeNull();
    cleanup();

    // Cross-tab session_started verifies live session and navigates smoothly.
    mocks.getMe.mockResolvedValueOnce({ user: { id: 'usr_tab_signup', email: 'alice@example.com' } });
    renderSignupComplete({ initialEntry: '/signup/complete?return_to=%2Fnotifications' });
    expect(await screen.findByText('alice@example.com')).toBeTruthy();

    act(() => {
      window.dispatchEvent(
        new StorageEvent('storage', {
          key: PORTAL_LOGIN_STORAGE_KEY,
          newValue: JSON.stringify({
            type: 'session_started',
            eventId: 'evt-signup-sync-1',
            senderId: 'other-tab',
            userId: 'usr_tab_signup',
            at: Date.now(),
          }),
        }),
      );
    });

    expect(await screen.findByTestId('notifications-route')).toBeTruthy();
    expect(mocks.getMe).toHaveBeenCalledTimes(1);
  });

  it('strips /teams/invites/ return_to when returning to login after a dead tenant invitation error', async () => {
    const user = userEvent.setup();
    mocks.getPendingSignup.mockResolvedValue({
      pendingSignup: makePendingSignup({
        tenantMode: SignupTenantMode.JOIN_INVITED_TENANT,
        invitedTenantName: 'Acme Corp',
        invitedRole: 'MEMBER',
        returnTo: '/teams/invites/tok_dead',
        requiredLegalDocuments: [],
      }),
    });
    mocks.completeSignup.mockRejectedValueOnce(
      makeApiError({
        code: TENANT_INVITATION_NOT_FOUND_CODE,
        kind: 'not_found',
        status: 404,
        message: 'tenant invitation not found',
      }),
    );

    renderSignupComplete({ initialEntry: '/signup/complete?return_to=%2Fteams%2Finvites%2Ftok_dead' });
    await user.click(await screen.findByRole('button', { name: 'Create account' }));

    await user.click(await screen.findByRole('button', { name: 'Back to sign in' }));
    const loginEcho = await screen.findByTestId('login-route');
    expect(loginEcho.textContent).toBe('/login');
  });

  it('disables confirm while refetching updated legal documents and keeps it disabled on refetch failure until retry succeeds', async () => {
    const user = userEvent.setup();
    let rejectRefetch!: (err: unknown) => void;
    mocks.getPendingSignup
      .mockResolvedValueOnce({
        pendingSignup: makePendingSignup({
          requiredLegalDocuments: [
            makeLegalDoc('terms_of_service', '2026-12-01', 'https://example.com/legal/terms-v1'),
          ],
        }),
      })
      .mockImplementationOnce(
        () =>
          new Promise((_resolve, reject) => {
            rejectRefetch = reject;
          }),
      )
      .mockResolvedValueOnce({
        pendingSignup: makePendingSignup({
          requiredLegalDocuments: [
            makeLegalDoc('terms_of_service', '2026-12-20', 'https://example.com/legal/terms-v2'),
          ],
        }),
      });
    mocks.completeSignup
      .mockRejectedValueOnce(
        makeApiError({
          code: LEGAL_ACCEPTANCE_REQUIRED_CODE,
          kind: 'invalid_input',
          status: 400,
          message: 'updated terms required',
        }),
      )
      .mockResolvedValueOnce({
        outcome: AuthOutcome.AUTHENTICATED,
        activeTenantId: 'tenant_v2',
        returnTo: '/notifications',
      });

    renderSignupComplete();
    await user.click(await screen.findByRole('button', { name: 'Agree & create account' }));

    expect(await screen.findByText(/The required documents have been updated/)).toBeTruthy();
    await waitFor(() => {
      expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Agree & create account' }).disabled).toBe(true);
    });

    rejectRefetch(
      makeApiError({
        code: 'client.network_error',
        kind: 'network',
        status: 0,
        retryable: true,
        message: 'offline',
      }),
    );

    const retryBtn = await screen.findByRole('button', { name: 'Retry' });
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Agree & create account' }).disabled).toBe(true);

    await user.click(retryBtn);
    await waitFor(() => {
      expect(screen.getByRole('link', { name: 'Terms of Service' }).getAttribute('href')).toBe(
        'https://example.com/legal/terms-v2',
      );
      expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Agree & create account' }).disabled).toBe(false);
    });

    await user.click(screen.getByRole('button', { name: 'Agree & create account' }));
    expect(await screen.findByTestId('notifications-route')).toBeTruthy();
  });

  it('handles iam.initial_setup_already_done as a terminal notice and invalidates siteMeta', async () => {
    const user = userEvent.setup();
    mocks.getPendingSignup.mockResolvedValue({
      pendingSignup: makePendingSignup({
        tenantMode: SignupTenantMode.BOOTSTRAP_INSTANCE,
        requiredLegalDocuments: [],
      }),
    });
    mocks.completeSignup.mockRejectedValueOnce(
      makeApiError({
        code: INITIAL_SETUP_ALREADY_DONE_CODE,
        kind: 'failed_precondition',
        status: 409,
        message: 'initial setup already done',
      }),
    );

    const { invalidateSpy } = renderSignupComplete();
    await user.click(await screen.findByRole('button', { name: 'Create account' }));

    expect(await screen.findByRole('button', { name: 'Back to sign in' })).toBeTruthy();
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: portalQueryKeys.siteMeta });
  });
});
