import { create } from '@bufbuild/protobuf';
import { TimestampSchema } from '@bufbuild/protobuf/wkt';
import { OptOutPolicy, Severity, TenancyMode } from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { PortalProviders } from '#app/PortalProviders';
import { getMessages, setActiveLocale } from '#shared/i18n';
import { NotificationsPanel } from './NotificationsPanel';

const mocks = vi.hoisted(() => ({
  toastError: vi.fn<(msg: unknown) => void>(),
  toastSuccess: vi.fn<(msg: unknown) => void>(),
  listInboxItems: vi.fn<(req: unknown) => Promise<unknown>>(),
  getPreferences: vi.fn<() => Promise<unknown>>(),
  markInboxItemRead: vi.fn<(req: unknown) => Promise<unknown>>(),
  markAllInboxRead: vi.fn<() => Promise<unknown>>(),
  deleteInboxItem: vi.fn<(req: unknown) => Promise<unknown>>(),
  updatePreferences: vi.fn<(req: unknown) => Promise<unknown>>(),
  resetPreferences: vi.fn<() => Promise<unknown>>(),
  getMe: vi.fn<() => Promise<unknown>>(),
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
}));

vi.mock('sonner', () => ({
  Toaster: () => null,
  toast: {
    error: mocks.toastError,
    success: mocks.toastSuccess,
  },
}));

vi.mock('#shared/api/clients', () => ({
  notificationClient: {
    listInboxItems: mocks.listInboxItems,
    getPreferences: mocks.getPreferences,
    markInboxItemRead: mocks.markInboxItemRead,
    markAllInboxRead: mocks.markAllInboxRead,
    deleteInboxItem: mocks.deleteInboxItem,
    updatePreferences: mocks.updatePreferences,
    resetPreferences: mocks.resetPreferences,
  },
  accountClient: {
    getMe: mocks.getMe,
  },
  siteClient: {
    getSiteMeta: mocks.getSiteMeta,
  },
  tenantClient: {
    listMyTenants: vi.fn<() => Promise<unknown>>().mockResolvedValue({ items: [] }),
  },
}));

function makeQueryClient() {
  return new QueryClient({
    defaultOptions: {
      queries: { retry: false },
      mutations: { retry: false },
    },
  });
}

function renderPanel() {
  const qc = makeQueryClient();
  return render(
    <QueryClientProvider client={qc}>
      <NotificationsPanel />
    </QueryClientProvider>,
  );
}

function providerCategoryResolver(category: string): string | undefined {
  if (category === 'QUOTA_ALERTS') return 'Provider Quota Alerts';
  if (category === 'TENANT') return 'Provider Tenant';
  return undefined;
}

function providerChannelResolver(channel: string): string | undefined {
  if (channel === 'push_mobile') return 'Provider Mobile Push';
  if (channel === 'email') return 'Provider Email';
  return undefined;
}

function localCategoryResolver(category: string): string | undefined {
  if (category === 'TENANT') return 'Local Tenant Override';
  return undefined;
}

function localChannelResolver(channel: string): string | undefined {
  if (channel === 'email') return 'Local Email Override';
  return undefined;
}

