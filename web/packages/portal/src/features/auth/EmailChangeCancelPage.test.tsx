import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { I18nProvider } from '#shared/i18n';
import { EmailChangeCancelPage } from './EmailChangeCancelPage';

const mocks = vi.hoisted(() => ({
  cancelEmailChange: vi.fn<(req: unknown) => Promise<unknown>>(),
}));

vi.mock('#shared/api/clients', () => ({
  accountClient: {
    cancelEmailChange: mocks.cancelEmailChange,
  },
}));

function renderCancelPage(initialEntry = '/settings/email-change') {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });

  return render(
    <QueryClientProvider client={qc}>
      <I18nProvider>
        <MemoryRouter initialEntries={[initialEntry]}>
          <Routes>
            <Route path="/settings/email-change" element={<EmailChangeCancelPage />} />
            <Route path="/login" element={<div data-testid="login-route">Login</div>} />
          </Routes>
        </MemoryRouter>
      </I18nProvider>
    </QueryClientProvider>,
  );
}

describe('EmailChangeCancelPage', () => {
  beforeEach(() => {
    window.localStorage.clear();
    window.localStorage.setItem('memoh:locale', 'en-US');
    window.history.replaceState(null, '', '/settings/email-change');
    vi.clearAllMocks();
  });

  afterEach(() => {
    window.history.replaceState(null, '', '/');
    cleanup();
  });

  it('has zero side effects on mount and cancels only after explicit user click', async () => {
    window.history.replaceState(null, '', '/settings/email-change#mc_ecc_secret_token_123');
    mocks.cancelEmailChange.mockResolvedValue({});

    renderCancelPage('/settings/email-change');

    const confirmBtn = screen.getByRole('button', { name: 'Confirm cancellation' });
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

  it('shows invalid token banner when fragment token is missing', () => {
    window.history.replaceState(null, '', '/settings/email-change');

    renderCancelPage('/settings/email-change');

    expect(screen.getByText('This cancellation link is missing a valid token or has expired.')).toBeTruthy();
    expect(mocks.cancelEmailChange).not.toHaveBeenCalled();
  });
});
