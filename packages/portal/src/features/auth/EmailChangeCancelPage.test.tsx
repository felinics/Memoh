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
import { EmailChangeCancelPage } from './EmailChangeCancelPage';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
  cancelEmailChange: vi.fn<(req: unknown) => Promise<unknown>>(),
}));

vi.mock('#shared/api/clients', () => ({
  siteClient: {
    getSiteMeta: mocks.getSiteMeta,
  },
  accountClient: {
    cancelEmailChange: mocks.cancelEmailChange,
  },
}));

function renderCancelPage(initialEntry = '/settings/email-change') {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });

  const rootRoute = createRootRoute({
    component: () => <Outlet />,
  });
  const cancelRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/settings/email-change',
    component: EmailChangeCancelPage,
  });
  const loginRoute = createRoute({
    getParentRoute: () => rootRoute,
    path: '/login',
    component: () => <div data-testid="login-route">Login</div>,
  });

  const router = createRouter({
    routeTree: rootRoute.addChildren([cancelRoute, loginRoute]),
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

describe('EmailChangeCancelPage', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
    window.history.replaceState(null, '', '/settings/email-change');
    vi.clearAllMocks();
    mocks.getSiteMeta.mockResolvedValue({ edition: 'oss' });
  });

  afterEach(() => {
    window.history.replaceState(null, '', '/');
    cleanup();
  });

  it('has zero side effects on mount and cancels only after explicit user click', async () => {
    window.history.replaceState(null, '', '/settings/email-change#mc_ecc_secret_token_123');
    mocks.cancelEmailChange.mockResolvedValue({});

    renderCancelPage('/settings/email-change');

    const confirmBtn = await screen.findByRole('button', { name: 'Confirm cancellation' });
    expect(mocks.getSiteMeta).toHaveBeenCalledTimes(1);
    expect(mocks.cancelEmailChange).not.toHaveBeenCalled();

    fireEvent.click(confirmBtn);

    await waitFor(() => {
      expect(mocks.cancelEmailChange).toHaveBeenCalledWith({
        cancelToken: 'mc_ecc_secret_token_123',
      });
    });
    expect(
      await screen.findByText('Email change canceled and all active sessions revoked. Please sign in again.'),
    ).toBeTruthy();
    expect(window.location.hash).toBe('');
  });

  it('shows invalid token banner when fragment token is missing', async () => {
    window.history.replaceState(null, '', '/settings/email-change');

    renderCancelPage('/settings/email-change');

    expect(await screen.findByText('This cancellation link is missing a valid token or has expired.')).toBeTruthy();
    expect(mocks.cancelEmailChange).not.toHaveBeenCalled();
  });
});
