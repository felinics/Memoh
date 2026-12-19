import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { MemohApiError, TenancyMode } from '@memoh/api-sdk';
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
  beginPasskeyRegistration: vi.fn<() => Promise<unknown>>(),
  finishPasskeyRegistration: vi.fn<(req: unknown) => Promise<unknown>>(),
  deletePasskey: vi.fn<(req: unknown) => Promise<unknown>>(),
  renamePasskey: vi.fn<(req: unknown) => Promise<unknown>>(),
  qrToDataURL: vi.fn<(value: string, options: unknown) => Promise<string>>(),
  supportsWebAuthn: vi.fn<() => boolean>(),
  performPasskeyRegistration: vi.fn<(optionsJson: string) => Promise<string>>(),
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
    beginPasskeyRegistration: mocks.beginPasskeyRegistration,
    finishPasskeyRegistration: mocks.finishPasskeyRegistration,
    deletePasskey: mocks.deletePasskey,
    renamePasskey: mocks.renamePasskey,
  },
}));

vi.mock('#shared/lib/webauthn', () => ({
  supportsWebAuthn: mocks.supportsWebAuthn,
  performPasskeyRegistration: mocks.performPasskeyRegistration,
}));

vi.mock('qrcode', () => ({
  toDataURL: mocks.qrToDataURL,
}));

const PASSKEY_SITE_META = {
  edition: 'oss',
  cellId: 'local',
  defaultLocale: 'en-US',
  supportedLocales: ['en-US'],
  capabilities: {
    tenancyMode: TenancyMode.SINGLE,
    authMethods: ['password', 'passkey'],
    features: ['iam.passkey'],
  },
};

function makeAntiLockoutError(): MemohApiError {
  return new MemohApiError({
    code: 'iam.anti_lockout',
    kind: 'failed_precondition',
    status: 412,
    message: 'RAW_BACKEND_MESSAGE',
    retryable: false,
    retryAfterMs: null,
    requestId: null,
    traceId: null,
    fieldViolations: [],
    metadata: {},
    cause: undefined,
  });
}

