import { UiLabelsProvider } from '@memoh/ui';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, render, screen } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { setActiveLocale } from '#shared/i18n';
import { SessionsCard } from './SessionsCard';

const mocks = vi.hoisted(() => ({
  listSessions: vi.fn<() => Promise<unknown>>(),
  revokeSession: vi.fn<() => Promise<unknown>>(),
  revokeOtherSessions: vi.fn<() => Promise<unknown>>(),
}));

vi.mock('#shared/api/clients', () => ({
  accountClient: {
    listSessions: mocks.listSessions,
    revokeSession: mocks.revokeSession,
    revokeOtherSessions: mocks.revokeOtherSessions,
  },
}));

function renderSessionsCard() {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return render(
    <QueryClientProvider client={qc}>
      <UiLabelsProvider labels={{ close: 'Close', copy: 'Copy', copied: 'Copied' }}>
        <SessionsCard />
      </UiLabelsProvider>
    </QueryClientProvider>,
  );
}

describe('SessionsCard device visualization', () => {
  beforeEach(() => {
    setActiveLocale('en-US');
    vi.clearAllMocks();
  });

  afterEach(() => {
    cleanup();
  });

  it('parses session User-Agents via parseDeviceAgent and renders distinct mobile, tablet, desktop, and unknown device icons', async () => {
    mocks.listSessions.mockResolvedValueOnce({
      items: [
        {
          id: 'ses_mobile',
          userAgentSummary: 'Mozilla/5.0 (iPhone; CPU iPhone OS 18_2 like Mac OS X) Safari/604.1',
          ipMasked: '198.51.100.1',
          isCurrent: true,
        },
        {
          id: 'ses_tablet',
          userAgentSummary: 'Mozilla/5.0 (iPad; CPU OS 18_2 like Mac OS X) Safari/604.1',
          ipMasked: '198.51.100.2',
          isCurrent: false,
        },
        {
          id: 'ses_desktop',
          userAgentSummary: 'Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) Edg/134.0',
          ipMasked: '198.51.100.3',
          isCurrent: false,
        },
        {
          id: 'ses_unknown',
          userAgentSummary: 'CustomCLI/1.2',
          ipMasked: '198.51.100.4',
          isCurrent: false,
        },
      ],
      nextPageToken: '',
      prevPageToken: '',
    });

    const { container } = renderSessionsCard();

    expect(await screen.findByText('Edge, macOS')).toBeTruthy();
    expect(screen.getAllByText('Safari, iOS')).toHaveLength(2);
    expect(screen.getByText('CustomCLI/1.2')).toBeTruthy();

    expect(container.querySelector('[data-device-kind="mobile"]')).toBeTruthy();
    expect(container.querySelector('[data-device-kind="tablet"]')).toBeTruthy();
    expect(container.querySelector('[data-device-kind="desktop"]')).toBeTruthy();
    expect(container.querySelector('[data-device-kind="unknown"]')).toBeTruthy();
  });
});
