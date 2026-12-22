import { MemohApiError } from '@memoh/api-sdk';
import { useQueryClient, type QueryClient } from '@tanstack/react-query';
import { act, cleanup, render } from '@testing-library/react';
import type { Root } from 'react-dom/client';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { PortalProviders, ensurePortalChunkReloadHandler, mountPortalRoot } from './PortalProviders';

function createBootSplashDom(): { rootEl: HTMLDivElement; splashEl: HTMLDivElement; detailEl: HTMLParagraphElement } {
  const rootEl = document.createElement('div');
  rootEl.id = 'root';

  const splashEl = document.createElement('div');
  splashEl.id = 'boot-splash';
  splashEl.className = 'boot-splash';
  splashEl.setAttribute('role', 'status');
  splashEl.setAttribute('aria-live', 'polite');

  const detailEl = document.createElement('p');
  detailEl.id = 'boot-splash-detail';
  detailEl.hidden = true;
  splashEl.append(detailEl);

  document.body.append(rootEl, splashEl);
  return { rootEl, splashEl, detailEl };
}

function mockReducedMotion(matches: boolean): void {
  vi.spyOn(window, 'matchMedia').mockImplementation(
    (query: string) =>
      ({
        matches: query === '(prefers-reduced-motion: reduce)' ? matches : false,
        media: query,
        onchange: null,
        addListener: vi.fn<() => void>(),
        removeListener: vi.fn<() => void>(),
        addEventListener: vi.fn<() => void>(),
        removeEventListener: vi.fn<() => void>(),
        dispatchEvent: vi.fn<() => boolean>(),
      }) as unknown as MediaQueryList,
  );
}

