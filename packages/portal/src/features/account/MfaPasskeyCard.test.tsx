import { TenancyMode } from '@memoh/api-sdk';
import { UiLabelsProvider } from '@memoh/ui';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { getMessages, setActiveLocale } from '#shared/i18n';
import { MfaPasskeyCard } from './MfaPasskeyCard';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  getMFAStatus: vi.fn<() => Promise<unknown>>(),
  listPasskeys: vi.fn<() => Promise<unknown>>(),
  beginTOTPEnrollment: vi.fn<() => Promise<unknown>>(),
  confirmTOTPEnrollment: vi.fn<(req: unknown) => Promise<unknown>>(),
  disableTOTP: vi.fn<() => Promise<unknown>>(),
  regenerateRecoveryCodes: vi.fn<() => Promise<unknown>>(),
  deletePasskey: vi.fn<(req: unknown) => Promise<unknown>>(),
  qrToDataURL: vi.fn<(value: string, options: unknown) => Promise<string>>(),
}));

vi.mock('#shared/api/clients', () => ({
  siteClient: { getSiteMeta: mocks.getSiteMeta },
  accountClient: {
    getMFAStatus: mocks.getMFAStatus,
    listPasskeys: mocks.listPasskeys,
    beginTOTPEnrollment: mocks.beginTOTPEnrollment,
    confirmTOTPEnrollment: mocks.confirmTOTPEnrollment,
    disableTOTP: mocks.disableTOTP,
    regenerateRecoveryCodes: mocks.regenerateRecoveryCodes,
    deletePasskey: mocks.deletePasskey,
  },
}));

vi.mock('qrcode', () => ({
  toDataURL: mocks.qrToDataURL,
}));

function renderMfaCard() {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });

  return render(
    <QueryClientProvider client={qc}>
      <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>
        <MfaPasskeyCard />
      </UiLabelsProvider>
    </QueryClientProvider>,
  );
}

