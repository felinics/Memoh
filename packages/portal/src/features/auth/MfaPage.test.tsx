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
import { act, cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { toast } from 'sonner';
import { setActiveLocale } from '#shared/i18n';
import { WebAuthnCanceledError } from '#shared/lib/webauthnErrors';
import { clearPendingMfaChallenge, getPendingMfaChallenge, setPendingMfaChallenge } from '#shared/session/mfaSession';
import { PORTAL_LOGIN_STORAGE_KEY } from '#shared/session/sessionSync';
import { MfaPage } from './MfaPage';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  getMe: vi.fn<() => Promise<unknown>>(),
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
  accountClient: {
    getMe: mocks.getMe,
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

function LoginHelpEcho() {
  const location = useLocation();
  return <div data-testid="login-help-route">{`${location.pathname}${location.searchStr}`}</div>;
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
  const loginHelpRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/login/help',
    component: LoginHelpEcho,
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
    routeTree: rootRoute.addChildren([
      mfaRoute,
      loginHelpRoute,
      loginRoute,
      notificationsRoute,
      settingsSectionRoute,
      homeRoute,
    ]),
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
    mocks.getSiteMeta.mockResolvedValue({ edition: 'oss', capabilities: { features: ['iam.passkey'] } });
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
      activeTenantId: 'tenant_1',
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
      activeTenantId: 'tenant_1',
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
      activeTenantId: 'tenant_2',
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
        recoveryCode: 'RECOV9999',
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
      activeTenantId: 'tenant_3',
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
      activeTenantId: 'tenant_4',
    });

    const { container } = renderMfaPage('/login/mfa?methods=passkey,recovery_code');

    expect(await screen.findByRole('button', { name: 'Verify with Passkey' })).toBeTruthy();
    expect(
      screen.getByText(
        'Passkey on another device? Select Verify with Passkey to scan a QR code with your phone or use a security key.',
      ),
    ).toBeTruthy();
    expect(screen.getByText('Complete verification using your passkey or a recovery code.')).toBeTruthy();
    expect(screen.queryByLabelText('Verification code')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Verify' })).toBeNull();
    expect(container.querySelector('.login-flow')?.getAttribute('data-direction')).toBe('initial');

    // Bottom action row follows Back-left / secondary-right order matching OTP verification,
    // with prominent icon + underline affordance on the recovery code toggle.
    const backBtn = screen.getByRole('button', { name: 'Back' });
    const recoveryToggle = screen.getByRole('button', { name: 'Use recovery code instead' });
    expect(Boolean(backBtn.compareDocumentPosition(recoveryToggle) & Node.DOCUMENT_POSITION_FOLLOWING)).toBe(true);
    expect(backBtn.parentElement?.className).toContain('justify-between');
    expect(recoveryToggle.querySelector('svg')).toBeTruthy();
    expect(recoveryToggle.className).toContain('underline');

    fireEvent.click(recoveryToggle);
    expect(container.querySelector('.login-flow')?.getAttribute('data-direction')).toBe('forward');
    expect(screen.queryByRole('button', { name: 'Verify with Passkey' })).toBeNull();
    expect(screen.queryByText(/Passkey on another device\?/)).toBeNull();
    expect(screen.getByText('Enter one of your recovery codes.')).toBeTruthy();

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
        recoveryCode: 'ABCDEFGHJKLMNPQR',
      });
    });
    expect(await screen.findByTestId('home-route')).toBeTruthy();
  });

  it('falls back directly to recovery code input for passkey+recovery_code when browser lacks WebAuthn', async () => {
    mocks.supportsWebAuthn.mockReturnValue(false);
    mocks.verifyMFAChallenge.mockResolvedValue({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTenantId: 'tenant_5',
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
        recoveryCode: 'FALLBACK12345678',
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
    expect(screen.queryByText(/Complete verification using your passkey/)).toBeNull();
    expect(screen.queryByRole('button', { name: 'Verify with Passkey' })).toBeNull();
    expect(screen.queryByLabelText('Verification code')).toBeNull();
    const backBtn = screen.getByRole('button', { name: 'Back' });
    expect(backBtn).toBeTruthy();
    expect(backBtn.parentElement?.className).toContain('justify-center');
  });

  it('hides the passkey button when site metadata disables iam.passkey and falls back cleanly', async () => {
    mocks.supportsWebAuthn.mockReturnValue(true);
    mocks.getSiteMeta.mockResolvedValue({ edition: 'oss', capabilities: { features: [] } });

    renderMfaPage('/login/mfa?methods=passkey');

    expect(await screen.findByText(/Passkey verification is disabled on this site/)).toBeTruthy();
    expect(screen.queryByText(/Complete verification using your passkey/)).toBeNull();
    expect(screen.queryByRole('button', { name: 'Verify with Passkey' })).toBeNull();
  });

  it('redirects immediately on iam.mfa_expired without consuming retry attempts', async () => {
    mocks.verifyMFAChallenge.mockRejectedValueOnce(
      new MemohApiError({
        kind: 'unauthenticated',
        code: 'iam.mfa_expired',
        status: 401,
        message: 'expired',
        retryable: false,
        retryAfterMs: null,
        requestId: null,
        traceId: null,
        fieldViolations: [],
        metadata: {},
        cause: undefined,
      }),
    );

    renderMfaPage('/login/mfa?methods=totp&return_to=%2Fnotifications');
    const otpGroup = await screen.findByLabelText('Verification code');
    const slots = within(otpGroup).getAllByRole('textbox');
    const user = userEvent.setup();
    if (slots[0]) {
      await user.click(slots[0]);
    }
    await user.paste('123456');

    const loginRoute = await screen.findByTestId('login-route');
    expect(loginRoute.textContent).toBe('/login?error=iam.mfa_expired&return_to=%2Fnotifications');
    expect(mocks.verifyMFAChallenge).toHaveBeenCalledTimes(1);
  });

  it('stays silent on passkey prompt dismissal and shows passkey-specific failure copy on rejected assertion', async () => {
    const errorSpy = vi.spyOn(toast, 'error').mockImplementation(() => '');
    mocks.beginPasskeyMFAChallenge.mockResolvedValue({ challengeId: 'chal_pk', optionsJson: '{}' });
    mocks.performPasskeyAssertion
      .mockRejectedValueOnce(new WebAuthnCanceledError())
      .mockResolvedValueOnce('{"id":"cred"}');
    mocks.finishPasskeyMFAChallenge.mockRejectedValueOnce(
      new MemohApiError({
        kind: 'unauthenticated',
        code: 'iam.mfa_invalid',
        status: 401,
        message: 'bad assertion',
        retryable: false,
        retryAfterMs: null,
        requestId: null,
        traceId: null,
        fieldViolations: [],
        metadata: {},
        cause: undefined,
      }),
    );

    renderMfaPage('/login/mfa?methods=passkey,totp');
    const passkeyButton = await screen.findByRole('button', { name: 'Verify with Passkey' });
    fireEvent.click(passkeyButton);

    await waitFor(() => {
      expect(mocks.performPasskeyAssertion).toHaveBeenCalledTimes(1);
    });
    expect(errorSpy).not.toHaveBeenCalled();

    fireEvent.click(screen.getByRole('button', { name: 'Verify with Passkey' }));
    await waitFor(() => {
      expect(errorSpy).toHaveBeenCalledWith(
        'Passkey verification failed. Try again or use another verification method.',
      );
    });
    errorSpy.mockRestore();
  });

  it('normalizes Unicode dashes and whitespace in recovery codes, blocks short codes, tailors subtitle, and warns on low remaining codes', async () => {
    const warningSpy = vi.spyOn(toast, 'warning').mockImplementation(() => '');
    mocks.verifyMFAChallenge.mockResolvedValueOnce({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTenantId: 'tenant_1',
      usedRecoveryCode: true,
      recoveryCodesRemaining: 0,
    });

    renderMfaPage('/login/mfa?methods=recovery_code');

    expect(await screen.findByText('Enter one of your recovery codes.')).toBeTruthy();
    const input = screen.getByLabelText<HTMLInputElement>('Verification code');
    const submit = screen.getByRole<HTMLButtonElement>('button', { name: 'Verify' });

    fireEvent.change(input, { target: { value: 'abc-123' } });
    expect(submit.disabled).toBe(true);

    fireEvent.change(input, { target: { value: 'abcd\u2013efgh\u00a0jklm\t—npqr' } });
    expect(submit.disabled).toBe(false);
    fireEvent.click(submit);

    await waitFor(() => {
      expect(mocks.verifyMFAChallenge).toHaveBeenCalledWith({
        mfaTicket: '',
        totpCode: '',
        recoveryCode: 'ABCDEFGHJKLMNPQR',
      });
    });
    expect(warningSpy).toHaveBeenCalledWith(
      expect.stringContaining('used your last recovery code'),
      expect.objectContaining({ duration: 15_000 }),
    );
    expect(await screen.findByTestId('home-route')).toBeTruthy();
    warningSpy.mockRestore();
  });

  it('refocuses the TOTP input after an invalid code and keeps focus when toggling to recovery code', async () => {
    mocks.verifyMFAChallenge.mockRejectedValueOnce(
      new MemohApiError({
        kind: 'unauthenticated',
        code: 'iam.mfa_invalid',
        status: 401,
        message: 'wrong code',
        retryable: false,
        retryAfterMs: null,
        requestId: null,
        traceId: null,
        fieldViolations: [],
        metadata: {},
        cause: undefined,
      }),
    );

    renderMfaPage('/login/mfa?methods=totp,recovery_code');
    expect(await screen.findByText('Enter the code from your authenticator app, or use a recovery code.')).toBeTruthy();
    const otpGroup = screen.getByLabelText('Verification code');
    const slots = within(otpGroup).getAllByRole<HTMLInputElement>('textbox');
    const user = userEvent.setup();
    if (slots[0]) {
      await user.click(slots[0]);
    }
    await user.paste('000000');

    expect(await screen.findByText('Incorrect authenticator code. Check your app and try again.')).toBeTruthy();
    await waitFor(() => {
      expect(document.activeElement).toBe(slots[0]);
    });

    await user.click(screen.getByRole('button', { name: 'Use recovery code instead' }));
    const recoveryInput = await screen.findByPlaceholderText('e.g. XXXX-XXXX-XXXX-XXXX');
    await waitFor(() => {
      expect(document.activeElement).toBe(recoveryInput);
    });
  });

  it('reminds the user after any recovery-code sign-in and escalates warning when 2 or fewer codes remain', async () => {
    const infoSpy = vi.spyOn(toast, 'info').mockImplementation(() => '');
    const warningSpy = vi.spyOn(toast, 'warning').mockImplementation(() => '');
    mocks.verifyMFAChallenge.mockResolvedValueOnce({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTenantId: 'tenant_1',
      usedRecoveryCode: true,
      recoveryCodesRemaining: 8,
    });

    try {
      renderMfaPage('/login/mfa?methods=recovery_code');
      const input = await screen.findByLabelText<HTMLInputElement>('Verification code');
      fireEvent.change(input, { target: { value: 'ABCD-EFGH-JKLM-NPQR' } });
      fireEvent.click(screen.getByRole('button', { name: 'Verify' }));

      await waitFor(() => {
        expect(infoSpy).toHaveBeenCalledWith(
          expect.stringContaining('8 left'),
          expect.objectContaining({
            duration: 10_000,
            action: expect.objectContaining({ label: 'Open settings' }),
          }),
        );
      });
      expect(warningSpy).not.toHaveBeenCalled();

      // Clicking the toast action navigates straight to Account -> MFA.
      const toastAction = infoSpy.mock.calls[0]?.[1]?.action;
      if (toastAction && typeof toastAction === 'object' && 'onClick' in toastAction) {
        Reflect.apply(toastAction.onClick, undefined, []);
      }
      const settingsRoute = await screen.findByTestId('home-route');
      expect(settingsRoute.textContent).toBe('/settings/account?focus=account.security.mfa');

      cleanup();
      infoSpy.mockClear();
      warningSpy.mockClear();
      mocks.verifyMFAChallenge.mockResolvedValueOnce({
        outcome: AuthOutcome.AUTHENTICATED,
        activeTenantId: 'tenant_1',
        usedRecoveryCode: true,
        recoveryCodesRemaining: 1,
      });

      renderMfaPage('/login/mfa?methods=recovery_code');
      const lowInput = await screen.findByLabelText<HTMLInputElement>('Verification code');
      fireEvent.change(lowInput, { target: { value: 'QRST-UVWX-YZ23-4567' } });
      fireEvent.click(screen.getByRole('button', { name: 'Verify' }));

      await waitFor(() => {
        expect(warningSpy).toHaveBeenCalledWith(
          expect.stringContaining('Only 1 recovery code left'),
          expect.objectContaining({ duration: 15_000 }),
        );
      });
      expect(infoSpy).not.toHaveBeenCalled();
    } finally {
      infoSpy.mockRestore();
      warningSpy.mockRestore();
    }
  });

  it('renders a quiet Trouble signing in? link to /login/help?topic=mfa preserving sanitized return_to', async () => {
    renderMfaPage('/login/mfa?methods=totp,recovery_code&return_to=%2Fnotifications');

    const helpLink = await screen.findByRole('link', { name: 'Trouble signing in?' });
    expect(helpLink.className).toContain('login-quiet-btn');
    expect(helpLink.getAttribute('href')).toBe('/login/help?topic=mfa&return_to=%2Fnotifications');

    fireEvent.click(helpLink);
    expect((await screen.findByTestId('login-help-route')).textContent).toBe(
      '/login/help?topic=mfa&return_to=%2Fnotifications',
    );

    cleanup();
    renderMfaPage('/login/mfa?methods=totp&return_to=%2F%2Fevil.example%2Fphish');
    const safeHelpLink = await screen.findByRole('link', { name: 'Trouble signing in?' });
    expect(safeHelpLink.getAttribute('href')).toBe('/login/help?topic=mfa');
  });

  it('syncs to returnTo and clears pending MFA challenge when another tab starts a verified session', async () => {
    setPendingMfaChallenge({
      ticket: 'mfa_ticket_sync',
      methods: ['totp'],
      returnTo: '/notifications',
    });
    mocks.getMe.mockResolvedValueOnce({ user: { id: 'usr_sync_1', email: 'alice@example.com' } });

    renderMfaPage('/login/mfa?methods=totp&return_to=%2Fnotifications');
    expect(await screen.findByLabelText('Verification code')).toBeTruthy();

    act(() => {
      window.dispatchEvent(
        new StorageEvent('storage', {
          key: PORTAL_LOGIN_STORAGE_KEY,
          newValue: JSON.stringify({
            type: 'session_started',
            eventId: 'evt-mfa-sync-1',
            senderId: 'other-tab',
            userId: 'usr_sync_1',
            at: Date.now(),
          }),
        }),
      );
    });

    expect(await screen.findByTestId('notifications-route')).toBeTruthy();
    expect(getPendingMfaChallenge()).toBeNull();
    expect(mocks.getMe).toHaveBeenCalledTimes(1);
  });
});
