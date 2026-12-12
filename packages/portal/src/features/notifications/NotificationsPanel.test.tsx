import { create } from '@bufbuild/protobuf';
import { TimestampSchema } from '@bufbuild/protobuf/wkt';
import { OptOutPolicy, Severity } from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, render, screen, waitFor } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { setActiveLocale } from '#shared/i18n';
import { NotificationsPanel } from './NotificationsPanel';

const mocks = vi.hoisted(() => ({
  listInboxItems: vi.fn<(req: unknown) => Promise<unknown>>(),
  getPreferences: vi.fn<() => Promise<unknown>>(),
  markInboxItemRead: vi.fn<(req: unknown) => Promise<unknown>>(),
  markAllInboxRead: vi.fn<() => Promise<unknown>>(),
  deleteInboxItem: vi.fn<(req: unknown) => Promise<unknown>>(),
  updatePreferences: vi.fn<(req: unknown) => Promise<unknown>>(),
  resetPreferences: vi.fn<() => Promise<unknown>>(),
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
}));

function renderPanel() {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return render(
    <QueryClientProvider client={qc}>
      <NotificationsPanel />
    </QueryClientProvider>,
  );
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
