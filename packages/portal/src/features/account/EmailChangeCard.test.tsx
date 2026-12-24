import { create } from '@bufbuild/protobuf';
import { TimestampSchema } from '@bufbuild/protobuf/wkt';
import { MemohApiError, PendingEmailChangeSchema, UserSchema } from '@memoh/api-sdk';
import { UiLabelsProvider } from '@memoh/ui';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { StepUpCanceledError } from '#shared/api/errors';
import { StepUpContext, type StepUpContextValue } from '#shared/auth/stepUpContext';
import { getMessages, setActiveLocale } from '#shared/i18n';
import type * as WebAuthnModule from '#shared/lib/webauthn';
import { EmailChangeCard } from './EmailChangeCard';
import { ProfileCard } from './ProfileCard';

const mocks = vi.hoisted(() => ({
  toastError: vi.fn<(msg: unknown) => void>(),
  toastSuccess: vi.fn<(msg: unknown) => void>(),
  getPendingEmailChange: vi.fn<() => Promise<unknown>>(),
  beginEmailChange: vi.fn<(req: unknown) => Promise<unknown>>(),
  confirmEmailChange: vi.fn<(req: unknown) => Promise<unknown>>(),
  abortPendingEmailChange: vi.fn<() => Promise<unknown>>(),
  updateMyProfile: vi.fn<(req: unknown) => Promise<unknown>>(),
  signalCurrentPasskeyUserDetails:
    vi.fn<(rpId: string, userId: string, name: string, displayName: string) => Promise<void>>(),
}));

vi.mock('#shared/lib/webauthn', async () => {
  const actual = await vi.importActual<typeof WebAuthnModule>('#shared/lib/webauthn');
  return {
    ...actual,
    signalCurrentPasskeyUserDetails: mocks.signalCurrentPasskeyUserDetails,
  };
});

vi.mock('sonner', () => ({
  toast: {
    error: mocks.toastError,
    success: mocks.toastSuccess,
  },
}));

vi.mock('#shared/api/clients', () => ({
  accountClient: {
    getPendingEmailChange: mocks.getPendingEmailChange,
    beginEmailChange: mocks.beginEmailChange,
    confirmEmailChange: mocks.confirmEmailChange,
    abortPendingEmailChange: mocks.abortPendingEmailChange,
    updateMyProfile: mocks.updateMyProfile,
  },
}));

function renderEmailChangeCard(currentEmail: string | undefined, stepUp?: StepUpContextValue) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });

  const content = <EmailChangeCard currentEmail={currentEmail} />;

  return render(
    <QueryClientProvider client={qc}>
      <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>
        {stepUp ? <StepUpContext.Provider value={stepUp}>{content}</StepUpContext.Provider> : content}
      </UiLabelsProvider>
    </QueryClientProvider>,
  );
}