describe('NotificationsPanel loading states', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
    vi.clearAllMocks();
  });

  afterEach(() => {
    cleanup();
  });

  it('tracks per-row Mark read / Delete loading with cross-disable and keeps previous page on pagination', async () => {
    const user = userEvent.setup();
    mocks.listInboxItems.mockResolvedValueOnce({
      items: [
        {
          id: 'ntf_1',
          title: 'First alert',
          body: 'Details 1',
          category: 'security',
          severity: Severity.WARNING,
          createdAt: create(TimestampSchema, { seconds: 1735689600n, nanos: 0 }),
        },
        {
          id: 'ntf_2',
          title: 'Second alert',
          body: 'Details 2',
          category: 'security',
          severity: Severity.INFO,
          createdAt: create(TimestampSchema, { seconds: 1735689600n, nanos: 0 }),
        },
      ],
      nextPageToken: 'tok_2',
      prevPageToken: '',
    });

    renderPanel();

    expect(await screen.findByText('First alert')).toBeTruthy();

    let resolveMarkRead!: (val: unknown) => void;
    mocks.markInboxItemRead.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveMarkRead = resolve;
        }),
    );

    const markReadButtons = screen.getAllByRole<HTMLButtonElement>('button', { name: 'Mark read' });
    const deleteButtons = screen.getAllByRole<HTMLButtonElement>('button', { name: 'Delete' });
    await user.click(markReadButtons[0]);

    await waitFor(() => {
      expect(markReadButtons[0]?.getAttribute('data-loading')).toBe('true');
      expect(markReadButtons[1]?.getAttribute('data-loading')).toBeNull();
      expect(markReadButtons[1]?.disabled).toBe(true);
      expect(deleteButtons[0]?.disabled).toBe(true);
    });

    resolveMarkRead({});

    // Pagination keeps current items visible while next page loads.
    let resolvePage2!: (val: unknown) => void;
    mocks.listInboxItems.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolvePage2 = resolve;
        }),
    );
    await user.click(screen.getByRole('button', { name: 'Next' }));
    expect(screen.getByText('First alert')).toBeTruthy();

    resolvePage2({
      items: [
        {
          id: 'ntf_3',
          title: 'Page two alert',
          body: '',
          category: 'system',
          severity: Severity.INFO,
          createdAt: create(TimestampSchema, { seconds: 1735689600n, nanos: 0 }),
        },
      ],
      nextPageToken: '',
      prevPageToken: 'tok_1',
    });
    expect(await screen.findByText('Page two alert')).toBeTruthy();
  });

  it('shows Reset SectionAction loading while resetting preferences and disables preference switches', async () => {
    const user = userEvent.setup();
    mocks.listInboxItems.mockResolvedValue({ items: [], nextPageToken: '', prevPageToken: '' });
    mocks.getPreferences.mockResolvedValue({
      preferences: [
        {
          category: 'security',
          optOutPolicy: OptOutPolicy.CONFIGURABLE,
          channels: [{ channel: 'in_app', enabled: true }],
        },
      ],
    });

    renderPanel();

    await user.click(screen.getByRole('tab', { name: 'Preferences' }));
    const resetBtn = await screen.findByRole<HTMLButtonElement>('button', { name: 'Reset to defaults' });
    const toggle = screen.getByRole<HTMLButtonElement>('switch');

    let resolveReset!: (val: unknown) => void;
    mocks.resetPreferences.mockImplementationOnce(
      () =>
        new Promise((resolve) => {
          resolveReset = resolve;
        }),
    );

    await user.click(resetBtn);

    await waitFor(() => {
      expect(resetBtn.getAttribute('data-loading')).toBe('true');
      expect(toggle.getAttribute('aria-disabled') ?? (toggle.disabled ? 'true' : null)).toBe('true');
    });

    resolveReset({});
  });
});

