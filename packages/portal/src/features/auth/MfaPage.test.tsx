import { AuthOutcome } from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { I18nProvider } from '#shared/i18n';
import { clearPendingMfaChallenge, setPendingMfaChallenge } from '#shared/session/mfaSession';
import { MfaPage } from './MfaPage';

const mocks = vi.hoisted(() => ({
  verifyMFAChallenge: vi.fn<(req: unknown) => Promise<unknown>>(),
  beginPasskeyMFAChallenge: vi.fn<(req: unknown) => Promise<unknown>>(),
  finishPasskeyMFAChallenge: vi.fn<(req: unknown) => Promise<unknown>>(),
  supportsWebAuthn: vi.fn<() => boolean>(),
  performPasskeyAssertion: vi.fn<(optionsJson: string) => Promise<string>>(),
}));

vi.mock('#shared/api/clients', () => ({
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

function renderMfaPage(initialEntry = '/login/mfa') {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });

  return render(
    <QueryClientProvider client={qc}>
      <I18nProvider>
        <MemoryRouter initialEntries={[initialEntry]}>
          <Routes>
            <Route path="/login/mfa" element={<MfaPage />} />
            <Route path="/login" element={<div data-testid="login-route">Login</div>} />
            <Route path="/settings/account" element={<div data-testid="account-route">Account</div>} />
            <Route path="/notifications" element={<div data-testid="notifications-route">Notifications</div>} />
            <Route path="/" element={<div data-testid="home-route">Home</div>} />
          </Routes>
        </MemoryRouter>
      </I18nProvider>
    </QueryClientProvider>,
  );
}

describe('MfaPage', () => {
  beforeEach(() => {
    window.localStorage.clear();
    window.localStorage.setItem('memoh:locale', 'en-US');
    clearPendingMfaChallenge();
    vi.clearAllMocks();
    mocks.supportsWebAuthn.mockReturnValue(true);
  });

  afterEach(() => {
    clearPendingMfaChallenge();
    cleanup();
  });

  it('verifies TOTP code using in-memory MFA ticket and navigates to returnTo', async () => {
    setPendingMfaChallenge({
      ticket: 'mfa_ticket_mem',
      methods: ['totp', 'recovery_code'],
      returnTo: '/settings/account',
    });
    mocks.verifyMFAChallenge.mockResolvedValue({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTeamId: 'team_1',
    });

    renderMfaPage('/login/mfa');

    fireEvent.change(screen.getByLabelText('Verification code'), { target: { value: '123456' } });
    fireEvent.click(screen.getByRole('button', { name: 'Verify' }));

    await waitFor(() => {
      expect(mocks.verifyMFAChallenge).toHaveBeenCalledWith({
        mfaTicket: 'mfa_ticket_mem',
        totpCode: '123456',
        recoveryCode: '',
      });
    });
    expect(await screen.findByTestId('account-route')).toBeTruthy();
  });

  it('supports cookie-bound MFA with empty mfaTicket and recovery code toggle', async () => {
    mocks.verifyMFAChallenge.mockResolvedValue({
      outcome: AuthOutcome.AUTHENTICATED,
      activeTeamId: 'team_2',
    });

    renderMfaPage('/login/mfa?methods=totp,recovery_code&return_to=%2Fnotifications');

    fireEvent.click(screen.getByRole('button', { name: 'Use recovery code instead' }));
    fireEvent.change(screen.getByLabelText('Verification code'), { target: { value: 'RECOV-9999' } });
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

    fireEvent.click(screen.getByRole('button', { name: 'Verify with Passkey' }));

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
});
