import { create, type MessageInitShape } from '@bufbuild/protobuf';
import { GetMeResponseSchema, MemohApiError, SiteCapabilitiesSchema, UserSchema, type User } from '@memoh/api-sdk';
import { UiLabelsProvider } from '@memoh/ui';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { FEATURE_IAM_AVATAR_UPLOAD } from '#shared/auth/capabilities';
import { getMessages, setActiveLocale } from '#shared/i18n';
import { ProfileCard, type ProfileCardProps } from './ProfileCard';

const PNG_MAGIC = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d]);

const mocks = vi.hoisted(() => ({
  updateMyProfile: vi.fn<(req: unknown) => Promise<unknown>>(),
  uploadMyAvatar: vi.fn<(req: unknown) => Promise<unknown>>(),
  deleteMyAvatar: vi.fn<(req: unknown) => Promise<unknown>>(),
  toastSuccess: vi.fn<(msg: string) => void>(),
  toastError: vi.fn<(msg: string) => void>(),
}));

vi.mock('sonner', () => ({
  toast: {
    success: mocks.toastSuccess,
    error: mocks.toastError,
  },
}));

vi.mock('#shared/api/clients', () => ({
  accountClient: {
    updateMyProfile: mocks.updateMyProfile,
    uploadMyAvatar: mocks.uploadMyAvatar,
    deleteMyAvatar: mocks.deleteMyAvatar,
  },
}));

function makeUser(overrides: MessageInitShape<typeof UserSchema> = {}): User {
  return create(UserSchema, {
    id: 'usr_01j8examp1eaccnt0000000001',
    email: 'alice@example.com',
    displayName: 'Alice Example',
    handle: 'alice',
    locale: 'en-US',
    status: 'ACTIVE',
    avatarUrl: '/avatars/u/alice-v1.png',
    ...overrides,
  });
}

function renderProfileCard(props: Partial<ProfileCardProps> = {}) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const initialUser = props.user ?? makeUser();
  qc.setQueryData(portalQueryKeys.me, create(GetMeResponseSchema, { user: initialUser }));
  const invalidateSpy = vi.spyOn(qc, 'invalidateQueries');

  const view = render(
    <QueryClientProvider client={qc}>
      <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>
        <ProfileCard user={initialUser} {...props} />
      </UiLabelsProvider>
    </QueryClientProvider>,
  );

  return { ...view, qc, invalidateSpy };
}

