import { timestampFromDate } from '@bufbuild/protobuf/wkt';
import { MemohApiError, TenancyMode } from '@memoh/api-sdk';
import { UiLabelsProvider } from '@memoh/ui';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { toast } from 'sonner';
import { StepUpProvider } from '#features/auth/StepUpProvider';
import { STEP_UP_REQUIRED_CODE } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { getMessages, setActiveLocale } from '#shared/i18n';
import type * as WebAuthnModule from '#shared/lib/webauthn';
import { MfaPasskeyCard } from './MfaPasskeyCard';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  getMFAStatus: vi.fn<() => Promise<unknown>>(),
  setLoginMFA: vi.fn<(req: unknown) => Promise<unknown>>(),
  completeLoginMFAWithRecoveryCode: vi.fn<(req: unknown) => Promise<unknown>>(),
  listPasskeys: vi.fn<() => Promise<unknown>>(),
  beginTOTPEnrollment: vi.fn<() => Promise<unknown>>(),
  confirmTOTPEnrollment: vi.fn<(req: unknown) => Promise<unknown>>(),
  disableTOTP: vi.fn<() => Promise<unknown>>(),
  regenerateRecoveryCodes: vi.fn<() => Promise<unknown>>(),
  beginPasskeyRegistration: vi.fn<() => Promise<unknown>>(),
  finishPasskeyRegistration: vi.fn<(req: unknown) => Promise<unknown>>(),
  deletePasskey: vi.fn<(req: unknown) => Promise<unknown>>(),
  renamePasskey: vi.fn<(req: unknown) => Promise<unknown>>(),
  beginStepUp: vi.fn<(req?: unknown) => Promise<unknown>>(),
  verifyStepUp: vi.fn<(req: unknown) => Promise<unknown>>(),
  beginPasskeyStepUp: vi.fn<() => Promise<unknown>>(),
  finishPasskeyStepUp: vi.fn<(req: unknown) => Promise<unknown>>(),
  qrToDataURL: vi.fn<(value: string, options: unknown) => Promise<string>>(),
  supportsWebAuthn: vi.fn<() => boolean>(),
  performPasskeyRegistration: vi.fn<(optionsJson: string) => Promise<string>>(),
  performPasskeyAssertion: vi.fn<(optionsJson: string) => Promise<string>>(),
  signalAllAcceptedPasskeyCredentials:
    vi.fn<(rpId: string, userId: string, credentialIds: readonly string[]) => Promise<void>>(),
}));

vi.mock('#shared/api/clients', () => ({
  siteClient: { getSiteMeta: mocks.getSiteMeta },
  accountClient: {
    getMFAStatus: mocks.getMFAStatus,
    setLoginMFA: mocks.setLoginMFA,
    completeLoginMFAWithRecoveryCode: mocks.completeLoginMFAWithRecoveryCode,
    listPasskeys: mocks.listPasskeys,
    beginTOTPEnrollment: mocks.beginTOTPEnrollment,
    confirmTOTPEnrollment: mocks.confirmTOTPEnrollment,
    disableTOTP: mocks.disableTOTP,
    regenerateRecoveryCodes: mocks.regenerateRecoveryCodes,
    beginPasskeyRegistration: mocks.beginPasskeyRegistration,
    finishPasskeyRegistration: mocks.finishPasskeyRegistration,
    deletePasskey: mocks.deletePasskey,
    renamePasskey: mocks.renamePasskey,
    beginStepUp: mocks.beginStepUp,
    verifyStepUp: mocks.verifyStepUp,
    beginPasskeyStepUp: mocks.beginPasskeyStepUp,
    finishPasskeyStepUp: mocks.finishPasskeyStepUp,
  },
}));

vi.mock('#shared/lib/webauthn', async () => {
  const actual = await vi.importActual<typeof WebAuthnModule>('#shared/lib/webauthn');
  return {
    supportsWebAuthn: mocks.supportsWebAuthn,
    performPasskeyRegistration: mocks.performPasskeyRegistration,
    performPasskeyAssertion: mocks.performPasskeyAssertion,
    signalAllAcceptedPasskeyCredentials: mocks.signalAllAcceptedPasskeyCredentials,
    userIdToWebAuthnHandle: actual.userIdToWebAuthnHandle,
  };
});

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
    webauthnRpId: 'memoh.example',
  },
};

