import { create } from '@bufbuild/protobuf';
import { TimestampSchema } from '@bufbuild/protobuf/wkt';
import { PendingEmailChangeSchema, UserSchema } from '@memoh/api-sdk';
import { UiLabelsProvider } from '@memoh/ui';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { setActiveLocale } from '#shared/i18n';
import { EmailChangeCard } from './EmailChangeCard';
import { ProfileCard } from './ProfileCard';

const mocks = vi.hoisted(() => ({
  getPendingEmailChange: vi.fn<() => Promise<unknown>>(),
  beginEmailChange: vi.fn<(req: unknown) => Promise<unknown>>(),
  confirmEmailChange: vi.fn<(req: unknown) => Promise<unknown>>(),
  abortPendingEmailChange: vi.fn<() => Promise<unknown>>(),
  updateMyProfile: vi.fn<(req: unknown) => Promise<unknown>>(),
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

function renderEmailChangeCard(currentEmail: string | undefined) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });

  return render(
    <QueryClientProvider client={qc}>
      <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>
        <EmailChangeCard currentEmail={currentEmail} />
      </UiLabelsProvider>
    </QueryClientProvider>,
  );
}

describe('EmailChangeCard & ProfileCard primary email display', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
    vi.clearAllMocks();
    mocks.getPendingEmailChange.mockResolvedValue({ pending: undefined });
  });

  afterEach(() => {
    cleanup();
  });

  it('displays the current primary email in idle state and submits a verified email change request', async () => {
    const user = userEvent.setup();
    mocks.beginEmailChange.mockResolvedValue({
      requestId: '01950000-0000-7000-8000-000000000010',
      requiresOldEmailConfirmation: true,
      expiresAt: create(TimestampSchema, { seconds: 1735690800n, nanos: 0 }),
    });

    renderEmailChangeCard('oidc-user@example.com');

    expect(screen.getByText('Current email')).toBeTruthy();
    expect(screen.getByText('oidc-user@example.com')).toBeTruthy();

    await user.type(await screen.findByLabelText('New email address'), 'new-owner@example.com');
    await user.click(screen.getByRole('button', { name: 'Change email' }));

    await waitFor(() => {
      expect(mocks.beginEmailChange).toHaveBeenCalledWith({ newEmail: 'new-owner@example.com' });
    });
  });

  it('keeps showing the current primary email alongside pending email verification inputs', async () => {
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

    expect(await screen.findByText(/Pending change to/)).toBeTruthy();
    expect(screen.getByText('Current email')).toBeTruthy();
    expect(screen.getByText('oidc-user@example.com')).toBeTruthy();
    expect(screen.getByLabelText('New email code')).toBeTruthy();
    expect(screen.getByLabelText('Current email code')).toBeTruthy();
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
    expect(screen.getAllByText('selfhost-oidc@example.com')).toHaveLength(2);
  });
});
