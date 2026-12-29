import { create, type MessageInitShape } from '@bufbuild/protobuf';
import {
  GetCurrentTenantResponseSchema,
  ListMyTenantsResponseSchema,
  MemohApiError,
  SiteCapabilitiesSchema,
  TenantMembershipSchema,
  TenantSchema,
  type Tenant,
} from '@memoh/api-sdk';
import { UiLabelsProvider } from '@memoh/ui';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { TENANT_SLUG_TAKEN_CODE } from '#shared/api/errors';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { TENANT_ID_HEADER } from '#shared/api/transport';
import { FEATURE_IAM_AVATAR_UPLOAD } from '#shared/auth/capabilities';
import { getMessages, setActiveLocale } from '#shared/i18n';
import { setActiveTenantId } from '#shared/session/tenantStore';
import { TenantInfoCard, type TenantInfoCardProps } from './TenantInfoCard';

const PNG_MAGIC = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d]);

const mocks = vi.hoisted(() => ({
  updateTenant: vi.fn<(req: unknown) => Promise<unknown>>(),
  uploadTenantAvatar: vi.fn<(req: unknown, opts?: unknown) => Promise<unknown>>(),
  deleteTenantAvatar: vi.fn<(req: unknown, opts?: unknown) => Promise<unknown>>(),
  createTenant: vi.fn<(req: unknown) => Promise<unknown>>(),
  switchTenant: vi.fn<(tenantId: string) => void>(),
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
  tenantClient: {
    updateTenant: mocks.updateTenant,
    uploadTenantAvatar: mocks.uploadTenantAvatar,
    deleteTenantAvatar: mocks.deleteTenantAvatar,
    createTenant: mocks.createTenant,
  },
}));

vi.mock('#shared/auth/useAuth', () => ({
  useSwitchTenant: () => mocks.switchTenant,
}));

function makeTenant(overrides: MessageInitShape<typeof TenantSchema> = {}): Tenant {
  return create(TenantSchema, {
    id: 'tnt_01j8examp1eteam1d000000001',
    displayName: 'Acme Corp',
    slug: '01a2694a-0b81-7b47-abe8-1b5f38a6aae2',
    status: 'ACTIVE',
    ...overrides,
  });
}

function makeSlugTakenError(): MemohApiError {
  return new MemohApiError({
    code: TENANT_SLUG_TAKEN_CODE,
    kind: 'conflict',
    status: 409,
    message: 'tenant slug is already taken',
    retryable: false,
    retryAfterMs: null,
    requestId: null,
    traceId: null,
    fieldViolations: [],
    metadata: {},
    cause: undefined,
  });
}

function renderCard(props: Partial<TenantInfoCardProps> = {}) {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  const invalidateSpy = vi.spyOn(qc, 'invalidateQueries');
  const merged: TenantInfoCardProps = {
    tenant: makeTenant(),
    myRole: 'OWNER',
    canManageTenant: true,
    multiTenant: true,
    ...props,
  };

  const view = render(
    <QueryClientProvider client={qc}>
      <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>
        <TenantInfoCard {...merged} />
      </UiLabelsProvider>
    </QueryClientProvider>,
  );

  return { ...view, qc, invalidateSpy };
}