describe('mountPortalRoot boot stylesheet sentinel', () => {
  let mountedRoot: Root | null = null;

  afterEach(() => {
    vi.useRealTimers();
    vi.restoreAllMocks();
    if (mountedRoot) {
      act(() => {
        mountedRoot?.unmount();
      });
      mountedRoot = null;
    }
    delete window.__memohClearBootGuard;
    document.documentElement.style.removeProperty('--memoh-styles-loaded');
    document.body.innerHTML = '';
  });

  it('reveals #boot-splash.is-failed and skips React mount when --memoh-styles-loaded is missing', () => {
    const { rootEl, splashEl, detailEl } = createBootSplashDom();
    const clearBootGuard = vi.fn<() => void>();
    window.__memohClearBootGuard = clearBootGuard;

    act(() => {
      mountedRoot = mountPortalRoot(rootEl, <div data-testid="mounted-app">App</div>);
    });

    expect(mountedRoot).toBeNull();
    expect(clearBootGuard).not.toHaveBeenCalled();
    expect(rootEl.childElementCount).toBe(0);
    expect(splashEl.isConnected).toBe(true);
    expect(splashEl.classList.contains('is-failed')).toBe(true);
    expect(splashEl.getAttribute('role')).toBe('alert');
    expect(splashEl.getAttribute('aria-live')).toBe('assertive');
    expect(detailEl.textContent).toBe('Failed to load the main stylesheet');
  });

  it('keeps an existing early entry-asset failure untouched and skips React mount', () => {
    const { rootEl, splashEl, detailEl } = createBootSplashDom();
    const clearBootGuard = vi.fn<() => void>();
    window.__memohClearBootGuard = clearBootGuard;
    document.documentElement.style.setProperty('--memoh-styles-loaded', '1');
    splashEl.classList.add('is-failed');
    detailEl.textContent = 'Failed to load /assets/index.js';

    act(() => {
      mountedRoot = mountPortalRoot(rootEl, <div data-testid="mounted-app">App</div>);
    });

    expect(mountedRoot).toBeNull();
    expect(clearBootGuard).not.toHaveBeenCalled();
    expect(rootEl.childElementCount).toBe(0);
    expect(splashEl.isConnected).toBe(true);
    expect(splashEl.classList.contains('is-failed')).toBe(true);
    expect(detailEl.textContent).toBe('Failed to load /assets/index.js');
  });

  it('dismisses #boot-splash, clears the boot guard, and mounts the app when --memoh-styles-loaded is present', () => {
    const { rootEl, splashEl } = createBootSplashDom();
    const clearBootGuard = vi.fn<() => void>();
    window.__memohClearBootGuard = clearBootGuard;
    document.documentElement.style.setProperty('--memoh-styles-loaded', '1');

    act(() => {
      mountedRoot = mountPortalRoot(rootEl, <div data-testid="mounted-app">App</div>);
    });

    expect(mountedRoot).not.toBeNull();
    expect(clearBootGuard).toHaveBeenCalledTimes(1);
    expect(splashEl.isConnected).toBe(false);
    expect(document.getElementById('boot-splash')).toBeNull();
    expect(rootEl.querySelector('[data-testid="mounted-app"]')?.textContent).toBe('App');
  });

  it('removes #boot-splash immediately on fast (<200ms) or reduced-motion loads even when animations are supported', () => {
    const first = createBootSplashDom();
    first.splashEl.style.transition = 'opacity 175ms ease-out';
    first.splashEl.getAnimations = () => [];
    mockReducedMotion(false);
    vi.spyOn(performance, 'now').mockReturnValue(120);
    document.documentElement.style.setProperty('--memoh-styles-loaded', '1');

    act(() => {
      mountedRoot = mountPortalRoot(first.rootEl, <div data-testid="mounted-app">Fast</div>);
    });

    expect(first.splashEl.isConnected).toBe(false);

    act(() => {
      mountedRoot?.unmount();
    });
    mountedRoot = null;
    document.body.innerHTML = '';

    const second = createBootSplashDom();
    second.splashEl.style.transition = 'opacity 175ms ease-out';
    second.splashEl.getAnimations = () => [];
    mockReducedMotion(true);
    vi.spyOn(performance, 'now').mockReturnValue(600);

    act(() => {
      mountedRoot = mountPortalRoot(second.rootEl, <div data-testid="mounted-app">Reduced</div>);
    });

    expect(second.splashEl.isConnected).toBe(false);
  });

  it('fades out #boot-splash with .is-leaving after 200ms and removes it on transitionend or fallback timeout', () => {
    vi.useFakeTimers();
    const { rootEl, splashEl, detailEl } = createBootSplashDom();
    splashEl.style.transition = 'opacity 175ms ease-out';
    splashEl.getAnimations = () => [];
    mockReducedMotion(false);
    vi.spyOn(performance, 'now').mockReturnValue(450);
    document.documentElement.style.setProperty('--memoh-styles-loaded', '1');

    act(() => {
      mountedRoot = mountPortalRoot(rootEl, <div data-testid="mounted-app">Animated</div>);
    });

    expect(splashEl.isConnected).toBe(true);
    expect(splashEl.classList.contains('is-leaving')).toBe(true);

    detailEl.dispatchEvent(new Event('transitionend', { bubbles: true }));
    expect(splashEl.isConnected).toBe(true);

    splashEl.dispatchEvent(new Event('transitionend'));
    expect(splashEl.isConnected).toBe(false);

    act(() => {
      mountedRoot?.unmount();
    });
    mountedRoot = null;
    document.body.innerHTML = '';

    const fallback = createBootSplashDom();
    fallback.splashEl.style.transition = 'opacity 175ms ease-out';
    fallback.splashEl.getAnimations = () => [];
    act(() => {
      mountedRoot = mountPortalRoot(fallback.rootEl, <div data-testid="mounted-app">Fallback</div>);
    });

    expect(fallback.splashEl.isConnected).toBe(true);
    expect(fallback.splashEl.classList.contains('is-leaving')).toBe(true);

    vi.advanceTimersByTime(220);
    expect(fallback.splashEl.isConnected).toBe(false);
  });

  it('mounts normally and clears the boot guard without checking --memoh-styles-loaded when #boot-splash is absent', () => {
    const rootEl = document.createElement('div');
    document.body.append(rootEl);
    const clearBootGuard = vi.fn<() => void>();
    window.__memohClearBootGuard = clearBootGuard;

    act(() => {
      mountedRoot = mountPortalRoot(rootEl, <div data-testid="mounted-app">App</div>);
    });

    expect(mountedRoot).not.toBeNull();
    expect(clearBootGuard).toHaveBeenCalledTimes(1);
    expect(rootEl.querySelector('[data-testid="mounted-app"]')?.textContent).toBe('App');
  });

  it('installs the vite:preloadError reload handler idempotently across ensurePortalChunkReloadHandler and mountPortalRoot', () => {
    window.sessionStorage.clear();
    const { rootEl } = createBootSplashDom();
    document.documentElement.style.setProperty('--memoh-styles-loaded', '1');
    const reloadSpy = vi.spyOn(window.location, 'reload').mockImplementation(() => {
      // Clear cooldown storage inside the reload mock so any leaked duplicate listener would fire too.
      window.sessionStorage.clear();
    });
    try {
      ensurePortalChunkReloadHandler();
      ensurePortalChunkReloadHandler();
      act(() => {
        mountedRoot = mountPortalRoot(rootEl, <div data-testid="mounted-app">App</div>);
      });

      const event = new Event('vite:preloadError', { cancelable: true });
      window.dispatchEvent(event);

      expect(event.defaultPrevented).toBe(true);
      expect(reloadSpy).toHaveBeenCalledTimes(1);
    } finally {
      reloadSpy.mockRestore();
      window.sessionStorage.clear();
    }
  });

  it('defers optional CJK font loading until after __memohClearBootGuard and never triggers chunk reload on font CSS failure', async () => {
    vi.resetModules();
    vi.doMock('@memoh/ui/fonts-cjk.css?url', () => ({ default: '/assets/misans-vf-test.css' }));
    document.head.querySelectorAll('link[data-memoh-cjk-fonts]').forEach((node) => node.remove());
    window.sessionStorage.clear();

    const { rootEl, splashEl } = createBootSplashDom();
    document.documentElement.style.setProperty('--memoh-styles-loaded', '1');
    window.localStorage.setItem('memoh:locale', 'zh-CN');
    const reloadSpy = vi.spyOn(window.location, 'reload').mockImplementation(() => undefined);
    const originalHeadAppend = document.head.append.bind(document.head);
    const mountedFontLinks: HTMLLinkElement[] = [];
    const headAppendSpy = vi.spyOn(document.head, 'append').mockImplementation((...nodes) => {
      for (const node of nodes) {
        if (node instanceof HTMLLinkElement && node.hasAttribute('data-memoh-cjk-fonts')) {
          mountedFontLinks.push(node);
        }
      }
      originalHeadAppend(...nodes);
    });

    let guardCleared = false;
    const onCaptureError = (event: Event) => {
      if (guardCleared) return;
      const el = event.target;
      if (el instanceof Element && el.matches('script[type="module"][src], link[rel="stylesheet"]')) {
        splashEl.classList.add('is-failed');
      }
    };
    window.addEventListener('error', onCaptureError, true);
    window.__memohClearBootGuard = () => {
      guardCleared = true;
      window.removeEventListener('error', onCaptureError, true);
    };

    try {
      const freshI18n = await import('#shared/i18n');
      const freshProviders = await import('./PortalProviders');

      freshProviders.ensurePortalChunkReloadHandler();
      await freshI18n.preloadPortalLocale();
      expect(mountedFontLinks).toHaveLength(0);
      expect(splashEl.classList.contains('is-failed')).toBe(false);

      act(() => {
        mountedRoot = freshProviders.mountPortalRoot(rootEl, <div data-testid="cjk-mounted">Mounted</div>);
      });

      expect(guardCleared).toBe(true);
      expect(mountedFontLinks).toHaveLength(1);
      const fontLink = mountedFontLinks[0];
      expect(fontLink?.rel).toBe('stylesheet');
      expect(fontLink?.getAttribute('href')).toBe('/assets/misans-vf-test.css');

      // If the environment did not auto-dispatch a stylesheet error on append, dispatch one explicitly.
      if (fontLink?.isConnected) {
        fontLink.dispatchEvent(new Event('error'));
      }
      expect(reloadSpy).not.toHaveBeenCalled();
      expect(mountedRoot).not.toBeNull();
      expect(splashEl.classList.contains('is-failed')).toBe(false);
      expect(rootEl.querySelector('[data-testid="cjk-mounted"]')?.textContent).toBe('Mounted');
      expect(fontLink?.isConnected).toBe(false);
      expect(document.head.querySelector('link[data-memoh-cjk-fonts]')).toBeNull();

      // Failing the optional font stylesheet must not poison cjkFontsLoaded; retry mounts a fresh link.
      await freshI18n.setPortalLocale('zh-CN');
      expect(mountedFontLinks).toHaveLength(2);
    } finally {
      headAppendSpy.mockRestore();
      vi.doUnmock('@memoh/ui/fonts-cjk.css?url');
      reloadSpy.mockRestore();
      window.removeEventListener('error', onCaptureError, true);
      window.localStorage.clear();
      window.sessionStorage.clear();
      document.head.querySelectorAll('link[data-memoh-cjk-fonts]').forEach((node) => node.remove());
      vi.resetModules();
    }
  });
});

