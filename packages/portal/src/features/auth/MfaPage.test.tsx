import { AuthOutcome, MemohApiError } from '@memoh/api-sdk';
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
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { setActiveLocale } from '#shared/i18n';
import { clearPendingMfaChallenge, setPendingMfaChallenge } from '#shared/session/mfaSession';
import { MfaPage } from './MfaPage';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  verifyMFAChallenge: vi.fn<(req: unknown) => Promise<unknown>>(),
  beginPasskeyMFAChallenge: vi.fn<(req: unknown) => Promise<unknown>>(),
  finishPasskeyMFAChallenge: vi.fn<(req: unknown) => Promise<unknown>>(),
  supportsWebAuthn: vi.fn<() => boolean>(),
  performPasskeyAssertion: vi.fn<(optionsJson: string) => Promise<string>>(),
}));

vi.mock('#shared/api/clients', () => ({
  siteClient: {
    getSiteMeta: mocks.getSiteMeta,
  },
  authClient: {
    verifyMFAChallenge: mocks.verifyMFAChallenge,
    beginPasskeyMFAChallenge: mocks.beginPasskeyMFAChallenge,
    finishPasskeyMFAChallenge: mocks.finishPasskeyMFAChallenge,
  },
}));

vi.mock('#shared/lib/webauthn', () => ({
  supportsWebAuthn: mocks.supportsWebAuthn,
  performPasskeyAssertion: mocks.performPasskeyAssertion,
}));

function HomeEcho() {
  const location = useLocation();
  const full = `${location.pathname}${location.searchStr}${location.hash ? `#${location.hash}` : ''}`;
  return <div data-testid="home-route">{full}</div>;
}

function LoginEcho() {
  const location = useLocation();
  return <div data-testid="login-route">{`${location.pathname}${location.searchStr}`}</div>;
}

function renderMfaPage(initialEntry = '/login/mfa') {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });

  const rootRoute = createRootRoute({
    component: () => <Outlet />,
  });
  const mfaRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/login/mfa',
    component: MfaPage,
  });
  const loginRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/login',
    component: LoginEcho,
  });
  const notificationsRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/notifications',
    component: () => <div data-testid="notifications-route">Notifications</div>,
  });
  const settingsSectionRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/settings/$section',
    component: HomeEcho,
  });
  const homeRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/',
    component: HomeEcho,
  });

  const router = createRouter({
    routeTree: rootRoute.addChildren([mfaRoute, loginRoute, notificationsRoute, settingsSectionRoute, homeRoute]),
    history: createMemoryHistory({
      initialEntries: [initialEntry],
    }),
  });

  return render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
}