describe('ProfileCard avatar editing', () => {
  const originalCreateImageBitmap = globalThis.createImageBitmap;

  beforeEach(() => {
    setActiveLocale('en-US');
    vi.clearAllMocks();
    vi.spyOn(URL, 'createObjectURL').mockReturnValue('blob:https://memoh.local/profile-preview');
    vi.spyOn(URL, 'revokeObjectURL').mockImplementation(() => undefined);
    Object.defineProperty(globalThis, 'createImageBitmap', {
      configurable: true,
      writable: true,
      value: vi
        .fn<() => Promise<{ width: number; height: number; close: () => void }>>()
        .mockResolvedValue({ width: 400, height: 400, close: vi.fn<() => void>() }),
    });
    vi.spyOn(HTMLCanvasElement.prototype, 'getContext').mockReturnValue({
      imageSmoothingEnabled: true,
      imageSmoothingQuality: 'high',
      drawImage: vi.fn<(...args: unknown[]) => void>(),
    } as unknown as CanvasRenderingContext2D);
    vi.spyOn(HTMLCanvasElement.prototype, 'toBlob').mockImplementation((callback) => {
      callback(new Blob([PNG_MAGIC], { type: 'image/png' }));
    });
  });

  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
    Object.defineProperty(globalThis, 'createImageBitmap', {
      configurable: true,
      writable: true,
      value: originalCreateImageBitmap,
    });
  });

  it('renders a non-interactive avatar with avatarUrl when iam.avatar_upload is disabled', () => {
    const { container } = renderProfileCard({
      capabilities: create(SiteCapabilitiesSchema, { features: [] }),
    });

    expect(screen.queryByRole('button', { name: 'Change avatar' })).toBeNull();
    expect(container.querySelector('img')?.getAttribute('src')).toBe('/avatars/u/alice-v1.png');
  });

  it('uploads and removes user avatar, immediately updates me cache, and formats backend errors', async () => {
    const user = userEvent.setup();
    const capabilities = create(SiteCapabilitiesSchema, { features: [FEATURE_IAM_AVATAR_UPLOAD] });
    mocks.uploadMyAvatar
      .mockRejectedValueOnce(
        new MemohApiError({
          code: 'iam.avatar_too_large',
          kind: 'invalid_input',
          status: 400,
          message: 'RAW_TOO_LARGE_MSG',
          retryable: false,
          retryAfterMs: null,
          requestId: null,
          traceId: null,
          fieldViolations: [
            { field: 'image_data', code: 'max_value', description: '', params: { max_bytes: '2097152' } },
          ],
          metadata: {},
          cause: undefined,
        }),
      )
      .mockResolvedValueOnce({ user: makeUser({ avatarUrl: '/avatars/u/alice-v2.png' }) });
    mocks.deleteMyAvatar.mockResolvedValueOnce({ user: makeUser({ avatarUrl: '' }) });

    const { qc, invalidateSpy } = renderProfileCard({ capabilities });

    await user.click(screen.getByRole('button', { name: 'Change avatar' }));
    const dialog = await screen.findByRole('dialog');
    const fileInput = dialog.querySelector<HTMLInputElement>('[data-slot="avatar-file-input"]');
    expect(fileInput).toBeTruthy();
    fireEvent.change(fileInput!, { target: { files: [new File([PNG_MAGIC], 'me.png', { type: 'image/png' })] } });
    await waitFor(() => {
      expect(dialog.querySelector('[data-slot="avatar-crop-stage"]')).toBeTruthy();
    });

    // Failed upload surfaces localized error toast and keeps dialog open.
    await user.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => {
      expect(mocks.toastError).toHaveBeenCalledWith(getMessages('en-US').error_code_iam_avatar_too_large());
    });
    expect(screen.getByRole('dialog')).toBeTruthy();

    // Retry upload succeeds, updates me cache immediately, invalidates queries, and closes dialog.
    await user.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => {
      expect(mocks.uploadMyAvatar).toHaveBeenCalledTimes(2);
      expect(qc.getQueryData<{ user?: User }>(portalQueryKeys.me)?.user?.avatarUrl).toBe('/avatars/u/alice-v2.png');
      expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: portalQueryKeys.me });
      expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: portalQueryKeys.tenantMembersAll });
      expect(mocks.toastSuccess).toHaveBeenCalledWith('Saved');
      expect(screen.queryByRole('dialog')).toBeNull();
    });

    // Reopen and remove avatar.
    invalidateSpy.mockClear();
    await user.click(screen.getByRole('button', { name: 'Change avatar' }));
    const reopened = await screen.findByRole('dialog');
    await user.click(within(reopened).getByRole('button', { name: 'Remove' }));

    await waitFor(() => {
      expect(mocks.deleteMyAvatar).toHaveBeenCalledWith({});
      expect(qc.getQueryData<{ user?: User }>(portalQueryKeys.me)?.user?.avatarUrl).toBe('');
      expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: portalQueryKeys.me });
      expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: portalQueryKeys.tenantMembersAll });
      expect(screen.queryByRole('dialog')).toBeNull();
    });
  });

  it('ignores stale upload completion when the signed-in user changes mid-request', async () => {
    const user = userEvent.setup();
    const capabilities = create(SiteCapabilitiesSchema, { features: [FEATURE_IAM_AVATAR_UPLOAD] });
    let resolveUpload!: (resp: { user: User }) => void;
    mocks.uploadMyAvatar.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveUpload = resolve;
        }),
    );

    const { qc, invalidateSpy, rerender } = renderProfileCard({ capabilities });

    await user.click(screen.getByRole('button', { name: 'Change avatar' }));
    const dialog = await screen.findByRole('dialog');
    const fileInput = dialog.querySelector<HTMLInputElement>('[data-slot="avatar-file-input"]');
    fireEvent.change(fileInput!, { target: { files: [new File([PNG_MAGIC], 'me.png', { type: 'image/png' })] } });
    await waitFor(() => {
      expect(dialog.querySelector('[data-slot="avatar-crop-stage"]')).toBeTruthy();
    });
    await user.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => {
      expect(mocks.uploadMyAvatar).toHaveBeenCalledTimes(1);
    });

    // Simulate logout/account switch while upload is in flight.
    const otherUser = makeUser({ id: 'usr_other_user', avatarUrl: '/avatars/u/other.png' });
    qc.setQueryData(portalQueryKeys.me, create(GetMeResponseSchema, { user: otherUser }));
    rerender(
      <QueryClientProvider client={qc}>
        <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>
          <ProfileCard user={otherUser} capabilities={capabilities} />
        </UiLabelsProvider>
      </QueryClientProvider>,
    );

    resolveUpload({ user: makeUser({ avatarUrl: '/avatars/u/stale-alice.png' }) });
    await waitFor(() => {
      expect(qc.getQueryData<{ user?: User }>(portalQueryKeys.me)?.user?.avatarUrl).toBe('/avatars/u/other.png');
    });
    expect(invalidateSpy).not.toHaveBeenCalled();
    expect(mocks.toastSuccess).not.toHaveBeenCalled();
  });

  it('ignores upload completion after logout clears query cache and unmounts ProfileCard', async () => {
    const user = userEvent.setup();
    const capabilities = create(SiteCapabilitiesSchema, { features: [FEATURE_IAM_AVATAR_UPLOAD] });
    let resolveUpload!: (resp: { user: User }) => void;
    mocks.uploadMyAvatar.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveUpload = resolve;
        }),
    );

    const { qc, invalidateSpy, unmount } = renderProfileCard({ capabilities });

    await user.click(screen.getByRole('button', { name: 'Change avatar' }));
    const dialog = await screen.findByRole('dialog');
    const fileInput = dialog.querySelector<HTMLInputElement>('[data-slot="avatar-file-input"]');
    fireEvent.change(fileInput!, { target: { files: [new File([PNG_MAGIC], 'me.png', { type: 'image/png' })] } });
    await waitFor(() => {
      expect(dialog.querySelector('[data-slot="avatar-crop-stage"]')).toBeTruthy();
    });
    await user.click(within(dialog).getByRole('button', { name: 'Save' }));
    await waitFor(() => {
      expect(mocks.uploadMyAvatar).toHaveBeenCalledTimes(1);
    });

    // Simulate logout: clear React Query cache and unmount the authenticated view before upload resolves.
    qc.clear();
    unmount();

    resolveUpload({ user: makeUser({ avatarUrl: '/avatars/u/after-logout.png' }) });
    await Promise.resolve();
    await Promise.resolve();

    expect(qc.getQueryData(portalQueryKeys.me)).toBeUndefined();
    expect(invalidateSpy).not.toHaveBeenCalled();
    expect(mocks.toastSuccess).not.toHaveBeenCalled();
    expect(mocks.toastError).not.toHaveBeenCalled();
  });
});

