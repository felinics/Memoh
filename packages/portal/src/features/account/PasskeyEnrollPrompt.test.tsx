import { create } from '@bufbuild/protobuf';
import { SiteCapabilitiesSchema, TenancyMode } from '@memoh/api-sdk';
import { UiLabelsProvider } from '@memoh/ui';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { FEATURE_IAM_PASSKEY } from '#shared/auth/capabilities';
import { setActiveLocale } from '#shared/i18n';
import { WebAuthnCanceledError } from '#shared/lib/webauthnErrors';
import { PasskeyEnrollPrompt, getPasskeyNudgeDismissedKey } from './PasskeyEnrollPrompt';

const mocks = vi.hoisted(() => ({
  getMFAStatus: vi.fn<() => Promise<unknown>>(),
  beginPasskeyRegistration: vi.fn<() => Promise<unknown>>(),
  finishPasskeyRegistration: vi.fn<(req: unknown) => Promise<unknown>>(),
  supportsWebAuthn: vi.fn<() => boolean>(),
  isPlatformAuthenticatorAvailable: vi.fn<() => Promise<boolean>>(),
  performPasskeyRegistration: vi.fn<(optionsJson: string) => Promise<string>>(),
  toastError: vi.fn<(msg: unknown) => void>(),
  toastSuccess: vi.fn<(msg: unknown) => void>(),
}));

vi.mock('sonner', () => ({
  toast: {
    error: mocks.toastError,
    success: mocks.toastSuccess,
  },
}));

vi.mock('#shared/api/clients', () => ({
  accountClient: {
    getMFAStatus: mocks.getMFAStatus,
    beginPasskeyRegistration: mocks.beginPasskeyRegistration,
    finishPasskeyRegistration: mocks.finishPasskeyRegistration,
  },
}));

vi.mock('#shared/lib/webauthn', () => ({
  supportsWebAuthn: mocks.supportsWebAuthn,
  isPlatformAuthenticatorAvailable: mocks.isPlatformAuthenticatorAvailable,
  performPasskeyRegistration: mocks.performPasskeyRegistration,
}));

function makeCapabilities(features: readonly string[] = [FEATURE_IAM_PASSKEY]) {
  return create(SiteCapabilitiesSchema, {
    tenancyMode: TenancyMode.SINGLE,
    authMethods: ['password', 'passkey'],
    features: [...features],
  });
}

function renderPrompt(options?: { readonly features?: readonly string[]; readonly userId?: string }) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return {
    qc,
    ...render(
      <QueryClientProvider client={qc}>
        <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>
          <PasskeyEnrollPrompt
            capabilities={makeCapabilities(options?.features)}
            userId={options?.userId ?? 'usr_prompt_1'}
          />
        </UiLabelsProvider>
      </QueryClientProvider>,
    ),
  };
}

