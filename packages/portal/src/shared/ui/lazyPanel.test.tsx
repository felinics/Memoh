import { act, cleanup, fireEvent, render, screen, waitFor } from '@testing-library/react';
import { Component, StrictMode, Suspense, type ReactNode } from 'react';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { SectionErrorBoundary } from './SectionErrorBoundary';
import { lazyPanel, resetFailedLazyPanels } from './lazyPanel';

interface TestBoundaryProps {
  readonly children: ReactNode;
  readonly onRetryReady?: (reset: () => void) => void;
}

interface TestBoundaryState {
  readonly hasError: boolean;
}

class TestErrorBoundary extends Component<TestBoundaryProps, TestBoundaryState> {
  override state: TestBoundaryState = { hasError: false };

  static getDerivedStateFromError(): TestBoundaryState {
    return { hasError: true };
  }

  override componentDidCatch(error: Error): void {
    resetFailedLazyPanels(error);
    this.props.onRetryReady?.(() => {
      this.setState({ hasError: false });
    });
  }

  override render(): ReactNode {
    if (this.state.hasError) {
      return <div data-testid="error-fallback">Chunk failed</div>;
    }
    return this.props.children;
  }
}

function SlowRenderHost({ children }: { readonly children: ReactNode }): ReactNode {
  // Exceed React's 5ms concurrent render time-slice to force shouldYield() pauses.
  const start = performance.now();
  while (performance.now() - start < 15) {
    // busy wait
  }
  return children;
}

