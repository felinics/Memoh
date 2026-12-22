import { create } from '@bufbuild/protobuf';
import { TimestampSchema } from '@bufbuild/protobuf/wkt';
import { OptOutPolicy, ReadStateFilter, Severity, TenancyMode } from '@memoh/api-sdk';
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

  it('renders localized preference labels across locales without inbox category badges and sends raw wire codes on toggle', async () => {
    const qc = makeQueryClient();
    render(
      <PortalProviders queryClient={qc}>
        <NotificationsPanel />
      </PortalProviders>,
    );

    const en = getMessages('en-US');
    expect(await screen.findByText('Security notice')).toBeTruthy();
    expect(screen.getByText('Maintenance window')).toBeTruthy();
    expect(screen.getByText('Weekly digest')).toBeTruthy();
    expect(screen.getByText('Future event')).toBeTruthy();

    // Category badges and raw wire codes are omitted on inbox rows.
    expect(screen.queryByText(en.notifications_category_security())).toBeNull();
    expect(screen.queryByText(en.notifications_category_service_mandatory())).toBeNull();
    expect(screen.queryByText(en.notifications_category_operational())).toBeNull();
    expect(screen.queryByText('Quota alerts')).toBeNull();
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

  it('filters inbox items via the top-right quiet Select and resets page token', async () => {
    const user = userEvent.setup();
    mocks.listInboxItems.mockResolvedValue({
      items: [
        {
          id: 'ntfi_p1',
          title: 'Page one notice',
          body: 'Details',
          category: 'SERVICE_MANDATORY',
          severity: Severity.INFO,
        },
      ],
      nextPageToken: 'tok_2',
      prevPageToken: '',
    });

    renderPanel();
    expect(await screen.findByText('Page one notice')).toBeTruthy();

    await user.click(screen.getByRole('button', { name: 'Next' }));
    await waitFor(() => {
      expect(mocks.listInboxItems).toHaveBeenLastCalledWith({
        readState: ReadStateFilter.UNSPECIFIED,
        pageSize: 25,
        pageToken: 'tok_2',
      });
    });

    const filterSelect = screen.getByRole('combobox', { name: 'Filter by read state' });
    expect(filterSelect.getAttribute('data-variant')).toBe('quiet');
    expect(filterSelect.className).toContain('rounded-full');

    await user.click(filterSelect);
    await user.click(await screen.findByRole('option', { name: 'Unread' }));

    await waitFor(() => {
      expect(mocks.listInboxItems).toHaveBeenLastCalledWith({
        readState: ReadStateFilter.UNREAD,
        pageSize: 25,
        pageToken: '',
      });
    });
  });

  it('resets pageToken when marking all read, marking the last unread item read, or deleting the last item on a later page', async () => {
    const user = userEvent.setup();
    mocks.markAllInboxRead.mockResolvedValue({});
    mocks.markInboxItemRead.mockResolvedValue({});
    mocks.deleteInboxItem.mockResolvedValue({});
    mocks.listInboxItems
      .mockResolvedValueOnce({
        items: [
          {
            id: 'ntfi_u1',
            title: 'Page 1 unread',
            body: 'Body 1',
            category: 'SECURITY',
            severity: Severity.INFO,
          },
        ],
        nextPageToken: 'tok_p2',
        prevPageToken: '',
      })
      .mockResolvedValueOnce({
        items: [
          {
            id: 'ntfi_u2',
            title: 'Page 2 unread',
            body: 'Body 2',
            category: 'SECURITY',
            severity: Severity.INFO,
          },
        ],
        nextPageToken: '',
        prevPageToken: 'tok_p1',
      })
      .mockResolvedValue({
        items: [
          {
            id: 'ntfi_p1_after',
            title: 'Back on page 1',
            body: 'Body after reset',
            category: 'SECURITY',
            severity: Severity.INFO,
          },
        ],
        nextPageToken: 'tok_p2_again',
        prevPageToken: '',
      });

    renderPanel();
    expect(await screen.findByText('Page 1 unread')).toBeTruthy();

    await user.click(screen.getByRole('button', { name: 'Next' }));
    expect(await screen.findByText('Page 2 unread')).toBeTruthy();

    // Mark all read on page 2 must reset pageToken back to page 1.
    await user.click(screen.getByRole('button', { name: 'Mark all read' }));
    await waitFor(() => {
      expect(mocks.listInboxItems).toHaveBeenLastCalledWith({
        readState: ReadStateFilter.UNSPECIFIED,
        pageSize: 25,
        pageToken: '',
      });
    });

    // Switch to Unread filter, advance to page 2 with a single unread item, and mark it read -> resets to page 1.
    await user.click(screen.getByRole('combobox', { name: 'Filter by read state' }));
    await user.click(await screen.findByRole('option', { name: 'Unread' }));
    await waitFor(() => {
      expect(mocks.listInboxItems).toHaveBeenLastCalledWith({
        readState: ReadStateFilter.UNREAD,
        pageSize: 25,
        pageToken: '',
      });
    });

    mocks.listInboxItems.mockResolvedValueOnce({
      items: [
        {
          id: 'ntfi_last_unread',
          title: 'Last unread on page 2',
          body: 'Only unread item here',
          category: 'SECURITY',
          severity: Severity.INFO,
        },
      ],
      nextPageToken: '',
      prevPageToken: 'tok_p1',
    });
    await user.click(screen.getByRole('button', { name: 'Next' }));
    expect(await screen.findByText('Last unread on page 2')).toBeTruthy();

    await user.click(screen.getByRole('button', { name: 'Mark read' }));
    await waitFor(() => {
      expect(mocks.listInboxItems).toHaveBeenLastCalledWith({
        readState: ReadStateFilter.UNREAD,
        pageSize: 25,
        pageToken: '',
      });
    });

    // Advance to page 2 again and delete the sole item -> resets to page 1.
    mocks.listInboxItems.mockResolvedValueOnce({
      items: [
        {
          id: 'ntfi_last_delete',
          title: 'Last item to delete',
          body: 'Only item here',
          category: 'SECURITY',
          severity: Severity.INFO,
        },
      ],
      nextPageToken: '',
      prevPageToken: 'tok_p1',
    });
    await user.click(screen.getByRole('button', { name: 'Next' }));
    expect(await screen.findByText('Last item to delete')).toBeTruthy();

    await user.click(screen.getByRole('button', { name: 'Delete' }));
    await waitFor(() => {
      expect(mocks.listInboxItems).toHaveBeenLastCalledWith({
        readState: ReadStateFilter.UNREAD,
        pageSize: 25,
        pageToken: '',
      });
    });
  });

  it('shows QueryErrorState instead of stale rows when switching filter fails', async () => {
    const user = userEvent.setup();
    mocks.listInboxItems
      .mockResolvedValueOnce({
        items: [
          {
            id: 'ntfi_read',
            title: 'Already read alert',
            body: 'Old all-filter item',
            category: 'SECURITY',
            severity: Severity.INFO,
            readAt: create(TimestampSchema, { seconds: 1735689600n, nanos: 0 }),
          },
        ],
        nextPageToken: 'tok_2',
        prevPageToken: '',
      })
      .mockRejectedValueOnce(new Error('unread query failed'));

    renderPanel();
    expect(await screen.findByText('Already read alert')).toBeTruthy();

    await user.click(screen.getByRole('combobox', { name: 'Filter by read state' }));
    await user.click(await screen.findByRole('option', { name: 'Unread' }));

    expect(await screen.findByRole('alert')).toBeTruthy();
    expect(screen.queryByText('Already read alert')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Next' })).toBeNull();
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

    // Inbox rows do not display category badges.
    expect(await screen.findByText('Future event')).toBeTruthy();
    expect(screen.queryByText('Provider Quota Alerts')).toBeNull();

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

function mockBodyMetrics(metricsByBody: ReadonlyMap<string, { scrollHeight: number; clientHeight: number }>) {
  Object.defineProperty(HTMLElement.prototype, 'scrollHeight', {
    configurable: true,
    get(this: HTMLElement) {
      return metricsByBody.get(this.textContent ?? '')?.scrollHeight ?? 0;
    },
  });
  Object.defineProperty(HTMLElement.prototype, 'clientHeight', {
    configurable: true,
    get(this: HTMLElement) {
      return metricsByBody.get(this.textContent ?? '')?.clientHeight ?? 0;
    },
  });
}

describe('NotificationsPanel body clamping and expand toggle', () => {
  const originalScrollHeight = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'scrollHeight');
  const originalClientHeight = Object.getOwnPropertyDescriptor(HTMLElement.prototype, 'clientHeight');

  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
    vi.clearAllMocks();
  });

  afterEach(() => {
    if (originalScrollHeight) {
      Object.defineProperty(HTMLElement.prototype, 'scrollHeight', originalScrollHeight);
    } else {
      delete (HTMLElement.prototype as { scrollHeight?: number }).scrollHeight;
    }
    if (originalClientHeight) {
      Object.defineProperty(HTMLElement.prototype, 'clientHeight', originalClientHeight);
    } else {
      delete (HTMLElement.prototype as { clientHeight?: number }).clientHeight;
    }
    cleanup();
  });

  it('clamps non-overflowing bodies to two lines without rendering an expand toggle', async () => {
    const shortBody = 'Short one-line notification summary.';
    mockBodyMetrics(new Map([[shortBody, { scrollHeight: 36, clientHeight: 36 }]]));
    mocks.listInboxItems.mockResolvedValueOnce({
      items: [
        {
          id: 'ntf_short',
          title: 'Short alert',
          body: shortBody,
          category: 'SECURITY',
          severity: Severity.INFO,
        },
      ],
      nextPageToken: '',
      prevPageToken: '',
    });

    renderPanel();

    const bodyEl = await screen.findByText(shortBody);
    expect(bodyEl.className).toContain('line-clamp-2');
    expect(bodyEl.className).toContain('break-words');
    expect(screen.queryByRole('button', { name: 'Show more' })).toBeNull();
    expect(screen.queryByRole('button', { name: 'Show less' })).toBeNull();
  });

  it('expands and collapses only the toggled overflowing body without marking it read', async () => {
    const user = userEvent.setup();
    const firstLongBody =
      'First overflowing security alert with device details, IP address, UTC timestamp, and recovery guidance.';
    const secondLongBody =
      'Second overflowing notice that must stay collapsed when the first notification is expanded.';
    mockBodyMetrics(
      new Map([
        [firstLongBody, { scrollHeight: 96, clientHeight: 36 }],
        [secondLongBody, { scrollHeight: 96, clientHeight: 36 }],
      ]),
    );
    mocks.listInboxItems.mockResolvedValueOnce({
      items: [
        {
          id: 'ntf_long_1',
          title: 'Security alert one',
          body: firstLongBody,
          category: 'SECURITY',
          severity: Severity.WARNING,
        },
        {
          id: 'ntf_long_2',
          title: 'Security alert two',
          body: secondLongBody,
          category: 'SECURITY',
          severity: Severity.WARNING,
        },
      ],
      nextPageToken: '',
      prevPageToken: '',
    });

    renderPanel();

    const firstBodyEl = await screen.findByText(firstLongBody);
    const secondBodyEl = screen.getByText(secondLongBody);
    expect(firstBodyEl.className).toContain('line-clamp-2');
    expect(secondBodyEl.className).toContain('line-clamp-2');

    const expandButtons = screen.getAllByRole('button', { name: 'Show more' });
    expect(expandButtons).toHaveLength(2);
    expect(expandButtons[0]?.getAttribute('aria-expanded')).toBe('false');
    expect(expandButtons[0]?.getAttribute('aria-controls')).toBe(firstBodyEl.id);
    expect(expandButtons[0]?.parentElement?.closest('button')).toBeNull();

    await user.click(expandButtons[0]);

    expect(firstBodyEl.className).not.toContain('line-clamp-2');
    expect(secondBodyEl.className).toContain('line-clamp-2');
    const collapseButton = screen.getByRole('button', { name: 'Show less' });
    expect(collapseButton.getAttribute('aria-expanded')).toBe('true');
    expect(screen.getAllByRole('button', { name: 'Show more' })).toHaveLength(1);
    expect(mocks.markInboxItemRead).not.toHaveBeenCalled();

    await user.click(collapseButton);

    expect(firstBodyEl.className).toContain('line-clamp-2');
    expect(screen.getAllByRole('button', { name: 'Show more' })).toHaveLength(2);
    expect(mocks.markInboxItemRead).not.toHaveBeenCalled();
  });

  it('re-measures overflow on ResizeObserver updates and async document.fonts.ready completion', async () => {
    const bodyText = 'Two-line boundary notice that overflows to three lines once web fonts finish loading.';
    const metrics = new Map([[bodyText, { scrollHeight: 36, clientHeight: 36 }]]);
    mockBodyMetrics(metrics);

    let resizeCallback: ResizeObserverCallback | null = null;
    const originalResizeObserver = globalThis.ResizeObserver;
    class MockResizeObserver {
      constructor(cb: ResizeObserverCallback) {
        resizeCallback = cb;
      }
      observe() {}
      unobserve() {}
      disconnect() {}
    }
    Object.defineProperty(globalThis, 'ResizeObserver', {
      configurable: true,
      writable: true,
      value: MockResizeObserver,
    });

    let resolveFontsReady!: (value: unknown) => void;
    const fontsReadyPromise = new Promise((resolve) => {
      resolveFontsReady = resolve;
    });
    const fontListeners = new Set<() => void>();
    const originalFonts = Object.getOwnPropertyDescriptor(document, 'fonts');
    Object.defineProperty(document, 'fonts', {
      configurable: true,
      value: {
        status: 'loading',
        ready: fontsReadyPromise,
        addEventListener: (_type: string, listener: () => void) => {
          fontListeners.add(listener);
        },
        removeEventListener: (_type: string, listener: () => void) => {
          fontListeners.delete(listener);
        },
      },
    });

    try {
      mocks.listInboxItems.mockResolvedValueOnce({
        items: [
          {
            id: 'ntf_font',
            title: 'WebFont alert',
            body: bodyText,
            category: 'SECURITY',
            severity: Severity.WARNING,
          },
        ],
        nextPageToken: '',
        prevPageToken: '',
      });

      renderPanel();
      expect(await screen.findByText(bodyText)).toBeTruthy();
      expect(screen.queryByRole('button', { name: 'Show more' })).toBeNull();

      // Async font load wraps text onto a third line without changing clientHeight or element box width.
      metrics.set(bodyText, { scrollHeight: 54, clientHeight: 36 });
      await act(async () => {
        resolveFontsReady(document.fonts);
        await fontsReadyPromise;
      });
      expect(screen.getByRole('button', { name: 'Show more' })).toBeTruthy();

      // ResizeObserver shrinking back to 2 lines hides the toggle again.
      metrics.set(bodyText, { scrollHeight: 36, clientHeight: 36 });
      act(() => {
        resizeCallback?.([], {} as ResizeObserver);
      });
      expect(screen.queryByRole('button', { name: 'Show more' })).toBeNull();

      // Late-injected font loadingdone event also re-measures overflow.
      metrics.set(bodyText, { scrollHeight: 60, clientHeight: 36 });
      act(() => {
        for (const listener of fontListeners) {
          listener();
        }
      });
      const expandButton = screen.getByRole('button', { name: 'Show more' });
      expect(expandButton).toBeTruthy();
      expect(expandButton.className).toContain('max-md:py-1.5');
    } finally {
      Object.defineProperty(globalThis, 'ResizeObserver', {
        configurable: true,
        writable: true,
        value: originalResizeObserver,
      });
      if (originalFonts) {
        Object.defineProperty(document, 'fonts', originalFonts);
      } else {
        delete (document as { fonts?: FontFaceSet }).fonts;
      }
    }
  });
});