describe('EmailChangeCard & ProfileCard email UX', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
    vi.clearAllMocks();
    mocks.getPendingEmailChange.mockResolvedValue({ pending: undefined });
    mocks.signalCurrentPasskeyUserDetails.mockResolvedValue(undefined);
  });

  afterEach(() => {
    cleanup();
  });

  it('keeps the settings card compact at rest and runs email change as a two-step dialog', async () => {
    const user = userEvent.setup();
    mocks.beginEmailChange.mockResolvedValue({
      requestId: 'emc_01j8examp1eemc000000000001',
      expiresAt: create(TimestampSchema, { seconds: 1735690800n, nanos: 0 }),
    });
    mocks.confirmEmailChange.mockResolvedValue({});

    renderEmailChangeCard('oidc-user@example.com');

    expect(screen.getByText('oidc-user@example.com')).toBeTruthy();
    expect(screen.queryByLabelText('New email address')).toBeNull();

    // Open Step 1 dialog.
    await user.click(await screen.findByRole('button', { name: 'Change email' }));
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByText('Current email')).toBeTruthy();
    expect(within(dialog).getByText('oidc-user@example.com')).toBeTruthy();

    // Reject submitting the same email before calling the server.
    const emailInput = within(dialog).getByLabelText('New email address');
    await user.type(emailInput, 'OIDC-USER@example.com');
    await user.click(within(dialog).getByRole('button', { name: 'Send verification code' }));
    expect(await within(dialog).findByText('New email must differ from your current email.')).toBeTruthy();
    expect(mocks.beginEmailChange).not.toHaveBeenCalled();

    // Submit a distinct email -> transitions seamlessly into Step 2 (code verification).
    await user.clear(emailInput);
    await user.type(emailInput, 'new-owner@example.com');
    await user.click(within(dialog).getByRole('button', { name: 'Send verification code' }));

    await waitFor(() => {
      expect(mocks.beginEmailChange).toHaveBeenCalledWith({ newEmail: 'new-owner@example.com' });
    });

    expect(await within(dialog).findByText(/Pending change to new-owner@example\.com/)).toBeTruthy();
    const otpGroup = within(dialog).getByLabelText('New email code');
    const firstSlot = within(otpGroup).getAllByRole('textbox')[0];
    expect(firstSlot).toBeTruthy();
    if (firstSlot) {
      await user.click(firstSlot);
    }
    await user.paste('123456');

    await user.click(within(dialog).getByRole('button', { name: 'Confirm email change' }));
    await waitFor(() => {
      expect(mocks.confirmEmailChange).toHaveBeenCalledWith({
        requestId: 'emc_01j8examp1eemc000000000001',
        newEmailCode: '123456',
      });
    });
  });

  it('shows pending summary inline on the compact row and opens directly at step 2 with a single OTP input', async () => {
    const user = userEvent.setup();
    mocks.getPendingEmailChange.mockResolvedValue({
      pending: create(PendingEmailChangeSchema, {
        requestId: 'emc_01j8examp1eemc000000000002',
        newEmail: 'next@example.com',
        expiresAt: create(TimestampSchema, { seconds: 1735690800n, nanos: 0 }),
        createdAt: create(TimestampSchema, { seconds: 1735689600n, nanos: 0 }),
      }),
    });

    renderEmailChangeCard('oidc-user@example.com');

    expect(await screen.findByText('Pending change to next@example.com')).toBeTruthy();
    expect(screen.queryByLabelText('New email code')).toBeNull();

    await user.click(screen.getByRole('button', { name: 'Verify' }));
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).getByLabelText('New email code')).toBeTruthy();
    expect(within(dialog).queryByLabelText(/Current email code/i)).toBeNull();
  });

  it('renders QueryErrorState on initial load failure and surfaces dialog errors inline without duplicate toasts', async () => {
    const user = userEvent.setup();
    mocks.getPendingEmailChange.mockRejectedValueOnce(
      new MemohApiError({
        code: 'internal_error',
        kind: 'internal',
        status: 500,
        message: 'RAW_ERROR_NEVER_SHOWN',
        retryable: false,
        retryAfterMs: null,
        requestId: 'req_email_500',
        traceId: null,
        fieldViolations: [],
        metadata: {},
        cause: undefined,
      }),
    );

    const { unmount } = renderEmailChangeCard('oidc-user@example.com');

    expect(await screen.findByRole('alert')).toBeTruthy();
    expect(screen.getByText('req_email_500')).toBeTruthy();
    expect(screen.queryByText('RAW_ERROR_NEVER_SHOWN')).toBeNull();
    unmount();

    // Suppress StepUpCanceledError silently without rendering a banner or toast.
    mocks.getPendingEmailChange.mockResolvedValue({ pending: undefined });
    const canceledView = renderEmailChangeCard('oidc-user@example.com', {
      requestStepUp: () => Promise.resolve(false),
      runWithStepUp: () => Promise.reject(new StepUpCanceledError()),
    });

    await user.click(await screen.findByRole('button', { name: 'Change email' }));
    const cancelDialog = await screen.findByRole('dialog');
    await user.type(within(cancelDialog).getByLabelText('New email address'), 'other@example.com');
    await user.click(within(cancelDialog).getByRole('button', { name: 'Send verification code' }));

    await waitFor(() => {
      expect(mocks.toastError).not.toHaveBeenCalled();
    });
    expect(within(cancelDialog).queryByRole('alert')).toBeNull();
    canceledView.unmount();

    // Business error in Step 1 renders inside the dialog banner only (no duplicate toast).
    mocks.beginEmailChange.mockRejectedValueOnce(
      new MemohApiError({
        code: 'iam.email_taken',
        kind: 'conflict',
        status: 409,
        message: 'RAW_EMAIL_TAKEN',
        retryable: false,
        retryAfterMs: null,
        requestId: null,
        traceId: null,
        fieldViolations: [],
        metadata: {},
        cause: undefined,
      }),
    );

    renderEmailChangeCard('oidc-user@example.com');
    await user.click(await screen.findByRole('button', { name: 'Change email' }));
    const errDialog = await screen.findByRole('dialog');
    await user.type(within(errDialog).getByLabelText('New email address'), 'taken@example.com');
    await user.click(within(errDialog).getByRole('button', { name: 'Send verification code' }));

    expect(await within(errDialog).findByText(/already registered|already in use/i)).toBeTruthy();
    expect(within(errDialog).queryByText('RAW_EMAIL_TAKEN')).toBeNull();
    expect(mocks.toastError).not.toHaveBeenCalled();
  });

  it('renders a compact identity ProfileCard without outer heading or footer Save bar, supports inline edit, skips no-op submit, and keeps user PII masked', async () => {
    const user = userEvent.setup();
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    const accountUser = create(UserSchema, {
      id: 'usr_01j8examp1eaccnt0000000001',
      email: 'selfhost-oidc@example.com',
      displayName: 'Selfhost Owner',
      handle: 'selfhost_owner',
      locale: 'en-US',
      status: 'ACTIVE',
    });

    render(
      <QueryClientProvider client={qc}>
        <ProfileCard user={accountUser} />
      </QueryClientProvider>,
    );

    expect(screen.queryByRole('heading', { name: 'Profile' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Save' })).toBeNull();
    expect(screen.queryByRole('combobox')).toBeNull();

    const nameText = screen.getByText('Selfhost Owner');
    const handleText = screen.getByText('@selfhost_owner');
    expect(nameText.closest('[data-sentry-unmask]')).toBeNull();
    expect(handleText.closest('[data-sentry-unmask]')).toBeNull();
    expect(screen.queryByText('selfhost-oidc@example.com')).toBeNull();

    // Enter edit mode, leave unchanged value -> no-op commit skips updateMyProfile.
    await user.click(screen.getByRole('button', { name: 'Edit' }));
    const input = screen.getByLabelText<HTMLInputElement>('Display name');
    expect(input.value).toBe('Selfhost Owner');
    expect(input.closest('[data-sentry-unmask]')).toBeNull();
    await user.click(screen.getByRole('button', { name: 'Confirm' }));
    expect(mocks.updateMyProfile).not.toHaveBeenCalled();

    // Escape cancels without saving.
    await user.click(screen.getByRole('button', { name: 'Edit' }));
    const cancelInput = screen.getByLabelText<HTMLInputElement>('Display name');
    await user.clear(cancelInput);
    await user.type(cancelInput, 'Discarded Name{Escape}');
    expect(screen.queryByLabelText('Display name')).toBeNull();
    expect(screen.getByText('Selfhost Owner')).toBeTruthy();
    expect(mocks.updateMyProfile).not.toHaveBeenCalled();
  });

  it('saves displayName via inline edit and preserves draft with inline error on validation or save failure', async () => {
    const user = userEvent.setup();
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    const accountUser = create(UserSchema, {
      id: 'usr_01j8examp1eaccnt0000000002',
      email: 'no-name@example.com',
      displayName: '',
      locale: 'en-US',
      status: 'ACTIVE',
    });
    mocks.updateMyProfile
      .mockRejectedValueOnce(
        new MemohApiError({
          code: 'internal_error',
          kind: 'internal',
          status: 500,
          message: 'RAW_PROFILE_ERROR',
          retryable: false,
          retryAfterMs: null,
          requestId: 'req_prof_500',
          traceId: null,
          fieldViolations: [],
          metadata: {},
          cause: undefined,
        }),
      )
      .mockResolvedValueOnce({
        user: create(UserSchema, {
          ...accountUser,
          displayName: 'Renamed Owner',
        }),
      });

    render(
      <QueryClientProvider client={qc}>
        <ProfileCard user={accountUser} />
      </QueryClientProvider>,
    );

    // Failed save keeps the attempted draft in edit mode with a single inline FieldError (no duplicate toast).
    await user.click(screen.getByRole('button', { name: 'Edit' }));
    const firstInput = screen.getByLabelText<HTMLInputElement>('Display name');
    await user.type(firstInput, 'Renamed Owner{Enter}');

    await waitFor(() => {
      expect(mocks.updateMyProfile).toHaveBeenCalledWith({ displayName: 'Renamed Owner' });
    });
    const restoredInput = await screen.findByLabelText<HTMLInputElement>('Display name');
    expect(restoredInput).toBe(firstInput);
    expect(restoredInput.value).toBe('Renamed Owner');
    expect(restoredInput.getAttribute('aria-invalid')).toBe('true');
    expect(screen.getByRole('alert')).toBeTruthy();
    expect(screen.queryByText('RAW_PROFILE_ERROR')).toBeNull();
    expect(mocks.toastError).not.toHaveBeenCalled();

    // Retrying with the restored draft succeeds cleanly.
    await user.click(screen.getByRole('button', { name: 'Confirm' }));
    await waitFor(() => {
      expect(mocks.updateMyProfile).toHaveBeenCalledTimes(2);
    });
    expect(mocks.toastSuccess).toHaveBeenCalledTimes(1);
    expect(screen.queryByRole('alert')).toBeNull();
    expect(screen.queryByLabelText('Display name')).toBeNull();

    // Tabbing from the input to Cancel does not trigger updateMyProfile and cancels cleanly.
    await user.click(screen.getByRole('button', { name: 'Edit' }));
    const tabInput = screen.getByLabelText<HTMLInputElement>('Display name');
    await user.type(tabInput, 'Temporary Draft');
    await user.tab();
    expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Confirm' }));
    await user.tab();
    expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Cancel' }));
    expect(mocks.updateMyProfile).toHaveBeenCalledTimes(2);
    await user.keyboard('{Enter}');
    expect(screen.queryByLabelText('Display name')).toBeNull();
    expect(mocks.updateMyProfile).toHaveBeenCalledTimes(2);

    // Values exceeding 120 characters stay in edit mode with a localized FieldError, skip RPC,
    // and never trap keyboard focus when Tab moves away.
    await user.click(screen.getByRole('button', { name: 'Edit' }));
    const overlongInput = screen.getByLabelText<HTMLInputElement>('Display name');
    fireEvent.change(overlongInput, { target: { value: 'a'.repeat(121) } });
    fireEvent.keyDown(overlongInput, { key: 'Enter' });

    const validationAlert = await screen.findByRole('alert');
    expect(validationAlert.textContent).toBe(getMessages('en-US').error_violation_max_length_max({ max: '120' }));
    expect(screen.getByLabelText<HTMLInputElement>('Display name')).toBe(overlongInput);
    expect(overlongInput.value).toBe('a'.repeat(121));
    expect(mocks.updateMyProfile).toHaveBeenCalledTimes(2);

    await user.tab();
    expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Confirm' }));
    expect(mocks.updateMyProfile).toHaveBeenCalledTimes(2);
  });

  it('formats pending email change notice without stray space in ja-JP', async () => {
    setActiveLocale('ja-JP');
    mocks.getPendingEmailChange.mockResolvedValueOnce({
      pending: create(PendingEmailChangeSchema, {
        requestId: 'req_ja_1',
        newEmail: 'new@example.com',
      }),
    });

    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    render(
      <QueryClientProvider client={qc}>
        <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>
          <EmailChangeCard currentEmail="old@example.com" />
        </UiLabelsProvider>
      </QueryClientProvider>,
    );

    const expectedNotice = getMessages('ja-JP').account_pendingEmailNotice({ email: 'new@example.com' });
    expect(expectedNotice).toMatch(/\uFF1Anew@example\.com$/);
    expect(expectedNotice).not.toContain(' new@example.com');
    expect(await screen.findByText(expectedNotice)).toBeTruthy();
  });

  it('signals updated WebAuthn user details after ProfileCard update and EmailChangeCard confirmation', async () => {
    const user = userEvent.setup();
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const accountUser = create(UserSchema, {
      id: 'usr_01h455vb4pex5vsknk084sn02q',
      email: 'alice@example.com',
      displayName: 'Alice',
      locale: 'en-US',
      status: 'ACTIVE',
    });
    mocks.updateMyProfile.mockResolvedValueOnce({
      user: create(UserSchema, {
        ...accountUser,
        displayName: 'Alice Updated',
      }),
    });

    const profileView = render(
      <QueryClientProvider client={qc}>
        <ProfileCard user={accountUser} webAuthnRpId="memoh.example" />
      </QueryClientProvider>,
    );

    await user.click(screen.getByRole('button', { name: 'Edit' }));
    const displayNameInput = screen.getByLabelText('Display name');
    await user.clear(displayNameInput);
    await user.type(displayNameInput, 'Alice Updated');
    await user.click(screen.getByRole('button', { name: 'Confirm' }));

    await waitFor(() => {
      expect(mocks.signalCurrentPasskeyUserDetails).toHaveBeenCalledWith(
        'memoh.example',
        'AYkKXayWd0u8zrMCCZqAVw',
        'alice@example.com',
        'Alice Updated',
      );
    });
    profileView.unmount();

    mocks.signalCurrentPasskeyUserDetails.mockClear();
    mocks.getPendingEmailChange.mockResolvedValueOnce({
      pending: create(PendingEmailChangeSchema, {
        requestId: 'emc_signal_1',
        newEmail: 'alice.new@example.com',
        expiresAt: create(TimestampSchema, { seconds: 1735690800n, nanos: 0 }),
        createdAt: create(TimestampSchema, { seconds: 1735689600n, nanos: 0 }),
      }),
    });
    mocks.confirmEmailChange.mockResolvedValueOnce({});

    render(
      <QueryClientProvider client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}>
        <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>
          <EmailChangeCard
            currentEmail="alice@example.com"
            userId="usr_01h455vb4pex5vsknk084sn02q"
            displayName="Alice Updated"
            webAuthnRpId="memoh.example"
          />
        </UiLabelsProvider>
      </QueryClientProvider>,
    );

    await user.click(await screen.findByRole('button', { name: 'Verify' }));
    const dialog = await screen.findByRole('dialog');
    const otpGroup = within(dialog).getByLabelText('New email code');
    const firstSlot = within(otpGroup).getAllByRole('textbox')[0];
    if (firstSlot) {
      await user.click(firstSlot);
    }
    await user.paste('654321');
    await user.click(within(dialog).getByRole('button', { name: 'Confirm email change' }));

    await waitFor(() => {
      expect(mocks.signalCurrentPasskeyUserDetails).toHaveBeenCalledWith(
        'memoh.example',
        'AYkKXayWd0u8zrMCCZqAVw',
        'alice.new@example.com',
        'Alice Updated',
      );
    });
  });
});
