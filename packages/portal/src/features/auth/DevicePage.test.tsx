import { create } from '@bufbuild/protobuf';
import { TimestampSchema } from '@bufbuild/protobuf/wkt';
import { TenancyMode } from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import {
  Outlet,
  RouterProvider,
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
} from '@tanstack/react-router';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { setActiveLocale } from '#shared/i18n';
import { DevicePage } from './DevicePage';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  listMyTeams: vi.fn<() => Promise<unknown>>(),
  inspectDeviceAuthorization: vi.fn<(req: unknown) => Promise<unknown>>(),
  approveDeviceAuthorization: vi.fn<(req: unknown) => Promise<unknown>>(),
  denyDeviceAuthorization: vi.fn<(req: unknown) => Promise<unknown>>(),
}));

vi.mock('#shared/api/clients', () => ({
  siteClient: {
    getSiteMeta: mocks.getSiteMeta,
  },
  teamClient: {
    listMyTeams: mocks.listMyTeams,
  },
  authClient: {
    inspectDeviceAuthorization: mocks.inspectDeviceAuthorization,
    approveDeviceAuthorization: mocks.approveDeviceAuthorization,
    denyDeviceAuthorization: mocks.denyDeviceAuthorization,
  },
}));

function renderDevicePage(initialEntry = '/device') {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });

  const rootRoute = createRootRoute({
    component: () => <Outlet />,
  });
  const deviceRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/device',
    component: DevicePage,
  });
  const router = createRouter({
    routeTree: rootRoute.addChildren([deviceRoute]),
    history: createMemoryHistory({
      initialEntries: [initialEntry],
    }),
  });

  return render(
    <QueryClientProvider client={qc}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
}

describe('DevicePage', () => {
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
    mocks.listMyTeams.mockResolvedValue({ items: [] });
  });

  afterEach(() => {
    cleanup();
  });

  it('inspects a query-provided user_code and approves the CLI device request', async () => {
    mocks.inspectDeviceAuthorization.mockResolvedValue({
      clientName: 'memoh-cli',
      requestedScopes: ['team:read', 'agent:run'],
      scopedTeamId: '',
      expiresAt: create(TimestampSchema, { seconds: 1_900_000_000n, nanos: 0 }),
    });
    mocks.approveDeviceAuthorization.mockResolvedValue({});

    renderDevicePage('/device?user_code=ABCD-1234');

    expect(await screen.findByText('memoh-cli')).toBeTruthy();
    expect(screen.getByText('team:read')).toBeTruthy();
    expect(screen.getByText('agent:run')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Approve access' }));

    await waitFor(() => {
      expect(mocks.approveDeviceAuthorization).toHaveBeenCalledWith({
        userCode: 'ABCD-1234',
        scopedTeamId: '',
      });
    });
    expect(await screen.findByText('Device authorized. You can return to your terminal.')).toBeTruthy();
  });

  it('accepts manual user code lookup and supports denying the request', async () => {
    mocks.inspectDeviceAuthorization.mockResolvedValue({
      clientName: 'memoh-cli',
      requestedScopes: ['team:read'],
      scopedTeamId: '',
      expiresAt: create(TimestampSchema, { seconds: 1_900_000_000n, nanos: 0 }),
    });
    mocks.denyDeviceAuthorization.mockResolvedValue({});

    renderDevicePage('/device');

    fireEvent.change(await screen.findByLabelText('User code'), { target: { value: 'wxyz-5678' } });
    fireEvent.click(screen.getByRole('button', { name: 'Review request' }));

    await waitFor(() => {
      expect(mocks.inspectDeviceAuthorization).toHaveBeenCalledWith({ userCode: 'WXYZ-5678' });
    });
    expect(await screen.findByText('memoh-cli')).toBeTruthy();

    fireEvent.click(screen.getByRole('button', { name: 'Deny' }));

    await waitFor(() => {
      expect(mocks.denyDeviceAuthorization).toHaveBeenCalledWith({ userCode: 'WXYZ-5678' });
    });
    expect(await screen.findByText('Device authorization denied.')).toBeTruthy();
  });
});