function makeApiError(code: string, kind: MemohApiError['kind'], status: number): MemohApiError {
  return new MemohApiError({
    code,
    kind,
    status,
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

function makeAntiLockoutError(): MemohApiError {
  return makeApiError('iam.anti_lockout', 'failed_precondition', 412);
}

function makeStepUpRequiredError(): MemohApiError {
  return makeApiError(STEP_UP_REQUIRED_CODE, 'permission_denied', 403);
}

function renderMfaCard(
  props?: {
    readonly autoOpenSetup?: boolean;
    readonly autoOpenPasskeys?: boolean;
    readonly onSetupModalDismiss?: () => void;
    readonly withStepUp?: boolean;
  },
  queryClient?: QueryClient,
) {
  const qc =
    queryClient ??
    new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });

  const content = <MfaPasskeyCard {...props} />;

  return {
    qc,
    ...render(
      <QueryClientProvider client={qc}>
        <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>
          {props?.withStepUp ? <StepUpProvider>{content}</StepUpProvider> : content}
        </UiLabelsProvider>
      </QueryClientProvider>,
    ),
  };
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
    mocks.signalAllAcceptedPasskeyCredentials.mockResolvedValue(undefined);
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
    const manageButton = await screen.findByRole('button', { name: 'Manage' });

    expect(setupButton.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(totpRowLabel.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(manageButton.closest('[data-sentry-unmask]')).toBeTruthy();

    await user.click(manageButton);
    const manageDialog = await screen.findByRole('dialog', { name: 'Passkeys' });
    const passkeyName = within(manageDialog).getByText('Alice Personal YubiKey');
    expect(passkeyName.closest('[data-sentry-unmask]')).toBeNull();
    expect(within(manageDialog).getByRole('button', { name: 'Done' }).closest('[data-sentry-unmask]')).toBeTruthy();
    await user.click(within(manageDialog).getByRole('button', { name: 'Done' }));

    await user.click(setupButton);

    const qrImg = await screen.findByRole<HTMLImageElement>('img', { name: 'Set up TOTP' });
    expect(qrImg.hasAttribute('data-sentry-unblock')).toBe(false);
    expect(qrImg.closest('[data-sentry-block]')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Confirm' }).closest('[data-sentry-unmask]')).toBeTruthy();
  });

  it('localizes recovery codes status and confirms passkey deletion via AlertDialog inside the manage dialog without a Synced badge', async () => {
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
    expect(screen.getByText(ja.account_passkeysCountOne())).toBeTruthy();

    await user.click(screen.getByRole('button', { name: ja.account_managePasskeys() }));
    const manageDialog = await screen.findByRole('dialog', { name: ja.account_passkeysSection() });
    const passkeyName = within(manageDialog).getByText('MacBook Pro');
    expect(passkeyName).toBeTruthy();
    expect(passkeyName.parentElement?.children).toHaveLength(1);

    await user.click(within(manageDialog).getByRole('button', { name: ja.common_delete() }));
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

    const en = getMessages('en-US');
    await user.click(await screen.findByRole('button', { name: 'Add Passkey' }));
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText(en.account_passkeyFirstFactorNotice())).toBeTruthy();
    expect(within(dialog).getByText(en.account_passkeyNewPhoneHint())).toBeTruthy();

    await user.type(within(dialog).getByLabelText('Passkey nickname'), 'MacBook Touch ID');
    await user.click(within(dialog).getByRole('button', { name: 'Add Passkey' }));

    await waitFor(() => {
      expect(mocks.finishPasskeyRegistration).toHaveBeenCalledWith({
        challengeId: 'chl_pk_1',
        nickname: 'MacBook Touch ID',
        credentialCreationResponseJson: '{"id":"cred_1"}',
        requireLoginMfa: false,
      });
    });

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
      loginMfaEnabled: false,
    });
    mocks.listPasskeys.mockResolvedValue({
      items: [{ id: 'pky_1', nickname: 'MacBook Touch ID', backupState: true }],
    });
    mocks.finishPasskeyRegistration.mockResolvedValueOnce({
      passkey: { id: 'pky_2', nickname: 'YubiKey' },
      recoveryCodes: [],
    });

    renderMfaCard();
    await user.click(await screen.findByRole('button', { name: 'Manage' }));
    const manageDialog = await screen.findByRole('dialog', { name: 'Passkeys' });
    expect(within(manageDialog).getByText(en.account_passkeyNewPhoneHint())).toBeTruthy();
    await user.click(within(manageDialog).getByRole('button', { name: 'Add Passkey' }));
    const secondDialog = await screen.findByRole('dialog', { name: 'Add Passkey' });
    expect(within(secondDialog).queryByText(en.account_passkeyFirstFactorNotice())).toBeNull();
    await user.type(within(secondDialog).getByLabelText('Passkey nickname'), 'YubiKey');
    await user.click(within(secondDialog).getByRole('button', { name: 'Add Passkey' }));

    await waitFor(() => {
      expect(mocks.finishPasskeyRegistration).toHaveBeenCalledTimes(2);
      expect(mocks.finishPasskeyRegistration).toHaveBeenLastCalledWith({
        challengeId: 'chl_pk_1',
        nickname: 'YubiKey',
        credentialCreationResponseJson: '{"id":"cred_1"}',
        requireLoginMfa: false,
      });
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

  it('folds Passkeys into the MFA section with masked dynamic counts and opens the focused Passkeys manage dialog', async () => {
    const user = userEvent.setup();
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
    expect(mfaAnchor?.contains(passkeysAnchor ?? null)).toBe(true);
    expect(screen.queryByRole('heading', { name: 'Passkeys' })).toBeNull();

    const recoveryLabel = await screen.findByText('Recovery codes');
    const recoveryCount = screen.getByText('7 remaining');
    const passkeyCount = await screen.findByText('1 passkey');
    expect(recoveryLabel.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(recoveryCount.closest('[data-sentry-unmask]')).toBeNull();
    expect(passkeyCount.closest('[data-sentry-unmask]')).toBeNull();

    await user.click(screen.getByRole('button', { name: 'Manage' }));
    const manageDialog = await screen.findByRole('dialog', { name: 'Passkeys' });
    expect(within(manageDialog).getByText('Work MacBook')).toBeTruthy();
    expect(within(manageDialog).queryByText('Synced')).toBeNull();
    await user.click(within(manageDialog).getByRole('button', { name: 'Done' }));
    await waitFor(() => {
      expect(screen.queryByRole('dialog', { name: 'Passkeys' })).toBeNull();
    });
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

    expect(await screen.findByText('2 passkeys')).toBeTruthy();
    await user.click(screen.getByRole('button', { name: 'Manage' }));
    const manageDialog = await screen.findByRole('dialog', { name: 'Passkeys' });

    expect(within(manageDialog).getByText(/^Last used /)).toBeTruthy();
    expect(within(manageDialog).getByText(/^Added /)).toBeTruthy();

    const renameButtons = within(manageDialog).getAllByRole('button', { name: 'Rename' });
    expect(renameButtons).toHaveLength(2);
    const phoneRename = renameButtons[1];
    if (phoneRename) {
      await user.click(phoneRename);
    }
    const dialog = await screen.findByRole('dialog', { name: 'Rename passkey' });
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
      expect(screen.queryByRole('dialog', { name: 'Rename passkey' })).toBeNull();
    });
    expect(screen.getByRole('dialog', { name: 'Passkeys' })).toBeTruthy();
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

    await user.click(await screen.findByRole('button', { name: 'Manage' }));
    const manageDialog = await screen.findByRole('dialog', { name: 'Passkeys' });
    await user.click(within(manageDialog).getByRole('button', { name: 'Delete' }));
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

    await user.click(await screen.findByRole('button', { name: 'Manage' }));
    const manageDialog = await screen.findByRole('dialog', { name: 'Passkeys' });
    await user.click(within(manageDialog).getByRole('button', { name: 'Delete' }));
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

  it('handles passkey list load error with Retry and autoOpenPasskeys refresh error / empty / unsupported states', async () => {
    const user = userEvent.setup();
    const en = getMessages('en-US');
    mocks.getSiteMeta.mockResolvedValue(PASSKEY_SITE_META);
    mocks.listPasskeys.mockRejectedValueOnce(new Error('network down'));

    renderMfaCard();

    expect(await screen.findByText(en.account_passkeysLoadError())).toBeTruthy();
    const retryBtn = screen.getByRole('button', { name: 'Retry' });
    expect(retryBtn.closest('[data-sentry-unmask]')).toBeTruthy();

    mocks.listPasskeys.mockResolvedValueOnce({ items: [] });
    await user.click(retryBtn);
    expect(await screen.findByRole('button', { name: 'Add Passkey' })).toBeTruthy();

    // autoOpenPasskeys opens the focused dialog directly and shows unsupported-browser notice beneath existing keys.
    cleanup();
    mocks.supportsWebAuthn.mockReturnValue(false);
    mocks.listPasskeys.mockResolvedValue({
      items: [{ id: 'pk_1', nickname: 'Laptop', backupState: false }],
    });
    const { qc } = renderMfaCard({ autoOpenPasskeys: true });

    const manageDialog = await screen.findByRole('dialog', { name: 'Passkeys' });
    expect(await within(manageDialog).findByText('Laptop')).toBeTruthy();
    expect(within(manageDialog).getByText(en.account_passkeyUnsupportedBrowserHint())).toBeTruthy();
    expect(within(manageDialog).queryByRole('button', { name: 'Add Passkey' })).toBeNull();
    expect(within(manageDialog).getByRole('button', { name: 'Done' })).toBeTruthy();

    // Background refresh failure inside the manage dialog keeps loaded passkeys and shows InlineRefreshErrorBanner.
    mocks.listPasskeys.mockRejectedValueOnce(new Error('refresh failed'));
    await qc.invalidateQueries({ queryKey: portalQueryKeys.passkeys });
    expect(await within(manageDialog).findByRole('button', { name: 'Retry' })).toBeTruthy();
    expect(within(manageDialog).getByText('Laptop')).toBeTruthy();
  });

  it('excludes disabled-WebAuthn passkeys from strong-factor and recovery-code logic while keeping them deletable', async () => {
    const user = userEvent.setup();
    const en = getMessages('en-US');

    // WebAuthn disabled, 0 TOTP, 1 stranded passkey: passkey remains manageable and deletable,
    // while Recovery Codes row stays hidden.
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

    await user.click(await screen.findByRole('button', { name: 'Manage' }));
    const manageDialog = await screen.findByRole('dialog', { name: 'Passkeys' });
    expect(within(manageDialog).getByText('Old Key')).toBeTruthy();
    expect(within(manageDialog).getByRole('button', { name: 'Delete' })).toBeTruthy();
    expect(within(manageDialog).queryByRole('button', { name: 'Add Passkey' })).toBeNull();
    await user.click(within(manageDialog).getByRole('button', { name: 'Done' }));
    await waitFor(() => {
      expect(mocks.getSiteMeta).toHaveBeenCalled();
      expect(screen.queryByText(en.account_recoveryCodesLabel())).toBeNull();
    });

    // WebAuthn disabled, TOTP enabled + 1 stranded passkey: TOTP is the sole usable strong factor,
    // so Disable TOTP warns about purging recovery codes.
    cleanup();
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: true,
      passkeyCount: 1,
      recoveryCodesRemaining: 5,
    });
    renderMfaCard();

    await user.click(await screen.findByRole('button', { name: 'Disable TOTP' }));
    const disableDialog = await screen.findByRole('alertdialog');
    expect(within(disableDialog).getByText(en.account_lastStrongFactorWarning())).toBeTruthy();
  });

  it('displays AAGUID authenticator badges, optically balanced Apple SVG, and signals accepted credentials on load and after deletion', async () => {
    const user = userEvent.setup();
    const testUserHandle = 'AQEBAQEBAQEBAQEBAQEBAQ';
    mocks.getSiteMeta.mockResolvedValue(PASSKEY_SITE_META);
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: true,
      passkeyCount: 3,
      recoveryCodesRemaining: 6,
    });
    mocks.listPasskeys
      .mockResolvedValueOnce({
        webauthnUserId: testUserHandle,
        items: [
          {
            id: 'pk_apple',
            credentialId: 'cred_apple_1',
            nickname: 'MacBook Pro',
            aaguid: 'fbfc3007-154e-4ecc-8c0b-6e020557d7bd',
            backupState: true,
          },
          {
            id: 'pk_1p',
            credentialId: 'cred_1p_2',
            nickname: 'Vault Key',
            aaguid: 'bada5566-a7aa-401f-bd96-45619a55120d',
            backupState: true,
          },
          {
            id: 'pk_unknown',
            credentialId: 'cred_unknown_3',
            nickname: 'Custom Key',
            aaguid: '00000000-0000-0000-0000-000000000000',
            backupState: false,
          },
        ],
      })
      .mockResolvedValueOnce({
        webauthnUserId: testUserHandle,
        items: [
          {
            id: 'pk_1p',
            credentialId: 'cred_1p_2',
            nickname: 'Vault Key',
            aaguid: 'bada5566-a7aa-401f-bd96-45619a55120d',
            backupState: true,
          },
          {
            id: 'pk_unknown',
            credentialId: 'cred_unknown_3',
            nickname: 'Custom Key',
            aaguid: '00000000-0000-0000-0000-000000000000',
            backupState: false,
          },
        ],
      });
    mocks.deletePasskey.mockResolvedValueOnce({});

    renderMfaCard();

    // Signal API fires immediately on list load before the manage dialog is even opened.
    await waitFor(() => {
      expect(mocks.signalAllAcceptedPasskeyCredentials).toHaveBeenCalledWith('memoh.example', testUserHandle, [
        'cred_apple_1',
        'cred_1p_2',
        'cred_unknown_3',
      ]);
    });

    await user.click(await screen.findByRole('button', { name: 'Manage' }));
    const manageDialog = await screen.findByRole('dialog', { name: 'Passkeys' });

    const icloudBadge = within(manageDialog).getByText('iCloud Keychain');
    expect(icloudBadge.closest('[data-sentry-unmask]')).toBeTruthy();
    expect(within(manageDialog).getByText('1Password')).toBeTruthy();
    expect(within(manageDialog).getByText('Custom Key')).toBeTruthy();
    expect(within(manageDialog).queryByText('Synced')).toBeNull();
    const appleSvg = manageDialog.querySelector('svg[viewBox="3.45 3.3 17.5 17.5"]');
    expect(appleSvg).toBeTruthy();

    // Deleting the Apple passkey immediately signals the remaining accepted credentials.
    const deleteButtons = within(manageDialog).getAllByRole('button', { name: 'Delete' });
    await user.click(deleteButtons[0]!);
    const confirmDialog = await screen.findByRole('alertdialog');
    await user.click(within(confirmDialog).getByRole('button', { name: 'Delete' }));

    await waitFor(() => {
      expect(mocks.signalAllAcceptedPasskeyCredentials).toHaveBeenLastCalledWith('memoh.example', testUserHandle, [
        'cred_1p_2',
        'cred_unknown_3',
      ]);
    });
  });

  it('derives the WebAuthn user handle from cached GetMe user.id when ListPasskeys omits webauthnUserId', async () => {
    const user = userEvent.setup();
    mocks.getSiteMeta.mockResolvedValue(PASSKEY_SITE_META);
    mocks.listPasskeys.mockResolvedValueOnce({
      items: [
        {
          id: 'pk_yubi',
          credentialId: 'cred_yubi_1',
          nickname: 'Work Key',
          aaguid: '2fc0579f-8113-47ea-b116-bb5a8db9202a',
          backupState: false,
        },
      ],
    });
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    qc.setQueryData(portalQueryKeys.me, {
      user: { id: 'usr_01h455vb4pex5vsknk084sn02q', email: 'alice@example.com' },
    });

    renderMfaCard(undefined, qc);

    await waitFor(() => {
      expect(mocks.signalAllAcceptedPasskeyCredentials).toHaveBeenCalledWith(
        'memoh.example',
        'AYkKXayWd0u8zrMCCZqAVw',
        ['cred_yubi_1'],
      );
    });

    await user.click(await screen.findByRole('button', { name: 'Manage' }));
    const manageDialog = await screen.findByRole('dialog', { name: 'Passkeys' });
    expect(within(manageDialog).getByText('YubiKey 5 NFC')).toBeTruthy();
  });

  it('hides the login MFA toggle and recovery verification entry while loading or when an older server omits loginMfaEnabled', async () => {
    const en = getMessages('en-US');
    let resolveMfa!: (val: unknown) => void;
    mocks.getSiteMeta.mockResolvedValue(PASSKEY_SITE_META);
    mocks.getMFAStatus.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveMfa = resolve;
        }),
    );

    renderMfaCard();

    // While pending, never falsely show the toggle as off.
    expect(screen.queryByRole('switch', { name: en.account_loginMfaLabel() })).toBeNull();
    expect(screen.queryByRole('button', { name: en.account_recoveryVerifyAction() })).toBeNull();

    // Legacy backend omitting loginMfaEnabled keeps both new controls hidden rather than inferring disabled.
    resolveMfa({
      hasPassword: true,
      totpEnabled: false,
      passkeyCount: 1,
      recoveryCodesRemaining: 6,
    });
    expect(await screen.findByText(en.account_recoveryCodesLabel())).toBeTruthy();
    expect(screen.queryByRole('switch', { name: en.account_loginMfaLabel() })).toBeNull();
    expect(screen.queryByRole('button', { name: en.account_recoveryVerifyAction() })).toBeNull();
  });

  it('disables the login MFA switch with setup instructions when no usable strong factor exists', async () => {
    const en = getMessages('en-US');
    mocks.getSiteMeta.mockResolvedValue(PASSKEY_SITE_META);
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: false,
      passkeyCount: 0,
      recoveryCodesRemaining: 0,
      loginMfaEnabled: false,
    });

    renderMfaCard();

    const toggle = await screen.findByRole('switch', { name: en.account_loginMfaLabel() });
    expect(toggle.getAttribute('aria-checked')).toBe('false');
    expect(toggle.getAttribute('aria-disabled') === 'true' || (toggle as HTMLButtonElement).disabled).toBe(true);
    expect(screen.getByText(en.account_loginMfaDescNoFactor())).toBeTruthy();
    expect(screen.queryByRole('button', { name: en.account_recoveryVerifyAction() })).toBeNull();

    // Stranded passkey when WebAuthn is disabled is also treated as no usable strong factor.
    cleanup();
    mocks.getSiteMeta.mockResolvedValue({ edition: 'oss', capabilities: { features: [] } });
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: false,
      passkeyCount: 1,
      recoveryCodesRemaining: 5,
      loginMfaEnabled: false,
    });
    renderMfaCard();

    const strandedToggle = await screen.findByRole('switch', { name: en.account_loginMfaLabel() });
    await waitFor(() => {
      expect(
        strandedToggle.getAttribute('aria-disabled') === 'true' || (strandedToggle as HTMLButtonElement).disabled,
      ).toBe(true);
    });
    expect(screen.getByText(en.account_loginMfaDescNoFactor())).toBeTruthy();
    expect(screen.queryByRole('button', { name: en.account_recoveryVerifyAction() })).toBeNull();
  });

  it('handles enabling login MFA with Step-Up cancel, RPC failure, and Step-Up success without premature UI flips', async () => {
    const user = userEvent.setup();
    const en = getMessages('en-US');
    const errorSpy = vi.spyOn(toast, 'error').mockImplementation(() => '');
    const successSpy = vi.spyOn(toast, 'success').mockImplementation(() => '');

    try {
      mocks.getSiteMeta.mockResolvedValue(PASSKEY_SITE_META);
      mocks.getMFAStatus.mockResolvedValue({
        hasPassword: true,
        totpEnabled: false,
        passkeyCount: 1,
        recoveryCodesRemaining: 0,
        loginMfaEnabled: false,
      });
      mocks.beginStepUp.mockResolvedValue({ methods: ['passkey'], challengeId: '' });
      mocks.beginPasskeyStepUp.mockResolvedValue({ challengeId: 'pk_stepup_1', optionsJson: '{}' });
      mocks.performPasskeyAssertion.mockResolvedValue('{"id":"cred_1"}');
      mocks.finishPasskeyStepUp.mockResolvedValue({});

      // 1. Step-Up cancel keeps switch unchecked and stays silent.
      mocks.setLoginMFA.mockRejectedValueOnce(makeStepUpRequiredError());
      renderMfaCard({ withStepUp: true });

      const toggle = await screen.findByRole('switch', { name: en.account_loginMfaLabel() });
      expect(toggle.getAttribute('aria-checked')).toBe('false');
      expect(screen.getByText(en.account_loginMfaDescDisabled())).toBeTruthy();

      await user.click(toggle);
      const stepUpDialog = await screen.findByRole('dialog', { name: en.stepUp_title() });
      await user.click(within(stepUpDialog).getByRole('button', { name: en.common_cancel() }));
      await waitFor(() => {
        expect(screen.queryByRole('dialog', { name: en.stepUp_title() })).toBeNull();
      });
      expect(toggle.getAttribute('aria-checked')).toBe('false');
      expect(mocks.setLoginMFA).toHaveBeenCalledTimes(1);
      expect(errorSpy).not.toHaveBeenCalled();

      // 2. Direct RPC failure shows localized toast and keeps switch unchecked.
      mocks.setLoginMFA.mockRejectedValueOnce(makeApiError('iam.mfa_invalid', 'unauthenticated', 401));
      await user.click(toggle);
      await waitFor(() => {
        expect(errorSpy).toHaveBeenCalledWith(en.error_code_iam_mfa_invalid());
      });
      expect(toggle.getAttribute('aria-checked')).toBe('false');

      // 3. Step-Up success completes setLoginMFA({ enabled: true }), shows new recovery codes, and refreshes status.
      mocks.setLoginMFA
        .mockRejectedValueOnce(makeStepUpRequiredError())
        .mockResolvedValueOnce({ recoveryCodes: ['LMFA-1111-2222-3333'] });
      mocks.getMFAStatus.mockResolvedValue({
        hasPassword: true,
        totpEnabled: false,
        passkeyCount: 1,
        recoveryCodesRemaining: 10,
        loginMfaEnabled: true,
      });

      await user.click(toggle);
      const verifyDialog = await screen.findByRole('dialog', { name: en.stepUp_title() });
      await user.click(within(verifyDialog).getByRole('button', { name: en.stepUp_passkeyButton() }));

      expect(await screen.findByText('LMFA-1111-2222-3333')).toBeTruthy();
      expect(mocks.setLoginMFA).toHaveBeenLastCalledWith({ enabled: true });
      await user.click(screen.getByRole('checkbox'));
      await user.click(screen.getByRole('button', { name: 'Close' }));
      await waitFor(() => {
        expect(screen.getByRole('switch', { name: en.account_loginMfaLabel() }).getAttribute('aria-checked')).toBe(
          'true',
        );
      });
      expect(screen.getByText(en.account_loginMfaDescEnabled())).toBeTruthy();
      expect(successSpy).toHaveBeenCalledWith(en.common_saved());
    } finally {
      errorSpy.mockRestore();
      successSpy.mockRestore();
    }
  });

  it('requires explicit confirmation and Step-Up to turn off login MFA without removing existing factors', async () => {
    const user = userEvent.setup();
    const en = getMessages('en-US');
    mocks.getSiteMeta.mockResolvedValue(PASSKEY_SITE_META);
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: true,
      passkeyCount: 1,
      recoveryCodesRemaining: 6,
      loginMfaEnabled: true,
    });
    mocks.beginStepUp.mockResolvedValue({ methods: ['totp'], challengeId: '' });
    mocks.verifyStepUp.mockResolvedValue({});

    renderMfaCard({ withStepUp: true });

    const toggle = await screen.findByRole('switch', { name: en.account_loginMfaLabel() });
    expect(toggle.getAttribute('aria-checked')).toBe('true');

    // Clicking off opens confirmation dialog without calling setLoginMFA.
    await user.click(toggle);
    const confirmDialog = await screen.findByRole('alertdialog');
    expect(within(confirmDialog).getByText(en.account_loginMfaDisableConfirmTitle())).toBeTruthy();
    expect(within(confirmDialog).getByText(en.account_loginMfaDisableConfirmDesc())).toBeTruthy();
    expect(mocks.setLoginMFA).not.toHaveBeenCalled();
    expect(toggle.getAttribute('aria-checked')).toBe('true');

    // Canceling confirmation keeps login MFA enabled.
    await user.click(within(confirmDialog).getByRole('button', { name: en.common_cancel() }));
    await waitFor(() => {
      expect(screen.queryByRole('alertdialog')).toBeNull();
    });
    expect(mocks.setLoginMFA).not.toHaveBeenCalled();
    expect(toggle.getAttribute('aria-checked')).toBe('true');

    // Confirming triggers Step-Up, then setLoginMFA({ enabled: false }), refreshing status while retaining TOTP & recovery codes.
    mocks.setLoginMFA.mockRejectedValueOnce(makeStepUpRequiredError()).mockResolvedValueOnce({ recoveryCodes: [] });
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: true,
      passkeyCount: 1,
      recoveryCodesRemaining: 6,
      loginMfaEnabled: false,
    });

    await user.click(toggle);
    const secondConfirm = await screen.findByRole('alertdialog');
    await user.click(within(secondConfirm).getByRole('button', { name: en.account_loginMfaDisableConfirmAction() }));

    const stepUpDialog = await screen.findByRole('dialog', { name: en.stepUp_title() });
    const otpGroup = within(stepUpDialog).getByLabelText(en.stepUp_totpLabel());
    const [firstSlot] = within(otpGroup).getAllByRole('textbox');
    if (firstSlot) {
      await user.click(firstSlot);
    }
    await user.paste('123456');
    await user.click(within(stepUpDialog).getByRole('button', { name: en.stepUp_verify() }));

    await waitFor(() => {
      expect(mocks.setLoginMFA).toHaveBeenLastCalledWith({ enabled: false });
    });
    await waitFor(() => {
      expect(screen.queryByRole('alertdialog')).toBeNull();
      expect(screen.getByRole('switch', { name: en.account_loginMfaLabel() }).getAttribute('aria-checked')).toBe(
        'false',
      );
    });
    expect(screen.getByRole('button', { name: en.account_disableTotp() })).toBeTruthy();
    expect(screen.getByText('6 remaining')).toBeTruthy();
  });

  it('warns before removing the last strong factor when login MFA is on even if 0 recovery codes remain', async () => {
    const user = userEvent.setup();
    const en = getMessages('en-US');
    mocks.getSiteMeta.mockResolvedValue(PASSKEY_SITE_META);
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: true,
      passkeyCount: 0,
      recoveryCodesRemaining: 0,
      loginMfaEnabled: true,
    });

    renderMfaCard();

    await user.click(await screen.findByRole('button', { name: en.account_disableTotp() }));
    const disableDialog = await screen.findByRole('alertdialog');
    expect(within(disableDialog).getByText(en.account_lastStrongFactorWarning())).toBeTruthy();
  });

  it('hides the recovery verification entry when loginRecoveryExpiresAt is omitted or already expired', async () => {
    const en = getMessages('en-US');
    mocks.getSiteMeta.mockResolvedValue(PASSKEY_SITE_META);

    // Eligible factors + recovery codes, but server omitted loginRecoveryExpiresAt (e.g. already strongly verified).
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: false,
      passkeyCount: 1,
      recoveryCodesRemaining: 5,
      loginMfaEnabled: false,
    });
    renderMfaCard();
    expect(await screen.findByRole('switch', { name: en.account_loginMfaLabel() })).toBeTruthy();
    expect(screen.queryByRole('button', { name: en.account_recoveryVerifyAction() })).toBeNull();

    // Server returned an already-expired loginRecoveryExpiresAt timestamp -> still hidden.
    cleanup();
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: false,
      passkeyCount: 1,
      recoveryCodesRemaining: 5,
      loginMfaEnabled: false,
      loginRecoveryExpiresAt: timestampFromDate(new Date(Date.now() - 10_000)),
    });
    renderMfaCard();
    expect(await screen.findByRole('switch', { name: en.account_loginMfaLabel() })).toBeTruthy();
    expect(screen.queryByRole('button', { name: en.account_recoveryVerifyAction() })).toBeNull();
  });

  it('wipes secret and blocks submission when loginRecoveryExpiresAt expires while the recovery dialog is open', async () => {
    const en = getMessages('en-US');
    mocks.getSiteMeta.mockResolvedValue(PASSKEY_SITE_META);
    const expiresSoon = new Date(Date.now() + 80);
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: false,
      passkeyCount: 1,
      recoveryCodesRemaining: 5,
      loginMfaEnabled: false,
      loginRecoveryExpiresAt: timestampFromDate(expiresSoon),
    });

    renderMfaCard();

    fireEvent.click(await screen.findByRole('button', { name: en.account_recoveryVerifyAction() }));
    const dialog = await screen.findByRole('dialog', { name: en.account_recoveryVerifyDialogTitle() });
    const input = within(dialog).getByLabelText<HTMLInputElement>(en.account_recoveryVerifyCodeLabel());
    fireEvent.change(input, { target: { value: 'ABCD-EFGH-JKLM-NPQR' } });
    expect(input.value).toBe('ABCD-EFGH-JKLM-NPQR');

    // Entry row is mounted before expiry, then immediately unmounts when the single parent timer fires.
    expect(screen.getByText(en.account_recoveryVerifyEntryTitle())).toBeTruthy();

    // Once the recovery window elapses, the parent timer immediately hides the entry and the dialog wipes the input, blocks submission, and guides re-login.
    expect(await within(dialog).findByText(en.account_recoveryVerifyExpiredNotice())).toBeTruthy();
    expect(screen.queryByText(en.account_recoveryVerifyEntryTitle())).toBeNull();
    expect(within(dialog).queryByLabelText(en.account_recoveryVerifyCodeLabel())).toBeNull();
    expect(within(dialog).queryByRole('button', { name: en.account_recoveryVerifySubmit() })).toBeNull();
    expect(mocks.completeLoginMFAWithRecoveryCode).not.toHaveBeenCalled();

    fireEvent.click(within(dialog).getByRole('button', { name: en.common_done() }));
    await waitFor(() => {
      expect(screen.queryByRole('dialog', { name: en.account_recoveryVerifyDialogTitle() })).toBeNull();
    });
    expect(screen.queryByRole('button', { name: en.account_recoveryVerifyAction() })).toBeNull();
  });

  it('surfaces localized non-expiry backend rejections in the recovery dialog without leaking raw errors', async () => {
    const user = userEvent.setup();
    const en = getMessages('en-US');
    mocks.getSiteMeta.mockResolvedValue(PASSKEY_SITE_META);
    mocks.getMFAStatus.mockResolvedValue({
      hasPassword: true,
      totpEnabled: false,
      passkeyCount: 1,
      recoveryCodesRemaining: 5,
      loginMfaEnabled: false,
      loginRecoveryExpiresAt: timestampFromDate(new Date(Date.now() + 5 * 60_000)),
    });
    mocks.completeLoginMFAWithRecoveryCode.mockRejectedValueOnce(makeApiError('common.internal', 'internal', 500));

    renderMfaCard();

    await user.click(await screen.findByRole('button', { name: en.account_recoveryVerifyAction() }));
    const dialog = await screen.findByRole('dialog', { name: en.account_recoveryVerifyDialogTitle() });
    await user.type(within(dialog).getByLabelText(en.account_recoveryVerifyCodeLabel()), 'ABCD-EFGH-JKLM-NPQR');
    await user.click(within(dialog).getByRole('button', { name: en.account_recoveryVerifySubmit() }));

    expect(await within(dialog).findByText(en.error_kind_internal())).toBeTruthy();
    expect(within(dialog).queryByText('RAW_BACKEND_MESSAGE')).toBeNull();
    await user.click(within(dialog).getByRole('button', { name: en.common_cancel() }));
    await waitFor(() => {
      expect(screen.queryByRole('dialog', { name: en.account_recoveryVerifyDialogTitle() })).toBeNull();
    });
    expect(screen.getByRole('button', { name: en.account_recoveryVerifyAction() })).toBeTruthy();
  });

  it('wipes secret and guides re-login on backend iam.mfa_expired without leaking raw errors', async () => {
    const user = userEvent.setup();
    const en = getMessages('en-US');
    mocks.getSiteMeta.mockResolvedValue(PASSKEY_SITE_META);
    const futureExpiry = timestampFromDate(new Date(Date.now() + 5 * 60_000));
    mocks.getMFAStatus
      .mockResolvedValueOnce({
        hasPassword: true,
        totpEnabled: false,
        passkeyCount: 1,
        recoveryCodesRemaining: 5,
        loginMfaEnabled: false,
        loginRecoveryExpiresAt: futureExpiry,
      })
      .mockResolvedValue({
        hasPassword: true,
        totpEnabled: false,
        passkeyCount: 1,
        recoveryCodesRemaining: 5,
        loginMfaEnabled: false,
      });
    mocks.completeLoginMFAWithRecoveryCode.mockRejectedValueOnce(
      makeApiError('iam.mfa_expired', 'unauthenticated', 401),
    );

    renderMfaCard();

    await user.click(await screen.findByRole('button', { name: en.account_recoveryVerifyAction() }));
    const dialog = await screen.findByRole('dialog', { name: en.account_recoveryVerifyDialogTitle() });
    await user.type(within(dialog).getByLabelText(en.account_recoveryVerifyCodeLabel()), 'ABCD-EFGH-JKLM-NPQR');
    await user.click(within(dialog).getByRole('button', { name: en.account_recoveryVerifySubmit() }));

    expect(await within(dialog).findByText(en.account_recoveryVerifyExpiredNotice())).toBeTruthy();
    expect(within(dialog).queryByText('RAW_BACKEND_MESSAGE')).toBeNull();
    expect(within(dialog).queryByLabelText(en.account_recoveryVerifyCodeLabel())).toBeNull();

    await user.click(within(dialog).getByRole('button', { name: en.common_done() }));
    await waitFor(() => {
      expect(screen.queryByRole('button', { name: en.account_recoveryVerifyAction() })).toBeNull();
    });
  });

  it('supports one-time recovery code session verification without persisting secrets in mutation cache and hides entry on success', async () => {
    const user = userEvent.setup();
    const en = getMessages('en-US');
    const successSpy = vi.spyOn(toast, 'success').mockImplementation(() => '');
    const warningSpy = vi.spyOn(toast, 'warning').mockImplementation(() => '');

    try {
      const futureExpiry = timestampFromDate(new Date(Date.now() + 5 * 60_000));
      mocks.getSiteMeta.mockResolvedValue(PASSKEY_SITE_META);
      mocks.getMFAStatus
        .mockResolvedValueOnce({
          hasPassword: true,
          totpEnabled: false,
          passkeyCount: 1,
          recoveryCodesRemaining: 5,
          loginMfaEnabled: false,
          loginRecoveryExpiresAt: futureExpiry,
        })
        .mockResolvedValue({
          hasPassword: true,
          totpEnabled: false,
          passkeyCount: 1,
          recoveryCodesRemaining: 4,
          loginMfaEnabled: false,
        });

      const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
      const invalidateSpy = vi.spyOn(qc, 'invalidateQueries');
      renderMfaCard(undefined, qc);

      expect(await screen.findByText(en.account_recoveryVerifyEntryTitle())).toBeTruthy();
      await user.click(screen.getByRole('button', { name: en.account_recoveryVerifyAction() }));

      const dialog = await screen.findByRole('dialog', { name: en.account_recoveryVerifyDialogTitle() });
      const input = within(dialog).getByLabelText<HTMLInputElement>(en.account_recoveryVerifyCodeLabel());
      expect(input.closest('[data-sentry-block]')).toBeTruthy();
      const submitBtn = within(dialog).getByRole<HTMLButtonElement>('button', {
        name: en.account_recoveryVerifySubmit(),
      });
      expect(submitBtn.disabled).toBe(true);

      // Incomplete code keeps submit disabled.
      await user.type(input, 'abc-123');
      expect(submitBtn.disabled).toBe(true);

      // Invalid code renders localized inline error without leaking raw backend message.
      mocks.completeLoginMFAWithRecoveryCode.mockRejectedValueOnce(
        makeApiError('iam.mfa_invalid', 'unauthenticated', 401),
      );
      await user.clear(input);
      await user.type(input, 'abcd–efgh\u00a0jklm—npqr');
      expect(submitBtn.disabled).toBe(false);
      await user.click(submitBtn);

      expect(await within(dialog).findByText(en.auth_mfaRecoveryInvalid())).toBeTruthy();
      expect(within(dialog).queryByText('RAW_BACKEND_MESSAGE')).toBeNull();
      expect(mocks.completeLoginMFAWithRecoveryCode).toHaveBeenCalledWith({
        recoveryCode: 'ABCDEFGHJKLMNPQR',
      });
      expect(mocks.beginStepUp).not.toHaveBeenCalled();

      // Success closes dialog, refreshes me and mfaStatus, hides the entry, and keeps secrets out of MutationCache.
      mocks.completeLoginMFAWithRecoveryCode.mockResolvedValueOnce({ recoveryCodesRemaining: 4 });
      await user.click(submitBtn);

      await waitFor(() => {
        expect(screen.queryByRole('dialog', { name: en.account_recoveryVerifyDialogTitle() })).toBeNull();
      });
      expect(screen.queryByRole('button', { name: en.account_recoveryVerifyAction() })).toBeNull();
      expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: portalQueryKeys.me });
      expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: portalQueryKeys.mfaStatus });
      expect(
        qc
          .getMutationCache()
          .getAll()
          .some((mutation) => JSON.stringify(mutation.state.variables).includes('ABCDEFGHJKLMNPQR')),
      ).toBe(false);
      expect(successSpy).toHaveBeenCalledWith(
        en.account_recoveryVerifySuccess({ count: '4' }),
        expect.objectContaining({
          duration: 10_000,
          action: expect.objectContaining({ label: en.account_addPasskey() }),
        }),
      );
      expect(warningSpy).not.toHaveBeenCalled();

      // Triggering the toast action opens Add Passkey dialog with new-phone guidance.
      const toastAction = successSpy.mock.calls[0]?.[1]?.action;
      if (toastAction && typeof toastAction === 'object' && 'onClick' in toastAction) {
        Reflect.apply(toastAction.onClick, undefined, []);
      }
      const addPasskeyDialog = await screen.findByRole('dialog', { name: en.account_addPasskey() });
      expect(within(addPasskeyDialog).getByText(en.account_passkeyNewPhoneHint())).toBeTruthy();

      // Exhausting the last recovery code escalates to a warning toast.
      cleanup();
      mocks.getMFAStatus
        .mockResolvedValueOnce({
          hasPassword: true,
          totpEnabled: false,
          passkeyCount: 1,
          recoveryCodesRemaining: 1,
          loginMfaEnabled: false,
          loginRecoveryExpiresAt: futureExpiry,
        })
        .mockResolvedValue({
          hasPassword: true,
          totpEnabled: false,
          passkeyCount: 1,
          recoveryCodesRemaining: 0,
          loginMfaEnabled: false,
        });
      renderMfaCard();
      await user.click(await screen.findByRole('button', { name: en.account_recoveryVerifyAction() }));
      const secondDialog = await screen.findByRole('dialog', { name: en.account_recoveryVerifyDialogTitle() });
      await user.type(within(secondDialog).getByLabelText(en.account_recoveryVerifyCodeLabel()), 'LAST-CODE-1234-5678');
      mocks.completeLoginMFAWithRecoveryCode.mockResolvedValueOnce({ recoveryCodesRemaining: 0 });
      await user.click(within(secondDialog).getByRole('button', { name: en.account_recoveryVerifySubmit() }));

      await waitFor(() => {
        expect(warningSpy).toHaveBeenCalledWith(
          en.account_recoveryVerifySuccessExhausted(),
          expect.objectContaining({ duration: 15_000 }),
        );
      });
    } finally {
      successSpy.mockRestore();
      warningSpy.mockRestore();
    }
  });
});