describe('ProfileCard handle editing', () => {
  beforeEach(() => {
    setActiveLocale('en-US');
    vi.clearAllMocks();
  });

  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  it('renders a two-line identity without email or clear controls and validates required handle inline', async () => {
    const user = userEvent.setup();
    mocks.updateMyProfile.mockResolvedValueOnce({ user: makeUser({ handle: 'alice_1' }) });

    const { qc, invalidateSpy, rerender } = renderProfileCard({ user: makeUser({ handle: 'alice' }) });

    expect(screen.getByText('Alice Example')).toBeTruthy();
    expect(screen.getByText('@alice')).toBeTruthy();
    expect(screen.queryByText('alice@example.com')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Add handle' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Clear handle' })).toBeNull();

    await user.click(screen.getByRole('button', { name: 'Edit handle' }));
    const input = screen.getByRole('textbox', { name: 'Handle' });

    // Reject empty and whitespace-only values inline with required error without calling backend.
    await user.clear(input);
    await user.click(screen.getByRole('button', { name: 'Confirm' }));
    expect(screen.getByText(getMessages('en-US').error_violation_required())).toBeTruthy();
    expect(input.getAttribute('aria-invalid')).toBe('true');
    expect(mocks.updateMyProfile).not.toHaveBeenCalled();

    await user.type(input, '   ');
    await user.click(screen.getByRole('button', { name: 'Confirm' }));
    expect(screen.getByText(getMessages('en-US').error_violation_required())).toBeTruthy();
    expect(mocks.updateMyProfile).not.toHaveBeenCalled();

    // Reject bare "@" and invalid formats client-side without calling backend.
    await user.clear(input);
    await user.type(input, '@');
    await user.click(screen.getByRole('button', { name: 'Confirm' }));
    expect(screen.getByText(getMessages('en-US').account_handleFormatError())).toBeTruthy();
    expect(mocks.updateMyProfile).not.toHaveBeenCalled();

    await user.clear(input);
    await user.type(input, 'alice..1');
    await user.click(screen.getByRole('button', { name: 'Confirm' }));
    expect(screen.getByText(getMessages('en-US').account_handleFormatError())).toBeTruthy();
    expect(mocks.updateMyProfile).not.toHaveBeenCalled();

    // Strips leading "@" and lowercases before submitting.
    await user.clear(input);
    await user.type(input, '@Alice_1');
    await user.click(screen.getByRole('button', { name: 'Confirm' }));

    await waitFor(() => {
      expect(mocks.updateMyProfile).toHaveBeenCalledWith({ handle: 'alice_1' });
      expect(qc.getQueryData<{ user?: User }>(portalQueryKeys.me)?.user?.handle).toBe('alice_1');
      expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: portalQueryKeys.me });
      expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: portalQueryKeys.tenantMembersAll });
      expect(mocks.toastSuccess).toHaveBeenCalledWith('Saved');
    });

    const updatedUser = makeUser({ handle: 'alice_1' });
    rerender(
      <QueryClientProvider client={qc}>
        <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>
          <ProfileCard user={updatedUser} />
        </UiLabelsProvider>
      </QueryClientProvider>,
    );
    expect(screen.getByText('@alice_1')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Clear handle' })).toBeNull();
  });

  it('renders a two-line loading skeleton matching TenantInfoCard', () => {
    const { container } = renderProfileCard({ loading: true });
    expect(container.querySelectorAll('[data-slot="skeleton"]')).toHaveLength(3);
  });

  it('surfaces localized inline errors for iam.handle_taken and iam.handle_reserved', async () => {
    const user = userEvent.setup();
    mocks.updateMyProfile
      .mockRejectedValueOnce(
        new MemohApiError({
          code: 'iam.handle_taken',
          kind: 'conflict',
          status: 409,
          message: 'RAW_HANDLE_TAKEN',
          retryable: false,
          retryAfterMs: null,
          requestId: null,
          traceId: null,
          fieldViolations: [{ field: 'handle', code: 'conflict', description: '', params: {} }],
          metadata: {},
          cause: undefined,
        }),
      )
      .mockRejectedValueOnce(
        new MemohApiError({
          code: 'iam.handle_reserved',
          kind: 'invalid_input',
          status: 400,
          message: 'RAW_HANDLE_RESERVED',
          retryable: false,
          retryAfterMs: null,
          requestId: null,
          traceId: null,
          fieldViolations: [{ field: 'handle', code: 'not_allowed', description: '', params: {} }],
          metadata: {},
          cause: undefined,
        }),
      );

    renderProfileCard({ user: makeUser({ handle: 'alice' }) });

    await user.click(screen.getByRole('button', { name: 'Edit handle' }));
    const input = screen.getByRole('textbox', { name: 'Handle' });
    await user.clear(input);
    await user.type(input, 'taken_name');
    await user.click(screen.getByRole('button', { name: 'Confirm' }));

    expect(await screen.findByText(getMessages('en-US').error_code_iam_handle_taken())).toBeTruthy();
    expect(screen.queryByText(/RAW_HANDLE_TAKEN/)).toBeNull();

    await user.clear(input);
    await user.type(input, 'admin');
    await user.click(screen.getByRole('button', { name: 'Confirm' }));

    expect(await screen.findByText(getMessages('en-US').error_code_iam_handle_reserved())).toBeTruthy();
    expect(screen.queryByText(/RAW_HANDLE_RESERVED/)).toBeNull();
  });
});
