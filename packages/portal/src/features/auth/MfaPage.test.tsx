import { AuthOutcome } from '@memoh/api-sdk';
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
  const full = `${location.pathname}${location.hash ? `#${location.hash}` : ''}`;
  return <div data-testid="home-route">{full}</div>;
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
    component: () => <div data-testid="login-route">Login</div>,
  });
  const notificationsRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/notifications',
    component: () => <div data-testid="notifications-route">Notifications</div>,
  });
  const homeRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/',
    component: HomeEcho,
  });

  const router = createRouter({
    routeTree: rootRoute.addChildren([mfaRoute, loginRoute, notificationsRoute, homeRoute]),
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

  it('verifies TOTP code using in-memory MFA ticket and navigates to hash returnTo', async () => {
    const user = userEvent.setup();
    setPendingMfaChallenge({
      ticket: 'mfa_ticket_mem',
      methods: ['totp', 'recovery_code'],
      returnTo: '/#settings/account',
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
    await user.click(otpSlots[0]);
    await user.paste('123456');
    await user.click(screen.getByRole('button', { name: 'Verify' }));

    await waitFor(() => {
      expect(mocks.verifyMFAChallenge).toHaveBeenCalledWith({
        mfaTicket: 'mfa_ticket_mem',
        totpCode: '123456',
        recoveryCode: '',
      });
    });
    const home = await screen.findByTestId('home-route');
    expect(home.textContent).toBe('/#settings/account');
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
});
