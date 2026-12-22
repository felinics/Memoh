import { Code } from '@connectrpc/connect';
import {
  COMMON_ERROR_CODES,
  ConnectError,
  MemohApiError,
  createReactRootErrorHandlers,
  type CaptureErrorContext,
  type ErrorTracker,
} from '@memoh/api-sdk';
import { UiLabelsProvider } from '@memoh/ui';
import { onlineManager } from '@tanstack/react-query';
import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { Settings } from 'lucide-react';
import { createRef } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { OfflineBanner } from '#app/OfflineBanner';
import { PortalEmbeddedRouteError, PortalRouteError } from '#app/PortalRouteError';
import { SettingsOverlay, type SettingsNavGroup } from '#app/SettingsOverlay';
import { PortalErrorProvider } from '#shared/api/errorContext';
import { getMessages, setActiveLocale } from '#shared/i18n';
import { InlineRefreshErrorBanner } from './InlineRefreshErrorBanner';
import { QueryErrorState } from './QueryErrorState';
import { SectionErrorBoundary } from './SectionErrorBoundary';

function makeApiError(overrides: Partial<ConstructorParameters<typeof MemohApiError>[0]> = {}): MemohApiError {
  return new MemohApiError({
    code: 'internal_error',
    kind: 'internal',
    status: 500,
    message: 'RAW_BACKEND_SECRET_TEXT',
    retryable: false,
    retryAfterMs: null,
    requestId: null,
    traceId: null,
    fieldViolations: [],
    metadata: {},
    cause: undefined,
    ...overrides,
  });
}

function ThrowOnRender({
  shouldThrow,
  message = 'RAW_RENDER_EXPLOSION',
}: {
  readonly shouldThrow: boolean;
  readonly message?: string;
}) {
  if (shouldThrow) {
    throw new Error(message);
  }
  return <div data-testid="healthy-content">Healthy section content</div>;
}

