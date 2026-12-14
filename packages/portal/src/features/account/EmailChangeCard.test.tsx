import { create } from '@bufbuild/protobuf';
import { TimestampSchema } from '@bufbuild/protobuf/wkt';
import { MemohApiError, PendingEmailChangeSchema, UserSchema } from '@memoh/api-sdk';
import { UiLabelsProvider } from '@memoh/ui';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { StepUpCanceledError } from '#shared/api/errors';
import { StepUpContext, type StepUpContextValue } from '#shared/auth/stepUpContext';
import { setActiveLocale } from '#shared/i18n';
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
}));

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

describe('EmailChangeCard & ProfileCard primary email UX', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
    vi.clearAllMocks();
    mocks.getPendingEmailChange.mockResolvedValue({ pending: undefined });
  });

  afterEach(() => {
    cleanup();
  });

  it('keeps the settings card compact at rest and runs email change as a two-step dialog', async () => {
    const user = userEvent.setup();
    mocks.beginEmailChange.mockResolvedValue({
      requestId: '01950000-0000-7000-8000-000000000010',
      requiresOldEmailConfirmation: false,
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
        requestId: '01950000-0000-7000-8000-000000000010',
        newEmailCode: '123456',
        oldEmailCode: undefined,
      });
    });
  });

  it('shows pending summary inline on the compact row and opens directly at step 2 with dual OTP inputs', async () => {
    const user = userEvent.setup();
    mocks.getPendingEmailChange.mockResolvedValue({
      pending: create(PendingEmailChangeSchema, {
        requestId: '01950000-0000-7000-8000-000000000011',
        newEmail: 'next@example.com',
        requiresOldEmailConfirm: true,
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
    expect(within(dialog).getByLabelText('Current email code')).toBeTruthy();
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

  it('renders a labeled primary email row in ProfileCard only when email change card is disabled', () => {
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    const accountUser = create(UserSchema, {
      id: 'usr_01950000-0000-7000-8000-000000000001',
      email: 'selfhost-oidc@example.com',
      displayName: 'Selfhost Owner',
      locale: 'en-US',
      status: 'ACTIVE',
    });

    const { rerender } = render(
      <QueryClientProvider client={qc}>
        <ProfileCard user={accountUser} showEmailRow={false} />
      </QueryClientProvider>,
    );
    expect(screen.queryByText('Primary email')).toBeNull();

    rerender(
      <QueryClientProvider client={qc}>
        <ProfileCard user={accountUser} showEmailRow />
      </QueryClientProvider>,
    );
    expect(screen.getByText('Primary email')).toBeTruthy();
    expect(screen.getAllByText('selfhost-oidc@example.com')).toHaveLength(1);
  });

  it('omits unchanged empty displayName in ProfileCard when updating only locale', async () => {
    const user = userEvent.setup();
    const qc = new QueryClient({
      defaultOptions: { queries: { retry: false } },
    });
    const accountUser = create(UserSchema, {
      id: 'usr_01950000-0000-7000-8000-000000000002',
      email: 'no-name@example.com',
      displayName: '',
      locale: 'en-US',
      status: 'ACTIVE',
    });
    mocks.updateMyProfile.mockResolvedValueOnce({
      user: create(UserSchema, {
        ...accountUser,
        locale: 'zh-CN',
      }),
    });

    render(
      <QueryClientProvider client={qc}>
        <ProfileCard user={accountUser} />
      </QueryClientProvider>,
    );

    const localeSelect = screen.getByRole<HTMLSelectElement>('combobox');
    await user.selectOptions(localeSelect, 'zh-CN');
    await user.click(screen.getByRole('button', { name: 'Save' }));

    await waitFor(() => {
      expect(mocks.updateMyProfile).toHaveBeenCalledWith({
        locale: 'zh-CN',
      });
    });
  });
});
