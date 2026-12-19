import { TenancyMode } from '@memoh/api-sdk';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { cleanup, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { setActiveLocale } from '#shared/i18n';
import { AboutSection } from './AboutSection';

const mocks = vi.hoisted(() => ({
  getSiteMeta: vi.fn<() => Promise<unknown>>(),
}));

vi.mock('#shared/api/clients', () => ({
  siteClient: {
    getSiteMeta: mocks.getSiteMeta,
  },
}));

function renderAboutSection() {
  const qc = new QueryClient({
    defaultOptions: { queries: { retry: false } },
  });
  return render(
    <QueryClientProvider client={qc}>
      <AboutSection />
    </QueryClientProvider>,
  );
}

describe('AboutSection', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
    vi.clearAllMocks();
  });

  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  it('renders the centered Memoh brand card with release badge and external links without ops debug fields', async () => {
    const user = userEvent.setup();
    const openSpy = vi.spyOn(window, 'open').mockImplementation(() => null);

    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'self-hosted',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      errorTracking: {
        release: 'v2.4.0',
      },
      capabilities: {
        tenancyMode: TenancyMode.SINGLE,
        authMethods: ['password', 'oauth_oidc'],
        features: ['iam.email_change'],
      },
    });

    renderAboutSection();

    expect(await screen.findByText('v2.4.0')).toBeTruthy();
    expect(screen.getByText('Memoh')).toBeTruthy();
    expect(screen.getByText('Open-source multi-agent platform')).toBeTruthy();
    expect(screen.getByText('Multiple AI agents, each with its own computer and long-term memory.')).toBeTruthy();
    expect(screen.getByText('AGPLv3, © 2026 MemohAI')).toBeTruthy();
    expect(screen.getByText('Open Source')).toBeTruthy();

    await user.click(screen.getByRole('button', { name: 'GitHub' }));
    expect(openSpy).toHaveBeenCalledWith('https://github.com/felinics/memoh', '_blank', 'noopener,noreferrer');
    await user.click(screen.getByRole('button', { name: 'Documentation' }));
    expect(openSpy).toHaveBeenCalledWith('https://docs.memoh.ai', '_blank', 'noopener,noreferrer');
    await user.click(screen.getByRole('button', { name: 'Feedback' }));
    expect(openSpy).toHaveBeenCalledWith('https://github.com/felinics/memoh/issues', '_blank', 'noopener,noreferrer');

    // Ops debug metadata and hardcoded version strings stay hidden from the brand card.
    expect(screen.queryByText('self-hosted')).toBeNull();
    expect(screen.queryByText('2.0')).toBeNull();
    expect(screen.queryByText('Cell ID')).toBeNull();
  });

  it('falls back to the localized edition label when no release version or a non-semver telemetry tag is provided', async () => {
    mocks.getSiteMeta.mockResolvedValue({
      edition: 'oss',
      cellId: 'self-hosted',
      defaultLocale: 'en-US',
      supportedLocales: ['en-US'],
      errorTracking: {
        release: 'local-verify-1',
      },
      capabilities: {
        tenancyMode: TenancyMode.SINGLE,
        authMethods: ['password'],
        features: [],
      },
    });

    renderAboutSection();

    expect(await screen.findByText('Open Source')).toBeTruthy();
    expect(screen.queryByText('local-verify-1')).toBeNull();
    expect(screen.queryByText('2.0')).toBeNull();
  });
});