describe('lazyPanel', () => {
  afterEach(() => {
    resetFailedLazyPanels();
    cleanup();
    vi.restoreAllMocks();
  });

  it('deduplicates concurrent preload calls and renders synchronously once preloaded', async () => {
    let resolveLoad!: (mod: { default: (props: { label: string }) => ReactNode }) => void;
    const loader = vi.fn<() => Promise<{ default: (props: { label: string }) => ReactNode }>>(
      () =>
        new Promise<{ default: (props: { label: string }) => ReactNode }>((resolve) => {
          resolveLoad = resolve;
        }),
    );

    const Panel = lazyPanel(loader, { retryDelayMs: 0 });
    const p1 = Panel.preload();
    const p2 = Panel.preload();
    expect(loader).toHaveBeenCalledTimes(1);

    resolveLoad({ default: ({ label }) => <div data-testid="panel">{label}</div> });
    await Promise.all([p1, p2]);

    render(
      <Suspense fallback={<div data-testid="fallback">Loading</div>}>
        <Panel label="Instant" />
      </Suspense>,
    );

    // Preloaded panel renders immediately without hitting the Suspense fallback.
    expect(screen.queryByTestId('fallback')).toBeNull();
    expect(screen.getByTestId('panel').textContent).toBe('Instant');
    expect(loader).toHaveBeenCalledTimes(1);
  });

  it('automatically retries once in-place after a transient import failure', async () => {
    const loader = vi
      .fn<() => Promise<{ default: () => ReactNode }>>()
      .mockRejectedValueOnce(new Error('transient chunk 502'))
      .mockResolvedValueOnce({ default: () => <div data-testid="recovered">Recovered</div> });

    const Panel = lazyPanel(loader, { retryDelayMs: 0 });

    render(
      <TestErrorBoundary>
        <Suspense fallback={<div data-testid="fallback">Loading</div>}>
          <Panel />
        </Suspense>
      </TestErrorBoundary>,
    );

    expect(await screen.findByTestId('recovered')).toBeTruthy();
    expect(screen.queryByTestId('error-fallback')).toBeNull();
    expect(loader).toHaveBeenCalledTimes(2);
  });

  it('resets rejected promise cache and React.lazy state so ErrorBoundary retry recovers in-place', async () => {
    const consoleErrorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
    const loader = vi
      .fn<() => Promise<{ default: () => ReactNode }>>()
      .mockRejectedValueOnce(new Error('offline 1'))
      .mockRejectedValueOnce(new Error('offline 2'))
      .mockResolvedValueOnce({ default: () => <div data-testid="retried-ok">Loaded after retry</div> });

    const Panel = lazyPanel(loader, { retryDelayMs: 0 });
    const resetRef: { current: (() => void) | null } = { current: null };

    render(
      <TestErrorBoundary
        onRetryReady={(reset) => {
          resetRef.current = reset;
        }}
      >
        <Suspense fallback={<div data-testid="fallback">Loading</div>}>
          <Panel />
        </Suspense>
      </TestErrorBoundary>,
    );

    expect(await screen.findByTestId('error-fallback')).toBeTruthy();
    expect(loader).toHaveBeenCalledTimes(2);
    expect(resetRef.current).not.toBeNull();

    act(() => {
      resetRef.current?.();
    });

    expect(await screen.findByTestId('retried-ok')).toBeTruthy();
    expect(loader).toHaveBeenCalledTimes(3);
    expect(consoleErrorSpy).toHaveBeenCalled();
  });

  it('swallows speculative preload failures and clears cache so subsequent preload succeeds', async () => {
    const loader = vi
      .fn<() => Promise<{ default: () => ReactNode }>>()
      .mockRejectedValueOnce(new Error('offline 1'))
      .mockRejectedValueOnce(new Error('offline 2'))
      .mockResolvedValueOnce({ default: () => <div data-testid="after-preload-retry">Ready</div> });

    const Panel = lazyPanel(loader, { retryDelayMs: 0 });
    await expect(Panel.preload()).resolves.toBeUndefined();
    expect(loader).toHaveBeenCalledTimes(2);

    await expect(Panel.preload()).resolves.toBeUndefined();
    expect(loader).toHaveBeenCalledTimes(3);

    render(
      <Suspense fallback={<div data-testid="fallback">Loading</div>}>
        <Panel />
      </Suspense>,
    );

    await waitFor(() => {
      expect(screen.getByTestId('after-preload-retry')).toBeTruthy();
    });
  });

  it('delivers terminal failure to ErrorBoundary and recovers in-place under StrictMode', async () => {
    const consoleErrorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
    const loader = vi
      .fn<() => Promise<{ default: () => ReactNode }>>()
      .mockRejectedValueOnce(new Error('strict offline 1'))
      .mockRejectedValueOnce(new Error('strict offline 2'))
      .mockResolvedValueOnce({ default: () => <div data-testid="strict-ok">Recovered under StrictMode</div> });

    const Panel = lazyPanel(loader, { retryDelayMs: 0 });
    const resetRef: { current: (() => void) | null } = { current: null };

    render(
      <StrictMode>
        <TestErrorBoundary
          onRetryReady={(reset) => {
            resetRef.current = reset;
          }}
        >
          <Suspense fallback={<div data-testid="fallback">Loading</div>}>
            <Panel />
          </Suspense>
        </TestErrorBoundary>
      </StrictMode>,
    );

    expect(await screen.findByTestId('error-fallback')).toBeTruthy();
    expect(loader).toHaveBeenCalledTimes(2);

    act(() => {
      resetRef.current?.();
    });

    expect(await screen.findByTestId('strict-ok')).toBeTruthy();
    expect(loader).toHaveBeenCalledTimes(3);
    expect(consoleErrorSpy).toHaveBeenCalled();
  });

  it('keeps concurrent preload failure attached to mounted Suspense consumer until ErrorBoundary catches it', async () => {
    const consoleErrorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
    let rejectAttempt!: (err: Error) => void;
    const loader = vi
      .fn<() => Promise<{ default: () => ReactNode }>>()
      .mockImplementationOnce(
        () =>
          new Promise((_, reject) => {
            rejectAttempt = reject;
          }),
      )
      .mockRejectedValueOnce(new Error('retry offline'))
      .mockResolvedValueOnce({ default: () => <div data-testid="shared-ok">Shared recovery</div> });

    const Panel = lazyPanel(loader, { retryDelayMs: 0 });
    const preloadPromise = Panel.preload();
    const resetRef: { current: (() => void) | null } = { current: null };

    render(
      <TestErrorBoundary
        onRetryReady={(reset) => {
          resetRef.current = reset;
        }}
      >
        <Suspense fallback={<div data-testid="fallback">Loading</div>}>
          <Panel />
        </Suspense>
      </TestErrorBoundary>,
    );

    expect(loader).toHaveBeenCalledTimes(1);
    rejectAttempt(new Error('initial offline'));
    await expect(preloadPromise).resolves.toBeUndefined();

    expect(await screen.findByTestId('error-fallback')).toBeTruthy();
    expect(loader).toHaveBeenCalledTimes(2);

    act(() => {
      resetRef.current?.();
    });

    expect(await screen.findByTestId('shared-ok')).toBeTruthy();
    expect(loader).toHaveBeenCalledTimes(3);
    expect(consoleErrorSpy).toHaveBeenCalled();
  });

  it('stays in failed state across React 19 concurrent shouldYield pauses and recovers via SectionErrorBoundary Retry', async () => {
    const consoleErrorSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
    const loader = vi
      .fn<() => Promise<{ default: () => ReactNode }>>()
      .mockRejectedValueOnce(new Error('slow ci offline 1'))
      .mockRejectedValueOnce(new Error('slow ci offline 2'))
      .mockResolvedValueOnce({ default: () => <div data-testid="section-retry-ok">Section recovered</div> });

    const Panel = lazyPanel(loader, { retryDelayMs: 0 });

    render(
      <SectionErrorBoundary featureName="billing">
        <Suspense fallback={<div data-testid="fallback">Loading</div>}>
          <SlowRenderHost>
            <Panel />
          </SlowRenderHost>
        </Suspense>
      </SectionErrorBoundary>,
    );

    const alert = await screen.findByRole('alert');
    expect(alert).toBeTruthy();
    expect(loader).toHaveBeenCalledTimes(2);

    const retryButton = screen.getByRole('button');
    fireEvent.click(retryButton);

    expect(await screen.findByTestId('section-retry-ok')).toBeTruthy();
    expect(loader).toHaveBeenCalledTimes(3);
    expect(consoleErrorSpy).toHaveBeenCalled();
  });
});