function renderMfaCard(props?: { readonly autoOpenSetup?: boolean; readonly onSetupModalDismiss?: () => void }) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });

  return render(
    <QueryClientProvider client={qc}>
      <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>
        <MfaPasskeyCard {...props} />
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
      passkeyCount: 0,
      recoveryCodesRemaining: 0,
    });
    mocks.listPasskeys.mockResolvedValue({ items: [] });
    mocks.qrToDataURL.mockResolvedValue('data:image/png;base64,MOCKQRDATA');
    mocks.supportsWebAuthn.mockReturnValue(true);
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

    // Recovery codes display without a corner X close button and require confirmation before Close is enabled.
    const firstRecoveryCode = await screen.findByText('RECOV-1111');
    expect(firstRecoveryCode).toBeTruthy();
    expect(firstRecoveryCode.closest('[data-sentry-block]')).toBeTruthy();
    expect(screen.getByText('RECOV-2222')).toBeTruthy();
    const primaryClose = screen.getByRole<HTMLButtonElement>('button', { name: 'Close' });
    expect(primaryClose.disabled).toBe(true);

    await user.keyboard('{Escape}');
    expect(screen.getByText('RECOV-1111')).toBeTruthy();

    await user.click(screen.getByRole('checkbox'));
    expect(primaryClose.disabled).toBe(false);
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
      passkeyCount: 1,
      recoveryCodesRemaining: 4,
    });
    mocks.listPasskeys.mockResolvedValue({
      items: [{ id: 'pk_1', nickname: 'MacBook Pro', backupState: true }],
    });
    mocks.deletePasskey.mockResolvedValueOnce({});

    renderMfaCard();

    expect(await screen.findByText(ja.common_enabled())).toBeTruthy();
    expect(screen.getByText(ja.account_recoveryCodesLabel())).toBeTruthy();
    expect(screen.getByText(ja.account_recoveryCodesRemaining({ count: '4' }))).toBeTruthy();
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

  it('shows first-factor notice and initial recovery codes dialog on first passkey registration, but not on subsequent passkeys', async () => {
    const user = userEvent.setup();
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'local',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      capabilities: {
        tenancyMode: TenancyMode.SINGLE,
        authMethods: ['password', 'passkey'],
        features: ['iam.passkey'],
      },
    });
    mocks.beginPasskeyRegistration.mockResolvedValue({
      challengeId: 'chl_pk_1',
      optionsJson: '{"challenge":"abc"}',
    });
    mocks.performPasskeyRegistration.mockResolvedValue('{"id":"cred_1"}');
    mocks.finishPasskeyRegistration.mockResolvedValueOnce({
      passkey: { id: 'pky_1', nickname: 'MacBook Touch ID' },
      recoveryCodes: ['PKRC-1111-2222-3333', 'PKRC-4444-5555-6666'],
    });

    renderMfaCard();

    await user.click(await screen.findByRole('button', { name: 'Add Passkey' }));
    const dialog = await screen.findByRole('dialog');
    expect(
      within(dialog).getByText(
        'Once added, this passkey signs you in directly, and other sign-in methods will require verifying with this passkey or a recovery code.',
      ),
    ).toBeTruthy();

    await user.type(within(dialog).getByLabelText('Passkey nickname'), 'MacBook Touch ID');
    await user.click(within(dialog).getByRole('button', { name: 'Add Passkey' }));

    const firstCode = await screen.findByText('PKRC-1111-2222-3333');
    expect(firstCode.closest('[data-sentry-block]')).toBeTruthy();
    expect(screen.getByText('PKRC-4444-5555-6666')).toBeTruthy();

    const closeBtn = screen.getByRole<HTMLButtonElement>('button', { name: 'Close' });
    expect(closeBtn.disabled).toBe(true);
    await user.keyboard('{Escape}');
    expect(screen.getByText('PKRC-1111-2222-3333')).toBeTruthy();
    await user.click(screen.getByRole('checkbox'));
    expect(closeBtn.disabled).toBe(false);
    await user.click(closeBtn);

    // Adding a second passkey when strong factor already exists hides the first-factor notice and skips recovery dialog when empty.
    cleanup();
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: false,
      passkeyCount: 1,
      recoveryCodesRemaining: 10,
    });
    mocks.listPasskeys.mockResolvedValue({
      items: [{ id: 'pky_1', nickname: 'MacBook Touch ID', backupState: true }],
    });
    mocks.finishPasskeyRegistration.mockResolvedValueOnce({
      passkey: { id: 'pky_2', nickname: 'YubiKey' },
      recoveryCodes: [],
    });

    renderMfaCard();
    await user.click(await screen.findByRole('button', { name: 'Add Passkey' }));
    const secondDialog = await screen.findByRole('dialog');
    expect(
      within(secondDialog).queryByText(
        'Once added, this passkey signs you in directly, and other sign-in methods will require verifying with this passkey or a recovery code.',
      ),
    ).toBeNull();
    await user.type(within(secondDialog).getByLabelText('Passkey nickname'), 'YubiKey');
    await user.click(within(secondDialog).getByRole('button', { name: 'Add Passkey' }));

    await waitFor(() => {
      expect(mocks.finishPasskeyRegistration).toHaveBeenCalledTimes(2);
    });
    expect(screen.queryByText('Save your recovery codes')).toBeNull();
  });

  it('exposes account-level recovery codes for pure-passkey accounts and handles zero remaining codes plus TOTP after passkey', async () => {
    const user = userEvent.setup();
    mocks.getSiteMeta.mockResolvedValue(PASSKEY_SITE_META);
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: false,
      passkeyCount: 1,
      recoveryCodesRemaining: 0,
    });
    mocks.regenerateRecoveryCodes.mockResolvedValueOnce({
      recoveryCodes: ['GENR-1111-2222-3333'],
    });

    renderMfaCard();

    expect(await screen.findByText('Recovery codes')).toBeTruthy();
    expect(screen.getByText('No recovery codes remaining')).toBeTruthy();

    // Generating when 0 remain triggers mutation directly without a destructive overwrite AlertDialog.
    await user.click(screen.getByRole('button', { name: 'Generate recovery codes' }));
    expect(screen.queryByRole('alertdialog')).toBeNull();
    expect(await screen.findByText('GENR-1111-2222-3333')).toBeTruthy();

    // Enabling TOTP on an account that already has recovery codes returns empty list and closes cleanly.
    cleanup();
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: false,
      passkeyCount: 1,
      recoveryCodesRemaining: 10,
    });
    mocks.beginTOTPEnrollment.mockResolvedValueOnce({
      secretBase32: 'JBSWY3DPEHPK3PXP',
      otpauthUri: 'otpauth://totp/Memoh:alice@example.com?secret=JBSWY3DPEHPK3PXP&issuer=Memoh',
    });
    mocks.confirmTOTPEnrollment.mockResolvedValueOnce({
      recoveryCodes: [],
    });

    renderMfaCard();
    await user.click(await screen.findByRole('button', { name: 'Set up TOTP' }));
    const otpGroup = await screen.findByLabelText('Authenticator code');
    const slots = within(otpGroup).getAllByRole('textbox');
    if (slots[0]) {
      await user.click(slots[0]);
    }
    await user.paste('123456');
    await user.click(screen.getByRole('button', { name: 'Confirm' }));

    await waitFor(() => {
      expect(mocks.confirmTOTPEnrollment).toHaveBeenCalledWith({ code: '123456' });
    });
    expect(screen.queryByText('Save your recovery codes')).toBeNull();
  });

  it('does not flash the TOTP setup intro behind recovery codes when completing autoOpenSetup deep link', async () => {
    const user = userEvent.setup();
    const onSetupModalDismiss = vi.fn<() => void>();
    mocks.beginTOTPEnrollment.mockResolvedValueOnce({
      secretBase32: 'JBSWY3DPEHPK3PXP',
      otpauthUri: 'otpauth://totp/Memoh:alice@example.com?secret=JBSWY3DPEHPK3PXP&issuer=Memoh',
    });
    mocks.confirmTOTPEnrollment.mockResolvedValueOnce({
      recoveryCodes: ['DEEP-1111-2222-3333'],
    });

    // Keep autoOpenSetup=true and totpEnabled=false during confirmation to simulate async router/query settling.
    renderMfaCard({ autoOpenSetup: true, onSetupModalDismiss });

    const introDialog = await screen.findByRole('dialog');
    await user.click(within(introDialog).getByRole('button', { name: 'Set up TOTP' }));

    const otpGroup = await screen.findByLabelText('Authenticator code');
    const slots = within(otpGroup).getAllByRole('textbox');
    if (slots[0]) {
      await user.click(slots[0]);
    }
    await user.paste('654321');
    await user.click(screen.getByRole('button', { name: 'Confirm' }));

    expect(await screen.findByText('DEEP-1111-2222-3333')).toBeTruthy();
    expect(onSetupModalDismiss).toHaveBeenCalled();
    // Only the recovery codes dialog should be mounted (no Setup Intro dialog overlapping behind it).
    expect(screen.getAllByRole('dialog')).toHaveLength(1);
    expect(screen.queryByText('Save your recovery codes')).toBeTruthy();
  });

  it('renders Passkeys and MFA as sibling sections while keeping dynamic recovery counts masked from Sentry unmasking', async () => {
    mocks.getSiteMeta.mockResolvedValue(PASSKEY_SITE_META);
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: false,
      passkeyCount: 1,
      recoveryCodesRemaining: 7,
    });
    mocks.listPasskeys.mockResolvedValue({
      items: [{ id: 'pky_1', nickname: 'Work MacBook', backupState: true }],
    });

    const { container } = renderMfaCard();

    const mfaAnchor = container.querySelector('[data-deeplink-anchor="account.security.mfa"]');
    const passkeysAnchor = container.querySelector('[data-deeplink-anchor="account.security.passkeys"]');
    expect(mfaAnchor).toBeTruthy();
    expect(passkeysAnchor).toBeTruthy();
    expect(mfaAnchor?.contains(passkeysAnchor ?? null)).toBe(false);
    expect(passkeysAnchor?.contains(mfaAnchor ?? null)).toBe(false);

    const passkeysHeading = screen.getByRole('heading', { name: 'Passkeys' });
    const recoveryLabel = await screen.findByText('Recovery codes');
    const recoveryCount = screen.getByText('7 remaining');
    const syncedBadge = await screen.findByText('Synced');
    expect(passkeysHeading).toBeTruthy();
    expect(recoveryLabel.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(syncedBadge.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(recoveryCount.closest('[data-sentry-unmask]')).toBeNull();
  });

  it('warns and promotes regeneration when the last recovery code has been used', async () => {
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: true,
      passkeyCount: 0,
      recoveryCodesRemaining: 0,
    });

    renderMfaCard();

    const notice = await screen.findByText(getMessages('en-US').account_recoveryCodesExhaustedNotice());
    const mfaAnchor = document.querySelector('[data-deeplink-anchor="account.security.mfa"]');
    expect(mfaAnchor?.contains(notice)).toBe(true);
    expect(screen.getByRole('button', { name: 'Generate recovery codes' })).toBeTruthy();

    cleanup();
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: true,
      passkeyCount: 0,
      recoveryCodesRemaining: 3,
    });
    renderMfaCard();
    expect(await screen.findByText('3 remaining')).toBeTruthy();
    expect(screen.queryByText(getMessages('en-US').account_recoveryCodesExhaustedNotice())).toBeNull();
  });

  it('labels passkey timestamps and renames a passkey through the rename dialog', async () => {
    const user = userEvent.setup();
    mocks.listPasskeys.mockResolvedValue({
      items: [
        {
          id: 'pk_used',
          nickname: 'Office YubiKey',
          backupState: false,
          createdAt: timestampFromDate(new Date('2026-01-02T03:04:00Z')),
          lastUsedAt: timestampFromDate(new Date('2026-03-04T05:06:00Z')),
        },
        {
          id: 'pk_new',
          nickname: 'Phone',
          backupState: true,
          createdAt: timestampFromDate(new Date('2026-02-03T04:05:00Z')),
        },
      ],
    });
    mocks.renamePasskey.mockResolvedValueOnce({ passkey: { id: 'pk_new', nickname: 'Pixel 9' } });

    renderMfaCard();

    expect(await screen.findByText(/^Last used /)).toBeTruthy();
    expect(screen.getByText(/^Added /)).toBeTruthy();

    const renameButtons = screen.getAllByRole('button', { name: 'Rename' });
    expect(renameButtons).toHaveLength(2);
    const phoneRename = renameButtons[1];
    if (phoneRename) {
      await user.click(phoneRename);
    }
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText('Rename passkey')).toBeTruthy();
    const input = within(dialog).getByLabelText<HTMLInputElement>('Passkey nickname');
    expect(input.value).toBe('Phone');
    expect(input.maxLength).toBe(256);
    await user.clear(input);
    await user.type(input, '  Pixel 9 ');
    await user.click(within(dialog).getByRole('button', { name: 'Save' }));

    await waitFor(() => {
      expect(mocks.renamePasskey).toHaveBeenCalledWith({ passkeyId: 'pk_new', nickname: 'Pixel 9' });
    });
    await waitFor(() => {
      expect(screen.queryByRole('dialog')).toBeNull();
    });
  });

  it('names the target passkey and warns before deleting the last strong factor, closing on anti-lockout', async () => {
    const user = userEvent.setup();
    const en = getMessages('en-US');
    mocks.getSiteMeta.mockResolvedValue(PASSKEY_SITE_META);
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: false,
      totpEnabled: false,
      passkeyCount: 1,
      recoveryCodesRemaining: 6,
    });
    mocks.listPasskeys.mockResolvedValue({
      items: [{ id: 'pk_only', nickname: 'Only Laptop', backupState: false }],
    });
    mocks.deletePasskey.mockRejectedValueOnce(makeAntiLockoutError());

    renderMfaCard();

    await user.click(await screen.findByRole('button', { name: 'Delete' }));
    const confirmDialog = await screen.findByRole('alertdialog');
    expect(within(confirmDialog).getByText('Only Laptop')).toBeTruthy();
    expect(within(confirmDialog).getByText(en.account_lastStrongFactorWarning())).toBeTruthy();

    await user.click(within(confirmDialog).getByRole('button', { name: 'Delete' }));
    await waitFor(() => {
      expect(mocks.deletePasskey).toHaveBeenCalledWith({ passkeyId: 'pk_only' });
    });
    await waitFor(() => {
      expect(screen.queryByRole('alertdialog')).toBeNull();
    });
  });

  it('omits the last-factor warning while another strong factor remains and warns when disabling the last TOTP', async () => {
    const user = userEvent.setup();
    const en = getMessages('en-US');
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: true,
      passkeyCount: 1,
      recoveryCodesRemaining: 6,
    });
    mocks.listPasskeys.mockResolvedValue({
      items: [{ id: 'pk_1', nickname: 'Desk Key', backupState: false }],
    });

    renderMfaCard();

    await user.click(await screen.findByRole('button', { name: 'Delete' }));
    const deleteDialog = await screen.findByRole('alertdialog');
    expect(within(deleteDialog).queryByText(en.account_lastStrongFactorWarning())).toBeNull();
    await user.click(within(deleteDialog).getByRole('button', { name: 'Cancel' }));

    cleanup();
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: true,
      passkeyCount: 0,
      recoveryCodesRemaining: 6,
    });
    mocks.listPasskeys.mockResolvedValue({ items: [] });
    renderMfaCard();

    await user.click(await screen.findByRole('button', { name: 'Disable TOTP' }));
    const disableDialog = await screen.findByRole('alertdialog');
    expect(within(disableDialog).getByText(en.account_lastStrongFactorWarning())).toBeTruthy();
  });

  it('hides the empty Passkeys section when the server disables passkeys and hints when the browser lacks WebAuthn', async () => {
    const en = getMessages('en-US');
    const { container } = renderMfaCard();
    expect(await screen.findByText('TOTP authenticator')).toBeTruthy();
    await waitFor(() => {
      expect(mocks.getSiteMeta).toHaveBeenCalled();
    });
    await waitFor(() => {
      expect(container.querySelector('[data-deeplink-anchor="account.security.passkeys"]')).toBeNull();
    });

    cleanup();
    mocks.getSiteMeta.mockResolvedValue(PASSKEY_SITE_META);
    mocks.supportsWebAuthn.mockReturnValue(false);
    renderMfaCard();
    expect(await screen.findByText(en.account_passkeyUnsupportedBrowserHint())).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Add Passkey' })).toBeNull();
  });

  it('lays recovery codes out in a single column on narrow screens without clipping', async () => {
    const user = userEvent.setup();
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: true,
      passkeyCount: 0,
      recoveryCodesRemaining: 0,
    });
    mocks.regenerateRecoveryCodes.mockResolvedValueOnce({
      recoveryCodes: ['ABCD-EFGH-IJKL-MNOP', 'QRST-UVWX-YZ23-4567'],
    });

    renderMfaCard();
    await user.click(await screen.findByRole('button', { name: 'Generate recovery codes' }));

    const code = await screen.findByText('ABCD-EFGH-IJKL-MNOP');
    expect(code.className).not.toContain('truncate');
    const grid = code.parentElement;
    expect(grid?.className).toContain('grid-cols-1');
    expect(grid?.className).toContain('sm:grid-cols-2');
  });

  it('shows a subtle backup-factor hint only when exactly one strong factor is enrolled', async () => {
    const en = getMessages('en-US');

    // 1 passkey, no TOTP -> hint shown.
    mocks.getSiteMeta.mockResolvedValue(PASSKEY_SITE_META);
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: false,
      passkeyCount: 1,
      recoveryCodesRemaining: 10,
    });
    mocks.listPasskeys.mockResolvedValue({
      items: [{ id: 'pk_1', nickname: 'Laptop', backupState: false }],
    });
    renderMfaCard();
    expect(await screen.findByText(en.account_singleFactorBackupHint())).toBeTruthy();

    // TOTP only, 0 passkeys -> hint shown.
    cleanup();
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: true,
      passkeyCount: 0,
      recoveryCodesRemaining: 10,
    });
    mocks.listPasskeys.mockResolvedValue({ items: [] });
    renderMfaCard();
    expect(await screen.findByText(en.account_singleFactorBackupHint())).toBeTruthy();

    // TOTP + 1 passkey (2 strong factors) -> hint hidden.
    cleanup();
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: true,
      passkeyCount: 1,
      recoveryCodesRemaining: 10,
    });
    mocks.listPasskeys.mockResolvedValue({
      items: [{ id: 'pk_1', nickname: 'Laptop', backupState: false }],
    });
    renderMfaCard();
    expect(await screen.findByText('Laptop')).toBeTruthy();
    expect(screen.queryByText(en.account_singleFactorBackupHint())).toBeNull();
  });

  it('excludes disabled-WebAuthn passkeys from strong-factor and recovery-code logic while keeping them deletable', async () => {
    const user = userEvent.setup();
    const en = getMessages('en-US');

    // WebAuthn disabled, 0 TOTP, 1 stranded passkey: passkey row remains deletable,
    // but Recovery Codes row and single-factor backup hint must stay hidden.
    mocks.getSiteMeta.mockResolvedValue({ edition: 'oss', capabilities: { features: [] } });
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: false,
      passkeyCount: 1,
      recoveryCodesRemaining: 5,
    });
    mocks.listPasskeys.mockResolvedValue({
      items: [{ id: 'pk_stranded', nickname: 'Old Key', backupState: false }],
    });
    renderMfaCard();

    expect(await screen.findByText('Old Key')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Delete' })).toBeTruthy();
    await waitFor(() => {
      expect(mocks.getSiteMeta).toHaveBeenCalled();
      expect(screen.queryByText(en.account_recoveryCodesLabel())).toBeNull();
      expect(screen.queryByText(en.account_singleFactorBackupHint())).toBeNull();
    });

    // WebAuthn disabled, TOTP enabled + 1 stranded passkey: TOTP is the sole usable strong factor,
    // so single-factor backup hint appears and Disable TOTP warns about purging recovery codes.
    cleanup();
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: true,
      passkeyCount: 1,
      recoveryCodesRemaining: 5,
    });
    renderMfaCard();

    expect(await screen.findByText(en.account_singleFactorBackupHint())).toBeTruthy();
    await user.click(screen.getByRole('button', { name: 'Disable TOTP' }));
    const disableDialog = await screen.findByRole('alertdialog');
    expect(within(disableDialog).getByText(en.account_lastStrongFactorWarning())).toBeTruthy();
  });
});