describe('TenantInfoCard', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
    setActiveTenantId('tnt_01a2694a0b817b47abe81b5f38a6aae2');
    vi.clearAllMocks();
  });

  afterEach(() => {
    cleanup();
  });

  it('renders a single-row identity card without outer heading, open inputs, Save footer, or Team ID and keeps dynamic tenant data masked', () => {
    renderCard();

    expect(screen.queryByRole('heading', { name: 'Team details' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Save' })).toBeNull();
    expect(screen.queryByLabelText('Team name')).toBeNull();
    expect(screen.queryByLabelText('Slug')).toBeNull();
    expect(screen.queryByText('Slug')).toBeNull();
    expect(screen.queryByText('Team ID')).toBeNull();
    expect(screen.queryByText('tnt_01j8examp1eteam1d000000001')).toBeNull();

    const nameText = screen.getByText('Acme Corp');
    const roleText = screen.getByText('Owner');
    const slugText = screen.getByText('@01a2694a-0b81-7b47-abe8-1b5f38a6aae2');

    expect(nameText.closest('[data-sentry-unmask]')).toBeNull();
    expect(slugText.closest('[data-sentry-unmask]')).toBeNull();
    expect(roleText.closest('[data-sentry-unmask]')).toBeTruthy();

    expect(screen.getByRole('button', { name: 'Edit team name' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Edit slug' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Create team' })).toBeTruthy();
  });

  it('renders a single-row loading skeleton matching ProfileCard', () => {
    const { container } = renderCard({ loading: true, tenant: undefined });

    expect(container.querySelectorAll('.ui-skeleton')).toHaveLength(3);
    expect(screen.queryByRole('button', { name: 'Edit team name' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Edit slug' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Create team' })).toBeNull();
  });

  it('supports inline displayName editing with Enter/Check commit, Escape cancel, no-op skip, and validation', async () => {
    const user = userEvent.setup();
    mocks.updateTenant.mockResolvedValue({
      tenant: makeTenant({ displayName: 'Acme Labs' }),
    });

    const { invalidateSpy } = renderCard();

    // Open inline editor -> Create team hides to give full width; unchanged confirm skips RPC.
    await user.click(screen.getByRole('button', { name: 'Edit team name' }));
    expect(screen.queryByRole('button', { name: 'Create team' })).toBeNull();
    const initialInput = screen.getByLabelText<HTMLInputElement>('Team name');
    expect(initialInput.value).toBe('Acme Corp');
    expect(initialInput.closest('[data-sentry-unmask]')).toBeNull();
    await user.click(screen.getByRole('button', { name: 'Confirm' }));
    expect(mocks.updateTenant).not.toHaveBeenCalled();
    expect(screen.queryByLabelText('Team name')).toBeNull();
    expect(screen.getByRole('button', { name: 'Create team' })).toBeTruthy();

    // Escape cancels without saving and does not bubble a handled Escape to parent overlays.
    await user.click(screen.getByRole('button', { name: 'Edit team name' }));
    const cancelInput = screen.getByLabelText<HTMLInputElement>('Team name');
    await user.clear(cancelInput);
    await user.type(cancelInput, 'Discarded Team{Escape}');
    expect(screen.queryByLabelText('Team name')).toBeNull();
    expect(screen.getByText('Acme Corp')).toBeTruthy();
    expect(mocks.updateTenant).not.toHaveBeenCalled();

    // Empty name stays in edit mode with localized required error and skips RPC.
    await user.click(screen.getByRole('button', { name: 'Edit team name' }));
    const emptyInput = screen.getByLabelText<HTMLInputElement>('Team name');
    await user.clear(emptyInput);
    await user.click(screen.getByRole('button', { name: 'Confirm' }));
    expect(await screen.findByText(getMessages('en-US').error_violation_required())).toBeTruthy();
    expect(screen.getByLabelText<HTMLInputElement>('Team name').getAttribute('aria-invalid')).toBe('true');
    expect(mocks.updateTenant).not.toHaveBeenCalled();

    // Overlong name (> 120 chars) stays in edit mode with localized max-length error and skips RPC.
    const overlongInput = screen.getByLabelText<HTMLInputElement>('Team name');
    fireEvent.change(overlongInput, { target: { value: 'a'.repeat(121) } });
    fireEvent.keyDown(overlongInput, { key: 'Enter' });
    expect(await screen.findByText(getMessages('en-US').error_violation_max_length_max({ max: '120' }))).toBeTruthy();
    expect(screen.getByLabelText<HTMLInputElement>('Team name').value).toBe('a'.repeat(121));
    expect(mocks.updateTenant).not.toHaveBeenCalled();

    // Valid name commits on Enter, invalidates tenant queries, and shows saved toast.
    const validInput = screen.getByLabelText<HTMLInputElement>('Team name');
    fireEvent.change(validInput, { target: { value: '' } });
    await user.type(validInput, '  Acme Labs  {Enter}');

    await waitFor(() => {
      expect(mocks.updateTenant).toHaveBeenCalledWith({ displayName: 'Acme Labs' });
    });
    expect(invalidateSpy).toHaveBeenCalledWith({
      queryKey: portalQueryKeys.currentTenant('tnt_01a2694a0b817b47abe81b5f38a6aae2'),
      exact: true,
    });
    expect(invalidateSpy).toHaveBeenCalledWith({
      queryKey: portalQueryKeys.myTenants,
    });
    expect(mocks.toastSuccess).toHaveBeenCalledTimes(1);
  });

  it('preserves displayName draft in place with a single inline error and no toast or focus hijack on API failure', async () => {
    const user = userEvent.setup();
    let rejectNameSave!: (reason?: unknown) => void;
    mocks.updateTenant.mockImplementationOnce(
      () =>
        new Promise((_resolve, reject) => {
          rejectNameSave = reject;
        }),
    );

    renderCard();

    await user.click(screen.getByRole('button', { name: 'Edit team name' }));
    const input = screen.getByLabelText<HTMLInputElement>('Team name');
    await user.clear(input);
    await user.type(input, 'Broken Name{Enter}');

    // Input remains mounted and disabled while pending so the user can move to the sibling field.
    await waitFor(() => {
      expect(input.disabled).toBe(true);
    });

    await user.click(screen.getByRole('button', { name: 'Edit slug' }));
    const slugInput = screen.getByLabelText<HTMLInputElement>('Slug');
    expect(document.activeElement).toBe(slugInput);

    rejectNameSave(
      new MemohApiError({
        code: 'internal_error',
        kind: 'internal',
        status: 500,
        message: 'RAW_BACKEND_ERROR',
        retryable: false,
        retryAfterMs: null,
        requestId: 'req_name_500',
        traceId: null,
        fieldViolations: [],
        metadata: {},
        cause: undefined,
      }),
    );

    await waitFor(() => {
      expect(input.disabled).toBe(false);
    });
    expect(screen.getByLabelText<HTMLInputElement>('Team name')).toBe(input);
    expect(input.value).toBe('Broken Name');
    expect(input.getAttribute('aria-invalid')).toBe('true');
    expect(screen.getByRole('alert')).toBeTruthy();
    expect(screen.queryByText('RAW_BACKEND_ERROR')).toBeNull();
    expect(mocks.toastError).not.toHaveBeenCalled();
    // Async failure on name must not steal focus back from the sibling slug editor.
    expect(document.activeElement).toBe(slugInput);
  });

  it('allows keyboard Tab to Cancel without committing and avoids keyboard focus traps on invalid drafts', async () => {
    const user = userEvent.setup();
    renderCard();

    // Tabbing from team name to Cancel cancels cleanly without firing updateTenant.
    await user.click(screen.getByRole('button', { name: 'Edit team name' }));
    const nameInput = screen.getByLabelText<HTMLInputElement>('Team name');
    await user.clear(nameInput);
    await user.type(nameInput, 'Temp Name');
    await user.tab();
    expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Confirm' }));
    await user.tab();
    expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Cancel' }));
    expect(mocks.updateTenant).not.toHaveBeenCalled();
    await user.keyboard('{Enter}');
    expect(screen.queryByLabelText('Team name')).toBeNull();

    // Invalid empty name stays mounted without remounting or trapping Tab focus.
    await user.click(screen.getByRole('button', { name: 'Edit team name' }));
    const invalidInput = screen.getByLabelText<HTMLInputElement>('Team name');
    await user.clear(invalidInput);
    await user.keyboard('{Enter}');
    expect(await screen.findByText(getMessages('en-US').error_violation_required())).toBeTruthy();
    expect(screen.getByLabelText<HTMLInputElement>('Team name')).toBe(invalidInput);
    await user.tab();
    expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Confirm' }));
    await user.tab();
    expect(document.activeElement).toBe(screen.getByRole('button', { name: 'Cancel' }));
    expect(mocks.updateTenant).not.toHaveBeenCalled();
  });

  it('normalizes and saves inline slug updates and invalidates tenant queries', async () => {
    const user = userEvent.setup();
    mocks.updateTenant.mockResolvedValue({
      tenant: makeTenant({ slug: 'acme-cloud' }),
    });

    const { invalidateSpy } = renderCard();

    await user.click(screen.getByRole('button', { name: 'Edit slug' }));
    expect(screen.queryByRole('button', { name: 'Create team' })).toBeNull();
    const slugInput = screen.getByLabelText<HTMLInputElement>('Slug');
    expect(slugInput.value).toBe('01a2694a-0b81-7b47-abe8-1b5f38a6aae2');
    expect(slugInput.closest('[data-sentry-unmask]')).toBeNull();

    // Unchanged slug closes silently without RPC and restores Create team action.
    await user.click(screen.getByRole('button', { name: 'Confirm' }));
    expect(mocks.updateTenant).not.toHaveBeenCalled();
    expect(screen.queryByLabelText('Slug')).toBeNull();
    expect(screen.getByRole('button', { name: 'Create team' })).toBeTruthy();

    // Escape cancels slug edit without saving.
    await user.click(screen.getByRole('button', { name: 'Edit slug' }));
    const cancelSlugInput = screen.getByLabelText<HTMLInputElement>('Slug');
    await user.clear(cancelSlugInput);
    await user.type(cancelSlugInput, 'discarded-slug{Escape}');
    expect(screen.queryByLabelText('Slug')).toBeNull();
    expect(screen.getByText('@01a2694a-0b81-7b47-abe8-1b5f38a6aae2')).toBeTruthy();
    expect(mocks.updateTenant).not.toHaveBeenCalled();

    // Trimmed & lowercased slug commits cleanly.
    await user.click(screen.getByRole('button', { name: 'Edit slug' }));
    const editInput = screen.getByLabelText<HTMLInputElement>('Slug');
    await user.clear(editInput);
    await user.type(editInput, '  Acme-Cloud  ');
    await user.click(screen.getByRole('button', { name: 'Confirm' }));

    await waitFor(() => {
      expect(mocks.updateTenant).toHaveBeenCalledWith({ slug: 'acme-cloud' });
    });
    expect(invalidateSpy).toHaveBeenCalledWith({
      queryKey: portalQueryKeys.currentTenant('tnt_01a2694a0b817b47abe81b5f38a6aae2'),
      exact: true,
    });
    expect(invalidateSpy).toHaveBeenCalledWith({
      queryKey: portalQueryKeys.myTenants,
    });
    expect(mocks.toastSuccess).toHaveBeenCalledTimes(1);
  });

  it.each([
    ['too short', 'a'],
    ['leading hyphen', '-acme'],
    ['trailing hyphen', 'acme-'],
    ['underscore', 'acme_labs'],
    ['too long', 'a'.repeat(64)],
  ])('rejects invalid slug (%s), preserves draft, and skips updateTenant', async (_label, invalidSlug) => {
    const user = userEvent.setup();
    renderCard();

    await user.click(screen.getByRole('button', { name: 'Edit slug' }));
    const slugInput = screen.getByLabelText<HTMLInputElement>('Slug');

    await user.clear(slugInput);
    await user.type(slugInput, invalidSlug);
    await user.click(screen.getByRole('button', { name: 'Confirm' }));

    expect(await screen.findByText('Use 2–63 lowercase letters, numbers, or interior hyphens.')).toBeTruthy();
    const restoredInput = screen.getByLabelText<HTMLInputElement>('Slug');
    expect(restoredInput.value).toBe(invalidSlug);
    expect(restoredInput.getAttribute('aria-invalid')).toBe('true');
    expect(mocks.updateTenant).not.toHaveBeenCalled();
  });

  it('maps iam.tenant_slug_taken to an inline slug error and preserves draft without extra toast', async () => {
    const user = userEvent.setup();
    mocks.updateTenant.mockRejectedValue(makeSlugTakenError());

    renderCard();

    await user.click(screen.getByRole('button', { name: 'Edit slug' }));
    const slugInput = screen.getByLabelText<HTMLInputElement>('Slug');
    await user.clear(slugInput);
    await user.type(slugInput, 'taken-tenant{Enter}');

    expect(await screen.findByText('This slug is already in use. Choose another one.')).toBeTruthy();
    const restoredInput = screen.getByLabelText<HTMLInputElement>('Slug');
    expect(restoredInput.value).toBe('taken-tenant');
    expect(restoredInput.getAttribute('aria-invalid')).toBe('true');
    expect(mocks.toastError).not.toHaveBeenCalled();
  });

  it('creates a tenant with displayName only and lets the backend derive the slug', async () => {
    const user = userEvent.setup();
    mocks.createTenant.mockResolvedValue({
      membership: {
        tenant: makeTenant({ id: 'tnt_new_1', displayName: 'New Tenant', slug: 'new-tenant-k9m4px' }),
      },
    });

    const { invalidateSpy } = renderCard();

    await user.click(screen.getByRole('button', { name: 'Create team' }));
    const dialog = await screen.findByRole('dialog');
    expect(within(dialog).queryByLabelText('Slug')).toBeNull();

    await user.type(within(dialog).getByLabelText('Team name'), 'New Tenant');
    await user.click(within(dialog).getByRole('button', { name: 'Create' }));

    await waitFor(() => {
      expect(mocks.createTenant).toHaveBeenCalledWith({ displayName: 'New Tenant' });
    });
    expect(mocks.switchTenant).toHaveBeenCalledWith('tnt_new_1');
    expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: portalQueryKeys.myTenants });
  });

  it('keeps Create team reachable when current tenant query fails', async () => {
    const user = userEvent.setup();
    const onRetry = vi.fn<() => void>();
    renderCard({
      tenant: undefined,
      error: new MemohApiError({
        code: 'internal_error',
        kind: 'internal',
        status: 500,
        message: 'RAW_ERR',
        retryable: false,
        retryAfterMs: null,
        requestId: 'req_err_1',
        traceId: null,
        fieldViolations: [],
        metadata: {},
        cause: undefined,
      }),
      onRetry,
    });

    expect(screen.getByRole('alert')).toBeTruthy();
    expect(screen.getByText('req_err_1')).toBeTruthy();
    await user.click(screen.getByRole('button', { name: 'Create team' }));
    expect(await screen.findByRole('dialog')).toBeTruthy();
  });

  it('renders read-only identity with @slug and role label without edit controls for MEMBER', () => {
    renderCard({
      myRole: 'MEMBER',
      canManageTenant: false,
      capabilities: create(SiteCapabilitiesSchema, { features: [FEATURE_IAM_AVATAR_UPLOAD] }),
    });

    expect(screen.getByText('Acme Corp')).toBeTruthy();
    expect(screen.getByText('Member')).toBeTruthy();
    expect(screen.getByText('@01a2694a-0b81-7b47-abe8-1b5f38a6aae2')).toBeTruthy();
    expect(screen.queryByRole('button', { name: 'Edit team name' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Edit slug' })).toBeNull();
    expect(screen.queryByLabelText('Team name')).toBeNull();
    expect(screen.queryByLabelText('Slug')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Save' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Change team avatar' })).toBeNull();
  });

  it('allows managers to upload and remove team avatar with locked tenant header, immediate cache sync, and mid-flight tenant-switch/logout safety', async () => {
    const user = userEvent.setup();
    const originalCreateImageBitmap = globalThis.createImageBitmap;
    vi.spyOn(URL, 'createObjectURL').mockReturnValue('blob:https://memoh.local/team-preview');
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

    const tenantId = 'tnt_01j8examp1eteam1d000000001';
    setActiveTenantId(tenantId);
    const capabilities = create(SiteCapabilitiesSchema, { features: [FEATURE_IAM_AVATAR_UPLOAD] });
    const initialTenant = makeTenant({ id: tenantId, avatarUrl: '/avatars/t/acme-v1.png' });
    const updatedTenant = makeTenant({ id: tenantId, avatarUrl: '/avatars/t/acme-v2.png' });
    const clearedTenant = makeTenant({ id: tenantId, avatarUrl: '' });

    mocks.uploadTenantAvatar
      .mockRejectedValueOnce(
        new MemohApiError({
          code: 'iam.avatar_invalid_image',
          kind: 'invalid_input',
          status: 400,
          message: 'RAW_INVALID_IMAGE',
          retryable: false,
          retryAfterMs: null,
          requestId: null,
          traceId: null,
          fieldViolations: [{ field: 'image_data', code: 'invalid_format', description: '', params: {} }],
          metadata: {},
          cause: undefined,
        }),
      )
      .mockResolvedValueOnce({ tenant: updatedTenant });
    mocks.deleteTenantAvatar.mockResolvedValueOnce({ tenant: clearedTenant });

    try {
      const { qc, invalidateSpy } = renderCard({
        tenant: initialTenant,
        capabilities,
      });
      qc.setQueryData(
        portalQueryKeys.currentTenant(tenantId),
        create(GetCurrentTenantResponseSchema, { tenant: initialTenant, myRole: 'OWNER' }),
      );
      qc.setQueryData(
        portalQueryKeys.myTenants,
        create(ListMyTenantsResponseSchema, {
          items: [create(TenantMembershipSchema, { tenant: initialTenant })],
        }),
      );

      await user.click(screen.getByRole('button', { name: 'Change team avatar' }));
      const dialog = await screen.findByRole('dialog');
      const fileInput = dialog.querySelector<HTMLInputElement>('[data-slot="avatar-file-input"]');
      expect(fileInput).toBeTruthy();
      fireEvent.change(fileInput!, { target: { files: [new File([PNG_MAGIC], 'team.png', { type: 'image/png' })] } });
      await waitFor(() => {
        expect(dialog.querySelector('[data-slot="avatar-crop-stage"]')).toBeTruthy();
      });

      // Failed upload surfaces localized error and keeps dialog open.
      await user.click(within(dialog).getByRole('button', { name: 'Save' }));
      await waitFor(() => {
        expect(mocks.toastError).toHaveBeenCalledWith(getMessages('en-US').error_code_iam_avatar_invalid_image());
      });
      expect(screen.getByRole('dialog')).toBeTruthy();

      // Retry upload passes explicit X-Memoh-Tenant-ID header and immediately updates both caches.
      await user.click(within(dialog).getByRole('button', { name: 'Save' }));
      await waitFor(() => {
        expect(mocks.uploadTenantAvatar).toHaveBeenCalledTimes(2);
        expect(mocks.uploadTenantAvatar).toHaveBeenLastCalledWith(
          expect.objectContaining({ contentType: 'image/png' }),
          { headers: { [TENANT_ID_HEADER]: tenantId } },
        );
        expect(qc.getQueryData<{ tenant?: Tenant }>(portalQueryKeys.currentTenant(tenantId))?.tenant?.avatarUrl).toBe(
          '/avatars/t/acme-v2.png',
        );
        expect(
          qc.getQueryData<{ items?: readonly { tenant?: Tenant }[] }>(portalQueryKeys.myTenants)?.items?.[0]?.tenant
            ?.avatarUrl,
        ).toBe('/avatars/t/acme-v2.png');
        expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: portalQueryKeys.currentTenant(tenantId), exact: true });
        expect(invalidateSpy).toHaveBeenCalledWith({ queryKey: portalQueryKeys.myTenants });
        expect(mocks.toastSuccess).toHaveBeenCalledWith('Saved');
        expect(screen.queryByRole('dialog')).toBeNull();
      });

      // Remove avatar passes explicit X-Memoh-Tenant-ID header and updates caches cleanly.
      await user.click(screen.getByRole('button', { name: 'Change team avatar' }));
      const reopened = await screen.findByRole('dialog');
      await user.click(within(reopened).getByRole('button', { name: 'Remove' }));

      await waitFor(() => {
        expect(mocks.deleteTenantAvatar).toHaveBeenCalledWith({}, { headers: { [TENANT_ID_HEADER]: tenantId } });
        expect(qc.getQueryData<{ tenant?: Tenant }>(portalQueryKeys.currentTenant(tenantId))?.tenant?.avatarUrl).toBe(
          '',
        );
        expect(screen.queryByRole('dialog')).toBeNull();
      });

      // Mid-flight tenant switch: upload started on tenantA resolves after switching to tenantB -> no false toast.
      mocks.toastSuccess.mockClear();
      let resolveSwitchUpload!: (resp: { tenant: Tenant }) => void;
      mocks.uploadTenantAvatar.mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            resolveSwitchUpload = resolve;
          }),
      );
      await user.click(screen.getByRole('button', { name: 'Change team avatar' }));
      const switchDialog = await screen.findByRole('dialog');
      fireEvent.change(switchDialog.querySelector<HTMLInputElement>('[data-slot="avatar-file-input"]')!, {
        target: { files: [new File([PNG_MAGIC], 'team.png', { type: 'image/png' })] },
      });
      await waitFor(() => {
        expect(switchDialog.querySelector('[data-slot="avatar-crop-stage"]')).toBeTruthy();
      });
      await user.click(within(switchDialog).getByRole('button', { name: 'Save' }));
      await waitFor(() => {
        expect(mocks.uploadTenantAvatar).toHaveBeenCalledTimes(3);
      });

      // Switch to tenant B before upload resolves.
      setActiveTenantId('tnt_other_tenant');
      resolveSwitchUpload({ tenant: makeTenant({ id: tenantId, avatarUrl: '/avatars/t/acme-v3.png' }) });
      await waitFor(() => {
        expect(qc.getQueryData<{ tenant?: Tenant }>(portalQueryKeys.currentTenant(tenantId))?.tenant?.avatarUrl).toBe(
          '/avatars/t/acme-v3.png',
        );
      });
      expect(mocks.toastSuccess).not.toHaveBeenCalled();

      // Mid-flight logout (activeTenantId -> null): zero cache updates or toasts.
      invalidateSpy.mockClear();
      setActiveTenantId(tenantId);
      let resolveLogoutUpload!: (resp: { tenant: Tenant }) => void;
      mocks.uploadTenantAvatar.mockImplementationOnce(
        () =>
          new Promise((resolve) => {
            resolveLogoutUpload = resolve;
          }),
      );
      await user.click(screen.getByRole('button', { name: 'Change team avatar' }));
      const logoutDialog = await screen.findByRole('dialog');
      fireEvent.change(logoutDialog.querySelector<HTMLInputElement>('[data-slot="avatar-file-input"]')!, {
        target: { files: [new File([PNG_MAGIC], 'team.png', { type: 'image/png' })] },
      });
      await waitFor(() => {
        expect(logoutDialog.querySelector('[data-slot="avatar-crop-stage"]')).toBeTruthy();
      });
      await user.click(within(logoutDialog).getByRole('button', { name: 'Save' }));
      await waitFor(() => {
        expect(mocks.uploadTenantAvatar).toHaveBeenCalledTimes(4);
      });
      setActiveTenantId(null);
      resolveLogoutUpload({ tenant: makeTenant({ id: tenantId, avatarUrl: '/avatars/t/after-logout.png' }) });
      await waitFor(() => {
        expect(screen.queryByRole('dialog')).toBeNull();
      });
      expect(qc.getQueryData<{ tenant?: Tenant }>(portalQueryKeys.currentTenant(tenantId))?.tenant?.avatarUrl).toBe(
        '/avatars/t/acme-v3.png',
      );
      expect(invalidateSpy).not.toHaveBeenCalled();
      expect(mocks.toastSuccess).not.toHaveBeenCalled();
    } finally {
      vi.restoreAllMocks();
      Object.defineProperty(globalThis, 'createImageBitmap', {
        configurable: true,
        writable: true,
        value: originalCreateImageBitmap,
      });
    }
  });

  it('keeps team name editing and team avatar upload available in single-tenant mode while hiding slug and create-team controls', async () => {
    const user = userEvent.setup();
    mocks.updateTenant.mockResolvedValue({
      tenant: makeTenant({ displayName: 'Selfhost Lab' }),
    });

    renderCard({
      multiTenant: false,
      capabilities: create(SiteCapabilitiesSchema, { features: [FEATURE_IAM_AVATAR_UPLOAD] }),
    });

    expect(screen.getByText('Acme Corp')).toBeTruthy();
    expect(screen.getByText('Owner')).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Edit team name' })).toBeTruthy();
    expect(screen.getByRole('button', { name: 'Change team avatar' })).toBeTruthy();
    expect(screen.queryByText('@01a2694a-0b81-7b47-abe8-1b5f38a6aae2')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Edit slug' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Create team' })).toBeNull();

    await user.click(screen.getByRole('button', { name: 'Edit team name' }));
    const input = screen.getByLabelText<HTMLInputElement>('Team name');
    await user.clear(input);
    await user.type(input, 'Selfhost Lab{Enter}');

    await waitFor(() => {
      expect(mocks.updateTenant).toHaveBeenCalledWith({ displayName: 'Selfhost Lab' });
    });
  });
});
