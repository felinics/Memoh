import { create } from '@bufbuild/protobuf';
import {
  AuthOutcome,
  LegalDocumentSchema,
  MemohApiError,
  PendingSignupSchema,
  SignupWorkspaceMode,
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
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  ADMISSION_DENIED_CODE,
  EMAIL_TAKEN_CODE,
  LEGAL_ACCEPTANCE_REQUIRED_CODE,
  SIGNUP_TICKET_INVALID_CODE,
} from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { getMessages, setActiveLocale, type PortalMessages } from '#shared/i18n';
import { clearPendingSignupReturnTo, setPendingSignupReturnTo } from '#shared/session/signupSession';
import { getActiveTeamId, setActiveTeamId } from '#shared/session/teamStore';
import { SignupCompletePage } from './SignupCompletePage';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  getPendingSignup: vi.fn<() => Promise<unknown>>(),
  completeSignup: vi.fn<(req: unknown) => Promise<unknown>>(),
  cancelPendingSignup: vi.fn<() => Promise<unknown>>(),
}));

vi.mock('#shared/api/clients', () => ({
  siteClient: {
    getSiteMeta: mocks.getSiteMeta,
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
    suggestedTeamName: 'Personal',
    workspaceMode: SignupWorkspaceMode.CREATE_PERSONAL,
    invitedTeamName: '',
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
    setActiveLocale('en-US');
    clearPendingSignupReturnTo();
    setActiveTeamId(null);
    vi.clearAllMocks();
    mocks.getSiteMeta.mockResolvedValue({ edition: 'oss' });
  });

  afterEach(() => {
    clearPendingSignupReturnTo();
    setActiveTeamId(null);
    cleanup();
  });

  it('completes OAuth new-team signup with explicit Clickwrap links and navigates to return_to', async () => {
    const user = userEvent.setup();
    mocks.getPendingSignup.mockResolvedValue({
      pendingSignup: makePendingSignup(),
    });
    mocks.completeSignup.mockResolvedValue({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTeamId: 'team_new_1',
      returnTo: '/notifications',
    });

    const { queryClient, invalidateSpy } = renderSignupComplete();
    queryClient.setQueryData(portalQueryKeys.siteMeta, { edition: 'oss' });
    queryClient.setQueryData(portalQueryKeys.me, { user: { id: 'stale_user' } });
    queryClient.setQueryData(portalQueryKeys.myTeams, { items: [{ team: { id: 'stale_team' } }] });

    expect(await screen.findByText('alice@example.com')).toBeTruthy();
    expect(mocks.getSiteMeta).not.toHaveBeenCalled();
    expect(screen.getByText('Verified')).toBeTruthy();

    const displayNameInput = screen.getByLabelText<HTMLInputElement>('Display name');
    const teamNameInput = screen.getByLabelText<HTMLInputElement>('Workspace name');
    expect(displayNameInput.value).toBe('Alice Chen');
    expect(teamNameInput.value).toBe('Personal');

    const checkbox = screen.getByRole('checkbox', { name: /Terms of Service/i });
    const submitButton = screen.getByRole<HTMLButtonElement>('button', { name: 'Create account' });
    expect(checkbox.getAttribute('aria-checked')).toBe('false');
    expect(submitButton.disabled).toBe(true);

    const tosLink = screen.getByRole('link', { name: 'Terms of Service' });
    const aupLink = screen.getByRole('link', { name: 'Acceptable Use Policy' });
    const privacyLink = screen.getByRole('link', { name: 'Privacy Policy' });
    expect(tosLink.getAttribute('href')).toBe('https://example.com/legal/terms');
    expect(tosLink.getAttribute('target')).toBe('_blank');
    expect(tosLink.getAttribute('rel')).toBe('noopener noreferrer');
    expect(aupLink.getAttribute('href')).toBe('https://example.com/legal/aup');
    expect(privacyLink.getAttribute('href')).toBe('https://example.com/legal/privacy');

    // Opening a legal link must never toggle consent.
    tosLink.addEventListener('click', (event) => event.preventDefault(), { once: true });
    fireEvent.click(tosLink);
    expect(checkbox.getAttribute('aria-checked')).toBe('false');
    expect(submitButton.disabled).toBe(true);

    await user.clear(displayNameInput);
    await user.type(displayNameInput, 'Alice Rivera');
    await user.clear(teamNameInput);
    await user.type(teamNameInput, 'Acme Lab');

    await user.click(checkbox);
    expect(checkbox.getAttribute('aria-checked')).toBe('true');
    expect(submitButton.disabled).toBe(false);

    await user.click(submitButton);

    await waitFor(() => {
      expect(mocks.completeSignup).toHaveBeenCalledWith({
        displayName: 'Alice Rivera',
        teamDisplayName: 'Acme Lab',
        locale: 'en-US',
        acceptedAgreements: [
          { type: 'terms_of_service', version: '2026-12-01' },
          { type: 'acceptable_use_policy', version: '2026-12-01' },
          { type: 'privacy_policy', version: '2026-12-01' },
        ],
      });
    });

    expect(await screen.findByTestId('notifications-route')).toBeTruthy();
    expect(getActiveTeamId()).toBe('team_new_1');
    expect(queryClient.getQueryData(portalQueryKeys.me)).toBeUndefined();
    expect(queryClient.getQueryData(portalQueryKeys.myTeams)).toBeUndefined();
    expect(queryClient.getQueryData(portalQueryKeys.siteMeta)).toEqual({ edition: 'oss' });
    expect(invalidateSpy).not.toHaveBeenCalledWith({ queryKey: portalQueryKeys.siteMeta });
  });

  it('hides workspace name input in team-invite mode and displays invited team context', async () => {
    const user = userEvent.setup();
    mocks.getPendingSignup.mockResolvedValue({
      pendingSignup: makePendingSignup({
        workspaceMode: SignupWorkspaceMode.JOIN_INVITED_TEAM,
        invitedTeamName: 'Acme Engineering',
        invitedRole: 'MEMBER',
        suggestedTeamName: 'Ignored Team',
        returnTo: '/',
      }),
    });
    mocks.completeSignup.mockResolvedValue({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTeamId: 'team_inv_1',
      returnTo: '/',
    });

    renderSignupComplete();

    expect(await screen.findByText('Joining workspace')).toBeTruthy();
    expect(mocks.getSiteMeta).toHaveBeenCalledTimes(1);
    expect(screen.getByText('Acme Engineering · Member')).toBeTruthy();
    expect(screen.queryByLabelText('Workspace name')).toBeNull();

    await user.click(screen.getByRole('checkbox'));
    await user.click(screen.getByRole('button', { name: 'Create account' }));

    await waitFor(() => {
      expect(mocks.completeSignup).toHaveBeenCalledWith(
        expect.objectContaining({
          teamDisplayName: '',
        }),
      );
    });
    expect(await screen.findByTestId('home-route')).toBeTruthy();
  });

  it('hides workspace name input in single-tenant join-default-team mode', async () => {
    const user = userEvent.setup();
    mocks.getPendingSignup.mockResolvedValue({
      pendingSignup: makePendingSignup({
        workspaceMode: SignupWorkspaceMode.JOIN_DEFAULT_TEAM,
        suggestedTeamName: '',
        returnTo: '/',
      }),
    });
    mocks.completeSignup.mockResolvedValue({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTeamId: 'team_default',
      returnTo: '/',
    });

    renderSignupComplete();

    expect(await screen.findByLabelText('Display name')).toBeTruthy();
    expect(screen.queryByLabelText('Workspace name')).toBeNull();

    await user.click(screen.getByRole('checkbox'));
    await user.click(screen.getByRole('button', { name: 'Create account' }));

    await waitFor(() => {
      expect(mocks.completeSignup).toHaveBeenCalledWith(
        expect.objectContaining({
          teamDisplayName: '',
        }),
      );
    });
    expect(await screen.findByTestId('home-route')).toBeTruthy();
  });

  it('shows workspace name input and invalidates siteMeta on single-tenant bootstrap completion', async () => {
    const user = userEvent.setup();
    mocks.getPendingSignup.mockResolvedValue({
      pendingSignup: makePendingSignup({
        workspaceMode: SignupWorkspaceMode.BOOTSTRAP_INSTANCE,
        suggestedTeamName: 'Main Workspace',
        requiredLegalDocuments: [],
        returnTo: '/',
      }),
    });
    mocks.completeSignup.mockResolvedValue({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTeamId: 'team_boot',
      returnTo: '/',
    });

    const { invalidateSpy } = renderSignupComplete();

    const teamInput = await screen.findByLabelText<HTMLInputElement>('Workspace name');
    expect(teamInput.value).toBe('Main Workspace');
    expect(screen.queryByRole('checkbox')).toBeNull();

    const submitButton = screen.getByRole<HTMLButtonElement>('button', { name: 'Create account' });
    expect(submitButton.disabled).toBe(false);

    await user.click(submitButton);

    await waitFor(() => {
      expect(mocks.completeSignup).toHaveBeenCalledWith(
        expect.objectContaining({
          teamDisplayName: 'Main Workspace',
          acceptedAgreements: [],
        }),
      );
    });
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: portalQueryKeys.siteMeta });
    expect(await screen.findByTestId('home-route')).toBeTruthy();
  });

  it('supports zero-required-agreements confirmation mode without rendering a checkbox', async () => {
    const user = userEvent.setup();
    mocks.getPendingSignup.mockResolvedValue({
      pendingSignup: makePendingSignup({
        requiredLegalDocuments: [],
        returnTo: '/',
      }),
    });
    mocks.completeSignup.mockResolvedValue({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTeamId: 'team_1',
      returnTo: '/',
    });

    renderSignupComplete();

    expect(await screen.findByText('alice@example.com')).toBeTruthy();
    expect(screen.getByText('Review your details before creating your account.')).toBeTruthy();
    expect(screen.queryByRole('checkbox')).toBeNull();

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
    expect(screen.queryByLabelText('Display name')).toBeNull();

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

    await user.click(await screen.findByRole('button', { name: 'Cancel and return to sign in' }));

    await waitFor(() => {
      expect(mocks.cancelPendingSignup).toHaveBeenCalledTimes(1);
    });
    expect(await screen.findByTestId('login-route')).toBeTruthy();
  });

  it('recovers from stale legal document versions by unchecking consent, refetching docs, and preserving user edits', async () => {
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
        activeTeamId: 'team_updated',
        returnTo: '/notifications',
      });

    renderSignupComplete();

    const displayNameInput = await screen.findByLabelText<HTMLInputElement>('Display name');
    const teamNameInput = screen.getByLabelText<HTMLInputElement>('Workspace name');
    await user.clear(displayNameInput);
    await user.type(displayNameInput, 'Edited Alice');
    await user.clear(teamNameInput);
    await user.type(teamNameInput, 'Edited Workspace');

    await user.click(screen.getByRole('checkbox'));
    await user.click(screen.getByRole('button', { name: 'Create account' }));

    expect(await screen.findByText(/The required documents have been updated/)).toBeTruthy();
    await waitFor(() => {
      expect(screen.getByRole('link', { name: 'Terms of Service' }).getAttribute('href')).toBe(
        'https://example.com/legal/terms-v2',
      );
    });

    // User's edits are preserved while consent is reset to unchecked.
    expect(screen.getByLabelText<HTMLInputElement>('Display name').value).toBe('Edited Alice');
    expect(screen.getByLabelText<HTMLInputElement>('Workspace name').value).toBe('Edited Workspace');
    const refreshedCheckbox = screen.getByRole('checkbox');
    expect(refreshedCheckbox.getAttribute('aria-checked')).toBe('false');
    expect(screen.getByRole<HTMLButtonElement>('button', { name: 'Create account' }).disabled).toBe(true);

    await user.click(refreshedCheckbox);
    await user.click(screen.getByRole('button', { name: 'Create account' }));

    await waitFor(() => {
      expect(mocks.completeSignup).toHaveBeenLastCalledWith(
        expect.objectContaining({
          displayName: 'Edited Alice',
          teamDisplayName: 'Edited Workspace',
          acceptedAgreements: [{ type: 'terms_of_service', version: '2026-12-15' }],
        }),
      );
    });
    expect(await screen.findByTestId('notifications-route')).toBeTruthy();
  });

  it('keeps form editable on invalid_input field violation with localized inline error so user can correct and resubmit', async () => {
    const user = userEvent.setup();
    mocks.getPendingSignup.mockResolvedValue({
      pendingSignup: makePendingSignup({ requiredLegalDocuments: [] }),
    });
    mocks.completeSignup
      .mockRejectedValueOnce(
        makeApiError({
          code: 'iam.invalid_input',
          kind: 'invalid_input',
          status: 400,
          message: 'raw backend English validation failed',
          fieldViolations: [
            {
              field: 'display_name',
              code: 'max_length',
              description: 'raw backend English description',
              params: { max: '120' },
            },
          ],
        }),
      )
      .mockResolvedValueOnce({
        outcome: AuthOutcome.AUTHENTICATED,
        activeTeamId: 'team_ok',
        returnTo: '/',
      });

    renderSignupComplete();

    await user.click(await screen.findByRole('button', { name: 'Create account' }));
    expect(await screen.findByText('Must be at most 120 characters.')).toBeTruthy();
    expect(screen.queryByText(/raw backend English/)).toBeNull();

    const displayNameInput = screen.getByLabelText('Display name');
    await user.clear(displayNameInput);
    await user.type(displayNameInput, 'Alice');
    await user.click(screen.getByRole('button', { name: 'Create account' }));

    expect(await screen.findByTestId('home-route')).toBeTruthy();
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
    setPendingSignupReturnTo('/signup/complete');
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
      activeTeamId: 'team_safe',
      returnTo: 'https://evil.example/phish',
    });

    renderSignupComplete();

    // Unsafe URL degrades to non-link span while safe custom document type renders humanized link.
    expect(await screen.findByText('Terms of Service')).toBeTruthy();
    expect(screen.queryByRole('link', { name: 'Terms of Service' })).toBeNull();
    expect(screen.getByRole('link', { name: 'Community Guidelines' }).getAttribute('href')).toBe(
      'https://example.com/guidelines',
    );

    await user.click(screen.getByRole('checkbox'));
    await user.click(screen.getByRole('button', { name: 'Create account' }));

    expect(await screen.findByTestId('home-route')).toBeTruthy();
  });

  it.each(['zh-CN', 'ja-JP'] as const)(
    'renders localized consent phrasing and document names in %s',
    async (targetLocale) => {
      mocks.getPendingSignup.mockResolvedValue({
        pendingSignup: makePendingSignup(),
      });

      setActiveLocale(targetLocale);
      const resolved: PortalMessages = getMessages(targetLocale);
      renderSignupComplete();

      expect(await screen.findByText('alice@example.com')).toBeTruthy();
      expect(screen.getByRole('heading', { name: resolved.auth_signupCompleteTitle() })).toBeTruthy();
      expect(screen.getByRole('link', { name: resolved.auth_legalDocTypes_terms_of_service() })).toBeTruthy();
      expect(screen.getByRole('link', { name: resolved.auth_legalDocTypes_acceptable_use_policy() })).toBeTruthy();
      expect(screen.getByRole('link', { name: resolved.auth_legalDocTypes_privacy_policy() })).toBeTruthy();

      const checkbox = screen.getByRole('checkbox');
      const labelledBy = checkbox.getAttribute('aria-labelledby');
      expect(labelledBy).toBeTruthy();
      const labelEl = labelledBy ? document.getElementById(labelledBy) : null;
      const sentinel = '__SENTINEL__';
      const template = resolved.auth_signupConsentTemplate({ documents: sentinel });
      const [expectedBefore = '', expectedAfter = ''] = template.split(sentinel);
      expect(labelEl?.textContent?.startsWith(expectedBefore)).toBe(true);
      expect(labelEl?.textContent?.endsWith(expectedAfter)).toBe(true);
    },
  );

  it('keeps dynamic user email and invited team names masked while unmasking static signup chrome', async () => {
    mocks.getPendingSignup.mockResolvedValue({
      pendingSignup: makePendingSignup({
        email: 'private-invitee@example.com',
        workspaceMode: SignupWorkspaceMode.JOIN_INVITED_TEAM,
        invitedTeamName: 'Secret Holdings Inc',
        invitedRole: 'ADMIN',
      }),
    });

    renderSignupComplete();

    const emailValue = await screen.findByText('private-invitee@example.com');
    const teamMentions = screen.getAllByText(/Secret Holdings Inc/);
    const heading = screen.getByRole('heading', { level: 1 });
    const submitButton = screen.getByRole('button', { name: 'Create account' });
    const verifiedBadge = screen.getByText('Verified');

    expect(heading.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(submitButton.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(verifiedBadge.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(emailValue.closest('[data-sentry-unmask]')).toBeNull();
    expect(teamMentions.length).toBeGreaterThanOrEqual(2);
    for (const el of teamMentions) {
      expect(el.closest('[data-sentry-unmask]')).toBeNull();
    }
  });
});