describe('Portal error boundaries, route errors, query error states, and offline banner', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
    onlineManager.setOnline(true);
  });

  afterEach(() => {
    onlineManager.setOnline(true);
    setActiveLocale('en-US');
    cleanup();
  });

  it('SectionErrorBoundary exposes ErrorBoundaryMetadataCarrier for React 19 onCaughtError and resets via retry or resetKey', () => {
    const consoleSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
    try {
      const boundaryRef = createRef<SectionErrorBoundary>();
      let boom = true;

      function DynamicThrower() {
        return <ThrowOnRender shouldThrow={boom} message="SECRET_STACK_TRACE_DETAIL" />;
      }

      const { rerender } = render(
        <SectionErrorBoundary ref={boundaryRef} featureName="tenant-members" resetKey="tenant_1">
          <DynamicThrower />
        </SectionErrorBoundary>,
      );

      expect(screen.getByRole('alert')).toBeTruthy();
      expect(screen.getByText("This section couldn't load")).toBeTruthy();
      expect(screen.queryByText(/SECRET_STACK_TRACE_DETAIL/)).toBeNull();

      // Verify single-capture metadata integration with createReactRootErrorHandlers.
      expect(boundaryRef.current?.getErrorTrackingMetadata()).toEqual({
        boundary: 'section',
        feature: 'tenant-members',
      });

      const captureException = vi.fn<(err: unknown, ctx?: CaptureErrorContext) => string | undefined>();
      const fakeTracker: ErrorTracker = {
        enabled: true,
        setPrincipal: vi.fn<(principal: unknown) => void>(),
        addBreadcrumb: vi.fn<(breadcrumb: unknown) => void>(),
        captureException,
        installGlobalHandlers: () => () => {},
        flush: () => Promise.resolve(true),
        close: () => Promise.resolve(true),
      };
      const handlers = createReactRootErrorHandlers(fakeTracker);
      handlers.onCaughtError(new Error('render failed'), {
        componentStack: '\n    at DynamicThrower',
        errorBoundary: boundaryRef.current,
      });

      expect(captureException).toHaveBeenCalledTimes(1);
      expect(captureException).toHaveBeenCalledWith(
        expect.any(Error),
        expect.objectContaining({
          tags: { boundary: 'section', feature: 'tenant-members' },
        }),
      );

      // Recovery via Retry button.
      boom = false;
      fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
      expect(screen.getByTestId('healthy-content')).toBeTruthy();

      // Recovery via resetKey change (for example switching tenants).
      boom = true;
      rerender(
        <SectionErrorBoundary ref={boundaryRef} featureName="tenant-members" resetKey="tenant_1">
          <ThrowOnRender shouldThrow />
        </SectionErrorBoundary>,
      );
      expect(screen.getByText("This section couldn't load")).toBeTruthy();

      rerender(
        <SectionErrorBoundary ref={boundaryRef} featureName="tenant-members" resetKey="tenant_2">
          <ThrowOnRender shouldThrow={false} />
        </SectionErrorBoundary>,
      );
      expect(screen.getByTestId('healthy-content')).toBeTruthy();
    } finally {
      consoleSpy.mockRestore();
    }
  });

  it('SettingsOverlay isolates a crashing section inside SectionErrorBoundary and recovers on section or tenant change', () => {
    const consoleSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
    try {
      const groups: readonly SettingsNavGroup[] = [
        {
          id: 'test',
          label: 'Test',
          items: [
            {
              kind: 'section',
              id: 'broken',
              label: 'Broken Section',
              icon: Settings,
              render: () => <ThrowOnRender shouldThrow message="NEVER_LEAK_OVERLAY_CRASH" />,
            },
            {
              kind: 'section',
              id: 'healthy',
              label: 'Healthy Section',
              icon: Settings,
              render: () => <div data-testid="overlay-healthy">Healthy panel</div>,
            },
          ],
        },
      ];

      const onClose = vi.fn<() => void>();
      const onSelectSection = vi.fn<(next: string) => void>();
      const { rerender } = render(
        <UiLabelsProvider labels={{ close: 'Close' }}>
          <SettingsOverlay
            open
            section="broken"
            groups={groups}
            sectionResetKey="tenant_1"
            onClose={onClose}
            onSelectSection={onSelectSection}
          />
        </UiLabelsProvider>,
      );

      expect(screen.getByText("This section couldn't load")).toBeTruthy();
      expect(screen.queryByText(/NEVER_LEAK_OVERLAY_CRASH/)).toBeNull();

      // Sidebar navigation remains functional and switching to a healthy section renders normally.
      fireEvent.click(screen.getByRole('button', { name: 'Healthy Section' }));
      expect(onSelectSection).toHaveBeenCalledWith('healthy');

      rerender(
        <UiLabelsProvider labels={{ close: 'Close' }}>
          <SettingsOverlay
            open
            section="healthy"
            groups={groups}
            sectionResetKey="tenant_1"
            onClose={onClose}
            onSelectSection={onSelectSection}
          />
        </UiLabelsProvider>,
      );
      expect(screen.getByTestId('overlay-healthy')).toBeTruthy();
    } finally {
      consoleSpy.mockRestore();
    }
  });

  it('PortalRouteError detects stale chunk errors, never leaks JS error.message, and shows Reference ID only for MemohApiError', () => {
    const onReload = vi.fn<() => void>();
    const onGoHome = vi.fn<() => void>();
    const reset = vi.fn<() => void>();

    // Chunk load error shows localized reload guidance.
    const { rerender } = render(
      <PortalRouteError
        error={new Error('Failed to fetch dynamically imported module: /assets/chunk-abc.js')}
        reset={reset}
        onGoHome={onGoHome}
        onReload={onReload}
      />,
    );
    expect(screen.getByText('App updated')).toBeTruthy();
    expect(screen.queryByText(/chunk-abc\.js/)).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Reload page' }));
    expect(onReload).toHaveBeenCalledTimes(1);

    // Arbitrary JS error never exposes error.message and never renders Reference ID.
    rerender(
      <PortalEmbeddedRouteError
        error={new Error("TypeError: Cannot read properties of undefined (reading 'secretToken')")}
        reset={reset}
        onGoHome={onGoHome}
        onReload={onReload}
      />,
    );
    expect(screen.getByText('Something went wrong')).toBeTruthy();
    expect(screen.queryByText(/secretToken/)).toBeNull();
    expect(screen.queryByText(/Reference ID/)).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(reset).toHaveBeenCalledTimes(1);
    fireEvent.click(screen.getByRole('button', { name: 'Go to home' }));
    expect(onGoHome).toHaveBeenCalledTimes(1);

    // MemohApiError with requestId shows localized copy and copyable Reference ID.
    rerender(
      <PortalRouteError
        error={makeApiError({
          code: 'iam.store_failed',
          kind: 'internal',
          status: 500,
          requestId: 'req_route_500',
        })}
        reset={reset}
        onGoHome={onGoHome}
        onReload={onReload}
      />,
    );
    expect(screen.getByText('req_route_500')).toBeTruthy();
    expect(screen.queryByText(/RAW_BACKEND_SECRET_TEXT/)).toBeNull();

    // ConnectError wrapping a MemohApiError unwraps cleanly for localized copy and Reference ID.
    const wrappedErr = new ConnectError(
      'RAW_CONNECT_WRAPPER_NEVER_LEAK',
      Code.Unknown,
      undefined,
      undefined,
      makeApiError({
        code: 'iam.tenant_not_found',
        kind: 'not_found',
        status: 404,
        requestId: 'req_wrapped_404',
      }),
    );
    rerender(<PortalRouteError error={wrappedErr} reset={reset} onGoHome={onGoHome} onReload={onReload} />);
    expect(screen.getByText('Team not found.')).toBeTruthy();
    expect(screen.getByText('req_wrapped_404')).toBeTruthy();
    expect(screen.queryByText(/RAW_CONNECT_WRAPPER_NEVER_LEAK/)).toBeNull();
  });

  it('QueryErrorState supports host resolveErrorCode, invalid_page_token Back to First Page CTA, and 5xx Reference ID threshold', () => {
    const onRetry = vi.fn<() => void>();
    const onResetPage = vi.fn<() => void>();

    const invalidPageErr = makeApiError({
      code: COMMON_ERROR_CODES.invalidPageToken,
      kind: 'invalid_input',
      status: 400,
      requestId: 'req_400_hidden',
    });

    const { rerender } = render(
      <PortalErrorProvider
        resolveErrorCode={(code) => (code === 'custom.paused' ? 'Tenant temporarily paused.' : undefined)}
      >
        <QueryErrorState error={invalidPageErr} onRetry={onRetry} onResetPage={onResetPage} />
      </PortalErrorProvider>,
    );

    expect(screen.getByRole('alert')).toBeTruthy();
    expect(screen.queryByText('req_400_hidden')).toBeNull();
    fireEvent.click(screen.getByRole('button', { name: 'Back to first page' }));
    expect(onResetPage).toHaveBeenCalledTimes(1);
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(onRetry).toHaveBeenCalledTimes(1);

    // 5xx error displays copyable Reference ID and hides Back to First Page CTA.
    rerender(
      <PortalErrorProvider
        resolveErrorCode={(code) => (code === 'custom.paused' ? 'Tenant temporarily paused.' : undefined)}
      >
        <QueryErrorState
          error={makeApiError({ code: 'custom.paused', kind: 'dependency', status: 503, requestId: 'req_503_show' })}
          onRetry={onRetry}
          onResetPage={onResetPage}
        />
      </PortalErrorProvider>,
    );
    expect(screen.getByText('Tenant temporarily paused.')).toBeTruthy();
    const alert = screen.getByRole('alert');
    expect(alert.className).toContain('border-card-border');
    expect(alert.className).toContain('bg-surface');
    expect(alert.className).not.toContain('bg-danger/5');
    const copyControl = alert.querySelector('[data-slot="inline-copy-text"]');
    expect(copyControl?.textContent).toContain('req_503_show');
    expect(copyControl?.closest('[data-sentry-unmask]')).toBeNull();
    expect(screen.queryByRole('button', { name: 'Back to first page' })).toBeNull();

    // alwaysShowReferenceId preserves 4xx Reference ID display via InlineCopyText.
    rerender(
      <PortalErrorProvider>
        <QueryErrorState error={invalidPageErr} alwaysShowReferenceId onRetry={onRetry} />
      </PortalErrorProvider>,
    );
    const forcedCopy = screen.getByRole('alert').querySelector('[data-slot="inline-copy-text"]');
    expect(forcedCopy?.textContent).toContain('req_400_hidden');
  });

  it('InlineRefreshErrorBanner renders localized refresh warning with retry action', () => {
    const onRetry = vi.fn<() => void>();
    render(
      <InlineRefreshErrorBanner
        error={makeApiError({ code: 'client.network_error', kind: 'network', status: 0 })}
        onRetry={onRetry}
      />,
    );

    expect(screen.getByRole('alert').textContent).toContain("Couldn't refresh latest data:");
    fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
    expect(onRetry).toHaveBeenCalledTimes(1);
  });

  it('OfflineBanner reflects TanStack Query onlineManager transitions across locales', () => {
    render(<OfflineBanner />);
    expect(screen.queryByRole('status')).toBeNull();

    act(() => {
      onlineManager.setOnline(false);
    });
    expect(screen.getByRole('status').textContent).toContain('You are offline.');

    act(() => {
      setActiveLocale('zh-CN');
    });
    expect(screen.getByRole('status').textContent).toContain(getMessages('zh-CN').error_offlineBanner());

    act(() => {
      setActiveLocale('ja-JP');
    });
    expect(screen.getByRole('status').textContent).toContain(getMessages('ja-JP').error_offlineBanner());

    act(() => {
      onlineManager.setOnline(true);
    });
    expect(screen.queryByRole('status')).toBeNull();
  });
});