describe('MfaPasskeyCard', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
    vi.clearAllMocks();
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'local',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        tenancyMode: TenancyMode.SINGLE,
        authMethods: ['password'],
        features: [],
      },
    });
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: false,
      recoveryCodesRemaining: 0,
    });
    mocks.listPasskeys.mockResolvedValue({ items: [] });
    mocks.qrToDataURL.mockResolvedValue('data:image/png;base64,MOCKQRDATA');
  });

  afterEach(() => {
    cleanup();
  });

  it('renders dynamically imported QR code, toggles manual setup key, verifies via InputOTP, and requires recovery confirmation', async () => {
    const user = userEvent.setup();
    mocks.beginTOTPEnrollment.mockResolvedValue({
      secretBase32: 'JBSWY3DPEHPK3PXP',
      otpauthUri: 'otpauth://totp/Memoh:alice@example.com?secret=JBSWY3DPEHPK3PXP&issuer=Memoh',
    });
    mocks.confirmTOTPEnrollment.mockResolvedValue({
      recoveryCodes: ['RECOV-1111', 'RECOV-2222'],
    });

    renderMfaCard();

    await user.click(await screen.findByRole('button', { name: 'Set up TOTP' }));

    const qrImg = await screen.findByRole<HTMLImageElement>('img', { name: 'Set up TOTP' });
    expect(qrImg.src).toBe('data:image/png;base64,MOCKQRDATA');
    expect(qrImg.closest('[data-sentry-block]')).toBeTruthy();
    expect(mocks.qrToDataURL).toHaveBeenCalledWith(
      'otpauth://totp/Memoh:alice@example.com?secret=JBSWY3DPEHPK3PXP&issuer=Memoh',
      expect.objectContaining({ errorCorrectionLevel: 'M' }),
    );

    // Manual secret key starts collapsed and expands on click.
    expect(screen.queryByText('JBSWY3DPEHPK3PXP')).toBeNull();
    await user.click(screen.getByRole('button', { name: "Can't scan? Enter setup key manually" }));
    const manualSecret = await screen.findByText('JBSWY3DPEHPK3PXP');
    expect(manualSecret).toBeTruthy();
    expect(manualSecret.closest('[data-sentry-block]')).toBeTruthy();

    // Enter 6-digit code via InputOTP and submit.
    const otpGroup = screen.getByLabelText('Authenticator code');
    expect(otpGroup.closest('[data-sentry-block]')).toBeTruthy();
    const slots = within(otpGroup).getAllByRole('textbox');
    expect(slots).toHaveLength(6);
    const firstSlot = slots[0];
    expect(firstSlot).toBeTruthy();
    if (firstSlot) {
      await user.click(firstSlot);
    }
    await user.paste('654321');
    await user.click(screen.getByRole('button', { name: 'Confirm' }));

    await waitFor(() => {
      expect(mocks.confirmTOTPEnrollment).toHaveBeenCalledWith({ code: '654321' });
    });

    // Recovery codes display and require saved confirmation checkbox before Close is enabled.
    const firstRecoveryCode = await screen.findByText('RECOV-1111');
    expect(firstRecoveryCode).toBeTruthy();
    expect(firstRecoveryCode.closest('[data-sentry-block]')).toBeTruthy();
    expect(screen.getByText('RECOV-2222')).toBeTruthy();
    const closeButtons = screen.getAllByRole<HTMLButtonElement>('button', { name: 'Close' });
    const primaryClose = closeButtons.find((btn) => btn.disabled);
    expect(primaryClose).toBeTruthy();

    await user.click(screen.getByRole('checkbox'));
    expect(primaryClose?.disabled).toBe(false);
  });

  it('unmasks static MFA headings and buttons while keeping passkey nicknames masked and TOTP secrets blocked', async () => {
    const user = userEvent.setup();
    mocks.listPasskeys.mockResolvedValue({
      items: [
        {
          id: 'pk_1',
          nickname: 'Alice Personal YubiKey',
          backupState: true,
        },
      ],
    });
    mocks.beginTOTPEnrollment.mockResolvedValue({
      secretBase32: 'JBSWY3DPEHPK3PXP',
      otpauthUri: 'otpauth://totp/Memoh:alice@example.com?secret=JBSWY3DPEHPK3PXP&issuer=Memoh',
    });

    renderMfaCard();

    const setupButton = await screen.findByRole('button', { name: 'Set up TOTP' });
    const totpRowLabel = screen.getByText('TOTP authenticator');
    const passkeyName = screen.getByText('Alice Personal YubiKey');

    expect(setupButton.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(totpRowLabel.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(passkeyName.closest('[data-sentry-unmask]')).toBeNull();

    await user.click(setupButton);

    const qrImg = await screen.findByRole<HTMLImageElement>('img', { name: 'Set up TOTP' });
    expect(qrImg.hasAttribute('data-sentry-unblock')).toBe(false);
    expect(qrImg.closest('[data-sentry-block]')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Confirm' }).closest('[data-sentry-unmask]')).toBeTruthy();
  });

  it('localizes recovery codes status and Synced passkey badge and confirms passkey deletion via AlertDialog', async () => {
    const user = userEvent.setup();
    setActiveLocale('ja-JP');
    const ja = getMessages('ja-JP');
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: true,
      recoveryCodesRemaining: 4,
    });
    mocks.listPasskeys.mockResolvedValue({
      items: [{ id: 'pk_1', nickname: 'MacBook Pro', backupState: true }],
    });
    mocks.deletePasskey.mockResolvedValueOnce({});

    renderMfaCard();

    expect(await screen.findByText(ja.account_totpEnabledStatus({ count: '4' }))).toBeTruthy();
    expect(screen.getByText(ja.account_passkeySynced())).toBeTruthy();

    await user.click(screen.getByRole('button', { name: ja.common_delete() }));
    expect(mocks.deletePasskey).not.toHaveBeenCalled();

    const confirmDialog = await screen.findByRole('alertdialog');
    expect(within(confirmDialog).getByText(ja.account_deletePasskeyConfirmTitle())).toBeTruthy();
    await user.click(within(confirmDialog).getByRole('button', { name: ja.common_delete() }));

    await waitFor(() => {
      expect(mocks.deletePasskey).toHaveBeenCalledWith({ passkeyId: 'pk_1' });
    });
  });
});