describe('NotificationsPanel localized categories and channels', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
    vi.clearAllMocks();

    mocks.getMe.mockResolvedValue({ user: { id: 'user_1', email: 'alice@example.com' } });
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'local',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US', 'zh-CN', 'ja-JP'],
      capabilities: {
        tenancyMode: TenancyMode.MULTI,
        authMethods: ['password'],
        features: ['notifications.in_app'],
      },
    });
    mocks.listInboxItems.mockResolvedValue({
      items: [
        {
          id: 'ntfi_1',
          title: 'Security notice',
          body: 'Passkey added',
          category: 'SECURITY',
          severity: Severity.CRITICAL,
        },
        {
          id: 'ntfi_2',
          title: 'Maintenance window',
          body: 'Scheduled maintenance',
          category: 'SERVICE_MANDATORY',
          severity: Severity.WARNING,
        },
        {
          id: 'ntfi_3',
          title: 'Weekly digest',
          body: 'Summary ready',
          category: 'OPERATIONAL',
          severity: Severity.INFO,
        },
        {
          id: 'ntfi_4',
          title: 'Future event',
          body: 'Unknown category fallback',
          category: 'QUOTA_ALERTS',
          severity: Severity.INFO,
        },
      ],
      nextPageToken: '',
      prevPageToken: '',
    });
    mocks.getPreferences.mockResolvedValue({
      preferences: [
        {
          category: 'SERVICE_MANDATORY',
          optOutPolicy: OptOutPolicy.REQUIRED,
          channels: [
            { channel: 'in_app', enabled: true, defaultEnabled: true, inherited: true },
            { channel: 'email', enabled: true, defaultEnabled: true, inherited: true },
          ],
        },
        {
          category: 'TENANT',
          optOutPolicy: OptOutPolicy.CONFIGURABLE,
          channels: [
            { channel: 'in_app', enabled: true, defaultEnabled: true, inherited: true },
            { channel: 'push_mobile', enabled: false, defaultEnabled: false, inherited: true },
          ],
        },
      ],
    });
    mocks.updatePreferences.mockResolvedValue({ preferences: [] });
  });

  afterEach(() => {
    setActiveLocale('en-US');
    cleanup();
  });

  it('renders localized inbox category badges and preference labels across locales and sends raw wire codes on toggle', async () => {
    const qc = makeQueryClient();
    render(
      <PortalProviders queryClient={qc}>
        <NotificationsPanel />
      </PortalProviders>,
    );

    const en = getMessages('en-US');
    expect(await screen.findByText(en.notifications_category_security())).toBeTruthy();
    expect(screen.getByText(en.notifications_category_service_mandatory())).toBeTruthy();
    expect(screen.getByText(en.notifications_category_operational())).toBeTruthy();
    expect(screen.getByText('Quota alerts')).toBeTruthy();

    // Raw wire codes are never rendered as visible badge labels.
    expect(screen.queryByText('SECURITY')).toBeNull();
    expect(screen.queryByText('SERVICE_MANDATORY')).toBeNull();
    expect(screen.queryByText('OPERATIONAL')).toBeNull();
    expect(screen.queryByText('QUOTA_ALERTS')).toBeNull();

    // Switch to Preferences tab and inspect localized categories and channels.
    fireEvent.click(screen.getByRole('tab', { name: en.notifications_preferencesTab() }));
    expect(await screen.findByText(en.notifications_category_tenant())).toBeTruthy();
    expect(screen.getByText(en.notifications_category_service_mandatory())).toBeTruthy();
    expect(screen.getAllByText(en.notifications_channel_in_app())).toHaveLength(2);
    expect(screen.getByText(en.notifications_channel_email())).toBeTruthy();
    expect(screen.getByText('Push mobile')).toBeTruthy();

    expect(screen.queryByText('in_app')).toBeNull();
    expect(screen.queryByText('email')).toBeNull();
    expect(screen.queryByText('push_mobile')).toBeNull();
    expect(screen.queryByText('TENANT')).toBeNull();

    // Mandatory switches must visibly present disabled state and ignore clicks.
    const switches = screen.getAllByRole('switch');
    const mandatorySwitch = switches[0];
    expect(mandatorySwitch?.hasAttribute('data-disabled')).toBe(true);
    expect(mandatorySwitch?.getAttribute('aria-disabled')).toBe('true');
    expect(mandatorySwitch?.className).toContain('cursor-not-allowed');
    expect(mandatorySwitch?.className).toContain('opacity-45');
    if (mandatorySwitch) {
      fireEvent.click(mandatorySwitch);
    }
    expect(mocks.updatePreferences).not.toHaveBeenCalled();

    // Toggling the configurable TENANT / in_app switch must still submit raw wire codes.
    const tenantInAppSwitch = switches[2];
    expect(tenantInAppSwitch).toBeTruthy();
    if (tenantInAppSwitch) {
      fireEvent.click(tenantInAppSwitch);
    }

    await waitFor(() => {
      expect(mocks.updatePreferences).toHaveBeenCalledWith({
        patches: [
          {
            category: 'TENANT',
            channel: 'in_app',
            action: { case: 'enabled', value: false },
          },
        ],
      });
    });

    // Switching active locale updates preference category and channel labels reactively.
    act(() => {
      setActiveLocale('zh-CN');
    });
    const zh = getMessages('zh-CN');
    expect(await screen.findByText(zh.notifications_category_tenant())).toBeTruthy();
    expect(screen.getByText(zh.notifications_category_service_mandatory())).toBeTruthy();
    expect(screen.getAllByText(zh.notifications_channel_in_app())).toHaveLength(2);
    expect(screen.getByText(zh.notifications_channel_email())).toBeTruthy();

    act(() => {
      setActiveLocale('ja-JP');
    });
    const ja = getMessages('ja-JP');
    expect(await screen.findByText(ja.notifications_category_tenant())).toBeTruthy();
    expect(screen.getByText(ja.notifications_category_service_mandatory())).toBeTruthy();
    expect(screen.getAllByText(ja.notifications_channel_in_app())).toHaveLength(2);
    expect(screen.getByText(ja.notifications_channel_email())).toBeTruthy();
  });

  it('composes PortalProviders and local NotificationsPanel category/channel resolvers in precedence order', async () => {
    const qc = makeQueryClient();

    render(
      <PortalProviders
        queryClient={qc}
        resolveNotificationCategory={providerCategoryResolver}
        resolveNotificationChannel={providerChannelResolver}
      >
        <NotificationsPanel resolveCategory={localCategoryResolver} resolveChannel={localChannelResolver} />
      </PortalProviders>,
    );

    // Inbox tab picks up PortalProviders custom category label.
    expect(await screen.findByText('Provider Quota Alerts')).toBeTruthy();

    // Preferences tab applies local override > PortalProviders > built-in OSS catalog.
    fireEvent.click(screen.getByRole('tab', { name: getMessages('en-US').notifications_preferencesTab() }));
    expect(await screen.findByText('Local Tenant Override')).toBeTruthy();
    expect(screen.getByText('Local Email Override')).toBeTruthy();
    expect(screen.getByText('Provider Mobile Push')).toBeTruthy();
    expect(screen.getAllByText(getMessages('en-US').notifications_channel_in_app())).toHaveLength(2);
  });

  it('refetches inbox items when active UI locale changes', async () => {
    const qc = makeQueryClient();

    render(
      <PortalProviders queryClient={qc}>
        <NotificationsPanel />
      </PortalProviders>,
    );

    await waitFor(() => {
      expect(mocks.listInboxItems).toHaveBeenCalledTimes(1);
    });

    act(() => {
      setActiveLocale('zh-CN');
    });

    await waitFor(() => {
      expect(mocks.listInboxItems).toHaveBeenCalledTimes(2);
    });
  });
});