describe('PortalProviders extraPublicPathPrefixes synchronization', () => {
  afterEach(() => {
    cleanup();
    window.history.replaceState(null, '', '/');
    window.localStorage.clear();
    window.sessionStorage.clear();
    vi.restoreAllMocks();
  });

  it('propagates updated extraPublicPathPrefixes to the default QueryClient without recreating it', async () => {
    const capturedClients: QueryClient[] = [];
    function CaptureQueryClient() {
      const qc = useQueryClient();
      capturedClients.push(qc);
      return null;
    }

    const replaceSpy = vi.spyOn(window.location, 'replace').mockImplementation(() => undefined);
    const onLoggedOut = vi.fn<(qc: QueryClient) => void>();
    const unauthErr = new MemohApiError({
      kind: 'unauthenticated',
      code: 'iam.unauthenticated',
      status: 401,
      message: 'Session expired',
      retryable: false,
      retryAfterMs: null,
      requestId: null,
      traceId: null,
      fieldViolations: [],
      metadata: {},
      cause: undefined,
    });

    window.history.replaceState(null, '', '/p/sample');
    const { rerender } = render(
      <PortalProviders extraPublicPathPrefixes={['/p']} onLoggedOut={onLoggedOut}>
        <CaptureQueryClient />
      </PortalProviders>,
    );

    const firstClient = capturedClients.at(-1);
    expect(firstClient).toBeDefined();
    await expect(
      firstClient!.fetchQuery({
        queryKey: ['providers', 'extra-public', 'initial'],
        queryFn: () => Promise.reject(unauthErr),
        retry: false,
      }),
    ).rejects.toThrow('Session expired');
    expect(replaceSpy).not.toHaveBeenCalled();
    expect(onLoggedOut).not.toHaveBeenCalled();

    // Updating extraPublicPathPrefixes keeps the same QueryClient instance and enforces the new prefixes.
    rerender(
      <PortalProviders extraPublicPathPrefixes={['/other']} onLoggedOut={onLoggedOut}>
        <CaptureQueryClient />
      </PortalProviders>,
    );
    expect(capturedClients.at(-1)).toBe(firstClient);

    await expect(
      firstClient!.fetchQuery({
        queryKey: ['providers', 'extra-public', 'updated'],
        queryFn: () => Promise.reject(unauthErr),
        retry: false,
      }),
    ).rejects.toThrow('Session expired');
    expect(onLoggedOut).toHaveBeenCalledTimes(1);
    expect(onLoggedOut).toHaveBeenCalledWith(firstClient);
    expect(replaceSpy).toHaveBeenCalledWith('/login?return_to=%2Fp%2Fsample');
  });

  it('delegates 401 redirect to onUnauthenticatedNavigate when provided and forwards active QueryClient to onLoggedOut', async () => {
    let capturedClient: QueryClient | undefined;
    function CaptureQueryClient() {
      capturedClient = useQueryClient();
      return null;
    }

    const replaceSpy = vi.spyOn(window.location, 'replace').mockImplementation(() => undefined);
    const onUnauthenticatedNavigate = vi.fn<(loginUrl: string) => void>();
    const onLoggedOut = vi.fn<(qc: QueryClient) => void>();
    const unauthErr = new MemohApiError({
      kind: 'unauthenticated',
      code: 'iam.unauthenticated',
      status: 401,
      message: 'Session expired',
      retryable: false,
      retryAfterMs: null,
      requestId: null,
      traceId: null,
      fieldViolations: [],
      metadata: {},
      cause: undefined,
    });

    window.history.replaceState(null, '', '/settings/account');
    render(
      <PortalProviders onUnauthenticatedNavigate={onUnauthenticatedNavigate} onLoggedOut={onLoggedOut}>
        <CaptureQueryClient />
      </PortalProviders>,
    );

    expect(capturedClient).toBeDefined();
    await expect(
      capturedClient!.fetchQuery({
        queryKey: ['providers', 'custom-nav'],
        queryFn: () => Promise.reject(unauthErr),
        retry: false,
      }),
    ).rejects.toThrow('Session expired');

    expect(onLoggedOut).toHaveBeenCalledTimes(1);
    expect(onLoggedOut).toHaveBeenCalledWith(capturedClient);
    expect(onUnauthenticatedNavigate).toHaveBeenCalledWith('/login?return_to=%2Fsettings%2Faccount');
    expect(replaceSpy).not.toHaveBeenCalled();
  });
});