describe('MfaPage', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
    clearPendingMfaChallenge();
    vi.clearAllMocks();
    mocks.getSiteMeta.mockResolvedValue({ edition: 'oss' });
    mocks.supportsWebAuthn.mockReturnValue(true);
  });

  afterEach(() => {
    clearPendingMfaChallenge();
    cleanup();
  });

  it('verifies TOTP code using in-memory MFA ticket and navigates to canonical returnTo', async () => {
    const user = userEvent.setup();
    setPendingMfaChallenge({
      ticket: 'mfa_ticket_mem',
      methods: ['totp', 'recovery_code'],
      returnTo: '/settings/account?tab=security',
    });
    mocks.verifyMFAChallenge.mockResolvedValue({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTeamId: 'team_1',
    });

    renderMfaPage('/login/mfa');

    const otpGroup = await screen.findByLabelText('Verification code');
    expect(mocks.getSiteMeta).toHaveBeenCalledTimes(1);
    expect(otpGroup.closest('[data-sentry-block]')).toBeTruthy();
    const otpSlots = within(otpGroup).getAllByRole('textbox');
    expect(otpSlots).toHaveLength(6);
    expect(otpGroup.querySelector('[data-slot="input-otp-separator"]')).toBeTruthy();
    await user.click(otpSlots[0]);
    await user.paste('123456');

    await waitFor(() => {
      expect(mocks.verifyMFAChallenge).toHaveBeenCalledWith({
        mfaTicket: 'mfa_ticket_mem',
        totpCode: '123456',
        recoveryCode: '',
      });
    });
    const home = await screen.findByTestId('home-route');
    expect(home.textContent).toBe('/settings/account?tab=security');
  });

  it('sanitizes unsafe query return_to to / and preserves valid return_to on Back navigation', async () => {
    mocks.verifyMFAChallenge.mockResolvedValue({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTeamId: 'team_1',
    });

    renderMfaPage('/login/mfa?methods=totp&return_to=%2F%2Fevil.example%2Fphish');

    const otpGroup = await screen.findByLabelText('Verification code');
    const otpSlots = within(otpGroup).getAllByRole('textbox');
    const firstSlot = otpSlots[0];
    expect(firstSlot).toBeTruthy();
    if (firstSlot) {
      fireEvent.change(firstSlot, { target: { value: '123456' } });
    }
    fireEvent.click(screen.getByRole('button', { name: 'Verify' }));

    const home = await screen.findByTestId('home-route');
    expect(home.textContent).toBe('/');

    cleanup();
    renderMfaPage('/login/mfa?methods=totp&return_to=%2Fsettings%2Fteam%3Fmodal%3Dinvite');
    fireEvent.click(await screen.findByRole('button', { name: 'Back' }));
    const loginRoute = await screen.findByTestId('login-route');
    expect(loginRoute.textContent).toBe('/login?return_to=%2Fsettings%2Fteam%3Fmodal%3Dinvite');
  });

  it('supports cookie-bound MFA with empty mfaTicket and recovery code toggle', async () => {
    mocks.verifyMFAChallenge.mockResolvedValue({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTeamId: 'team_2',
    });

    renderMfaPage('/login/mfa?methods=totp,recovery_code&return_to=%2Fnotifications');

    fireEvent.click(await screen.findByRole('button', { name: 'Use recovery code instead' }));
    const recoveryInput = screen.getByLabelText('Verification code');
    expect(recoveryInput.closest('[data-sentry-block]')).toBeTruthy();
    fireEvent.change(recoveryInput, { target: { value: 'RECOV-9999' } });
    fireEvent.click(screen.getByRole('button', { name: 'Verify' }));

    await waitFor(() => {
      expect(mocks.verifyMFAChallenge).toHaveBeenCalledWith({
        mfaTicket: '',
        totpCode: '',
        recoveryCode: 'RECOV-9999',
      });
    });
    expect(await screen.findByTestId('notifications-route')).toBeTruthy();
  });

  it('completes Passkey MFA challenge with empty cookie-bound ticket', async () => {
    mocks.beginPasskeyMFAChallenge.mockResolvedValue({
      challengeId: 'pk_chal_1',
      optionsJson: '{"challenge":"abc"}',
    });
    mocks.performPasskeyAssertion.mockResolvedValue('{"id":"cred_1"}');
    mocks.finishPasskeyMFAChallenge.mockResolvedValue({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTeamId: 'team_3',
    });

    renderMfaPage('/login/mfa?methods=passkey,totp');

    fireEvent.click(await screen.findByRole('button', { name: 'Verify with Passkey' }));

    await waitFor(() => {
      expect(mocks.beginPasskeyMFAChallenge).toHaveBeenCalledWith({ mfaTicket: '' });
      expect(mocks.performPasskeyAssertion).toHaveBeenCalledWith('{"challenge":"abc"}');
      expect(mocks.finishPasskeyMFAChallenge).toHaveBeenCalledWith({
        mfaTicket: '',
        challengeId: 'pk_chal_1',
        assertionJson: '{"id":"cred_1"}',
      });
    });
    expect(await screen.findByTestId('home-route')).toBeTruthy();
  });

  it('spins only the Passkey button when Passkey MFA is in flight while disabling the Verify button', async () => {
    let resolveBegin!: (val: unknown) => void;
    mocks.beginPasskeyMFAChallenge.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveBegin = resolve;
        }),
    );

    renderMfaPage('/login/mfa?methods=passkey,totp');

    const passkeyBtn = await screen.findByRole<HTMLButtonElement>('button', { name: 'Verify with Passkey' });
    const verifyBtn = screen.getByRole<HTMLButtonElement>('button', { name: 'Verify' });

    fireEvent.click(passkeyBtn);

    await waitFor(() => {
      expect(passkeyBtn.getAttribute('data-loading')).toBe('true');
      expect(verifyBtn.getAttribute('data-loading')).toBeNull();
      expect(verifyBtn.disabled).toBe(true);
    });

    resolveBegin({ challengeId: 'pk_1', optionsJson: '{}' });
  });

  it('redirects cleanly back to /login with an expired notice when the MFA ticket is rejected as expired', async () => {
    setPendingMfaChallenge({
      ticket: 'mfa_expired_ticket',
      methods: ['passkey', 'totp'],
      returnTo: '/notifications',
    });
    mocks.beginPasskeyMFAChallenge.mockRejectedValueOnce(
      new MemohApiError({
        kind: 'unauthenticated',
        code: 'iam.mfa_invalid',
        status: 401,
        message: 'MFA ticket expired',
        retryable: false,
        retryAfterMs: null,
        requestId: null,
        traceId: null,
        fieldViolations: [],
        metadata: {},
        cause: undefined,
      }),
    );

    renderMfaPage('/login/mfa?return_to=%2Fnotifications');

    fireEvent.click(await screen.findByRole('button', { name: 'Verify with Passkey' }));

    const loginRoute = await screen.findByTestId('login-route');
    expect(loginRoute.textContent).toBe('/login?error=iam.mfa_expired&return_to=%2Fnotifications');
  });

  it('redirects back to /login when verifyMFAChallenge returns an explicit expired-ticket code and tracks directional toggles', async () => {
    mocks.verifyMFAChallenge.mockRejectedValueOnce(
      new MemohApiError({
        kind: 'unauthenticated',
        code: 'iam.totp_not_enabled',
        status: 401,
        message: 'MFA not enabled',
        retryable: false,
        retryAfterMs: null,
        requestId: null,
        traceId: null,
        fieldViolations: [],
        metadata: {},
        cause: undefined,
      }),
    );

    const { container } = renderMfaPage('/login/mfa?methods=totp,recovery_code');

    const toggleBtn = await screen.findByRole('button', { name: 'Use recovery code instead' });
    expect(container.querySelector('.login-flow')?.getAttribute('data-direction')).toBe('initial');

    fireEvent.click(toggleBtn);
    expect(container.querySelector('.login-flow')?.getAttribute('data-direction')).toBe('forward');

    fireEvent.click(screen.getByRole('button', { name: 'Use authenticator code instead' }));
    expect(container.querySelector('.login-flow')?.getAttribute('data-direction')).toBe('back');

    fireEvent.click(screen.getByRole('button', { name: 'Use recovery code instead' }));
    fireEvent.change(screen.getByLabelText('Verification code'), { target: { value: 'RECOV-1111' } });
    fireEvent.click(screen.getByRole('button', { name: 'Verify' }));

    const loginRoute = await screen.findByTestId('login-route');
    expect(loginRoute.textContent).toBe('/login?error=iam.mfa_expired');
  });

  it('renders Passkey-first UI without TOTP inputs for passkey+recovery_code accounts and toggles cleanly to recovery code', async () => {
    mocks.verifyMFAChallenge.mockResolvedValue({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTeamId: 'team_4',
    });

    const { container } = renderMfaPage('/login/mfa?methods=passkey,recovery_code');

    expect(await screen.findByRole('button', { name: 'Verify with Passkey' })).toBeTruthy();
    expect(screen.queryByLabelText('Verification code')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Verify' })).toBeNull();
    expect(container.querySelector('.login-flow')?.getAttribute('data-direction')).toBe('initial');

    // Bottom action row follows Back-left / secondary-right order matching OTP verification.
    const backBtn = screen.getByRole('button', { name: 'Back' });
    const recoveryToggle = screen.getByRole('button', { name: 'Use recovery code instead' });
    expect(Boolean(backBtn.compareDocumentPosition(recoveryToggle) & Node.DOCUMENT_POSITION_FOLLOWING)).toBe(true);
    expect(backBtn.parentElement?.className).toContain('justify-between');

    fireEvent.click(recoveryToggle);
    expect(container.querySelector('.login-flow')?.getAttribute('data-direction')).toBe('forward');
    expect(screen.queryByRole('button', { name: 'Verify with Passkey' })).toBeNull();

    const recoveryInput = screen.getByLabelText<HTMLInputElement>('Verification code');
    expect(recoveryInput.placeholder).toBe('e.g. XXXX-XXXX-XXXX-XXXX');
    expect(recoveryInput.closest('[data-sentry-block]')).toBeTruthy();

    // Toggling back returns to Passkey-only view.
    fireEvent.click(screen.getByRole('button', { name: 'Use passkey instead' }));
    expect(container.querySelector('.login-flow')?.getAttribute('data-direction')).toBe('back');
    expect(screen.getByRole('button', { name: 'Verify with Passkey' })).toBeTruthy();
    expect(screen.queryByLabelText('Verification code')).toBeNull();

    // Toggle to recovery code and submit.
    fireEvent.click(screen.getByRole('button', { name: 'Use recovery code instead' }));
    fireEvent.change(screen.getByLabelText('Verification code'), { target: { value: 'ABCD-EFGH-JKLM-NPQR' } });
    fireEvent.click(screen.getByRole('button', { name: 'Verify' }));

    await waitFor(() => {
      expect(mocks.verifyMFAChallenge).toHaveBeenCalledWith({
        mfaTicket: '',
        totpCode: '',
        recoveryCode: 'ABCD-EFGH-JKLM-NPQR',
      });
    });
    expect(await screen.findByTestId('home-route')).toBeTruthy();
  });

  it('falls back directly to recovery code input for passkey+recovery_code when browser lacks WebAuthn', async () => {
    mocks.supportsWebAuthn.mockReturnValue(false);
    mocks.verifyMFAChallenge.mockResolvedValue({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTeamId: 'team_5',
    });

    renderMfaPage('/login/mfa?methods=passkey,recovery_code');

    const recoveryInput = await screen.findByLabelText<HTMLInputElement>('Verification code');
    expect(recoveryInput.placeholder).toBe('e.g. XXXX-XXXX-XXXX-XXXX');
    expect(screen.queryByRole('button', { name: 'Verify with Passkey' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Use recovery code instead' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Use passkey instead' })).toBeNull();

    fireEvent.change(recoveryInput, { target: { value: 'FALL-BACK-1234-5678' } });
    fireEvent.click(screen.getByRole('button', { name: 'Verify' }));

    await waitFor(() => {
      expect(mocks.verifyMFAChallenge).toHaveBeenCalledWith({
        mfaTicket: '',
        totpCode: '',
        recoveryCode: 'FALL-BACK-1234-5678',
      });
    });
    expect(await screen.findByTestId('home-route')).toBeTruthy();
  });

  it('shows unavailable browser notice for passkey-only challenge when WebAuthn is unsupported', async () => {
    mocks.supportsWebAuthn.mockReturnValue(false);

    renderMfaPage('/login/mfa?methods=passkey');

    expect(
      await screen.findByText(
        "Passkey verification isn't available in this browser. Sign in again using a browser that supports passkeys.",
      ),
    ).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Verify with Passkey' })).toBeNull();
    expect(screen.queryByLabelText('Verification code')).toBeNull();
    const backBtn = screen.getByRole('button', { name: 'Back' });
    expect(backBtn).toBeTruthy();
    expect(backBtn.parentElement?.className).toContain('justify-center');
  });
});