describe('PasskeyEnrollPrompt', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
    vi.clearAllMocks();
    mocks.supportsWebAuthn.mockReturnValue(true);
    mocks.isPlatformAuthenticatorAvailable.mockResolvedValue(true);
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: false,
      passkeyCount: 0,
      recoveryCodesRemaining: 0,
    });
  });

  afterEach(() => {
    cleanup();
  });

  it('stays hidden when passkey feature, platform authenticator, or zero-passkey preconditions are not met', async () => {
    // Missing FEATURE_IAM_PASSKEY skips both platform probe and getMFAStatus.
    renderPrompt({ features: [] });
    expect(screen.queryByRole('button', { name: 'Add passkey' })).toBeNull();
    expect(mocks.isPlatformAuthenticatorAvailable).not.toHaveBeenCalled();
    expect(mocks.getMFAStatus).not.toHaveBeenCalled();
    cleanup();

    // Platform authenticator unavailable skips getMFAStatus.
    mocks.isPlatformAuthenticatorAvailable.mockResolvedValueOnce(false);
    renderPrompt();
    await waitFor(() => {
      expect(mocks.isPlatformAuthenticatorAvailable).toHaveBeenCalledTimes(1);
    });
    expect(mocks.getMFAStatus).not.toHaveBeenCalled();
    expect(screen.queryByRole('button', { name: 'Add passkey' })).toBeNull();
    cleanup();

    // Already has a passkey -> stays hidden.
    mocks.getMFAStatus.mockResolvedValueOnce({
      hasPassword: true,
      totpEnabled: false,
      passkeyCount: 1,
      recoveryCodesRemaining: 8,
    });
    renderPrompt();
    await waitFor(() => {
      expect(mocks.getMFAStatus).toHaveBeenCalledTimes(1);
    });
    expect(screen.queryByRole('button', { name: 'Add passkey' })).toBeNull();
    cleanup();

    // Previously dismissed for this user -> stays hidden without querying MFA status.
    vi.clearAllMocks();
    mocks.supportsWebAuthn.mockReturnValue(true);
    mocks.isPlatformAuthenticatorAvailable.mockResolvedValue(true);
    window.localStorage.setItem(getPasskeyNudgeDismissedKey('usr_dismissed'), '1');
    renderPrompt({ userId: 'usr_dismissed' });
    expect(mocks.isPlatformAuthenticatorAvailable).not.toHaveBeenCalled();
    expect(mocks.getMFAStatus).not.toHaveBeenCalled();
    expect(screen.queryByRole('button', { name: 'Add passkey' })).toBeNull();
  });

  it('persists per-user dismissal in localStorage when clicking Not now', async () => {
    const user = userEvent.setup();
    renderPrompt({ userId: 'usr_42' });

    const dismissBtn = await screen.findByRole('button', { name: 'Not now' });
    await user.click(dismissBtn);

    expect(window.localStorage.getItem('memoh:passkey-nudge-dismissed:usr_42')).toBe('1');
    expect(screen.queryByRole('button', { name: 'Add passkey' })).toBeNull();
  });

  it('enrolls a passkey on 1-click Add passkey and keeps RecoveryCodesDialog open after MFA status refreshes', async () => {
    const user = userEvent.setup();
    mocks.getMFAStatus
      .mockResolvedValueOnce({
        hasPassword: true,
        totpEnabled: false,
        passkeyCount: 0,
        recoveryCodesRemaining: 0,
      })
      .mockResolvedValueOnce({
        hasPassword: true,
        totpEnabled: false,
        passkeyCount: 1,
        recoveryCodesRemaining: 10,
      });
    mocks.beginPasskeyRegistration.mockResolvedValueOnce({
      challengeId: 'chl_nudge_1',
      optionsJson: '{"publicKey":{"challenge":"AQID"}}',
    });
    mocks.performPasskeyRegistration.mockResolvedValueOnce('{"id":"cred_nudge_1"}');
    mocks.finishPasskeyRegistration.mockResolvedValueOnce({
      passkey: { id: 'pky_nudge_1', nickname: '' },
      recoveryCodes: ['NUDG-1111-2222-3333', 'NUDG-4444-5555-6666'],
    });

    renderPrompt({ userId: 'usr_enroll_1' });

    const addBtn = await screen.findByRole('button', { name: 'Add passkey' });
    expect(
      screen.getByText(
        'Once added, sign in directly with this passkey; other sign-in methods will require two-factor verification. Save the recovery codes shown next.',
      ),
    ).toBeTruthy();
    await user.click(addBtn);

    await waitFor(() => {
      expect(mocks.finishPasskeyRegistration).toHaveBeenCalledWith({
        challengeId: 'chl_nudge_1',
        nickname: '',
        credentialCreationResponseJson: '{"id":"cred_nudge_1"}',
      });
    });

    // Even though mfaStatus refetches with passkeyCount: 1 and hides the banner, recovery codes stay open!
    const recoveryCode = await screen.findByText('NUDG-1111-2222-3333');
    expect(recoveryCode.closest('[data-sentry-block]')).toBeTruthy();
    expect(
      screen.getByText(
        "Store these one-time recovery codes in a safe place so you can still sign in if your passkey or authenticator isn't available. They will not be shown again.",
      ),
    ).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Not now' })).toBeNull();

    const closeBtn = screen.getByRole<HTMLButtonElement>('button', { name: 'Close' });
    expect(closeBtn.disabled).toBe(true);
    await user.click(screen.getByRole('checkbox'));
    expect(closeBtn.disabled).toBe(false);
    await user.click(closeBtn);

    await waitFor(() => {
      expect(screen.queryByText('NUDG-1111-2222-3333')).toBeNull();
    });
  });

  it('stays silent without toast when user cancels the browser passkey prompt', async () => {
    const user = userEvent.setup();
    mocks.beginPasskeyRegistration.mockResolvedValueOnce({
      challengeId: 'chl_cancel_1',
      optionsJson: '{"publicKey":{"challenge":"AQID"}}',
    });
    mocks.performPasskeyRegistration.mockRejectedValueOnce(new WebAuthnCanceledError());

    renderPrompt({ userId: 'usr_cancel_1' });

    await user.click(await screen.findByRole('button', { name: 'Add passkey' }));
    await waitFor(() => {
      expect(mocks.performPasskeyRegistration).toHaveBeenCalledTimes(1);
    });
    expect(mocks.toastError).not.toHaveBeenCalled();
    expect(screen.getByRole('button', { name: 'Add passkey' })).toBeTruthy();
  });

  it('uses the concise biometric description when TOTP two-factor verification is already enabled', async () => {
    mocks.getMFAStatus.mockResolvedValueOnce({
      hasPassword: true,
      totpEnabled: true,
      passkeyCount: 0,
      recoveryCodesRemaining: 8,
    });

    renderPrompt({ userId: 'usr_totp_enabled' });

    expect(await screen.findByRole('button', { name: 'Add passkey' })).toBeTruthy();
    expect(screen.getByText('Use your device biometrics or screen lock next time.')).toBeTruthy();
    expect(screen.queryByText(/other sign-in methods will require two-factor verification/)).toBeNull();
  });
});
