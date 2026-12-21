import { act, cleanup, fireEvent, render, screen } from '@testing-library/react';
import { useMemo } from 'react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { getActiveLocale, initLocale, setActiveLocale, useLocale, useMessages } from './index';

function LocaleProbe() {
  const { locale, setLocale } = useLocale();
  const m = useMessages();
  return (
    <div>
      <span data-testid="locale">{locale}</span>
      <span data-testid="save-label">{m.common_save()}</span>
      <span data-testid="join-label">{m.auth_signupCompleteJoinTenantSubtitle({ tenant: 'Acme' })}</span>
      <button type="button" onClick={() => setLocale('zh-CN')}>
        to-zh
      </button>
      <button type="button" onClick={() => setLocale('ja-JP')}>
        to-ja
      </button>
      <button type="button" onClick={() => setLocale('en-US')}>
        to-en
      </button>
    </div>
  );
}

describe('Portal i18n React hooks & browser persistence', () => {
  beforeEach(() => {
    window.localStorage.clear();
    setActiveLocale('en-US');
  });

  afterEach(() => {
    cleanup();
    window.localStorage.clear();
    setActiveLocale('en-US');
  });

  it('hydrates active locale from localStorage on initLocale and syncs document.documentElement.lang', () => {
    window.localStorage.setItem('memoh:locale', 'ja-JP');
    expect(initLocale()).toBe('ja-JP');
    expect(getActiveLocale()).toBe('ja-JP');
    expect(document.documentElement.lang).toBe('ja-JP');
  });

  it('re-renders consumers reactively on setLocale and persists to localStorage and html[lang]', () => {
    render(<LocaleProbe />);
    expect(screen.getByTestId('locale').textContent).toBe('en-US');
    expect(screen.getByTestId('save-label').textContent).toBe('Save');
    expect(screen.getByTestId('join-label').textContent).toBe('Finish creating your account to join Acme.');

    fireEvent.click(screen.getByText('to-zh'));
    expect(screen.getByTestId('locale').textContent).toBe('zh-CN');
    expect(window.localStorage.getItem('memoh:locale')).toBe('zh-CN');
    expect(document.documentElement.lang).toBe('zh-CN');
    expect(/[\u4e00-\u9fff]/.test(screen.getByTestId('save-label').textContent ?? '')).toBe(true);
    expect(screen.getByTestId('join-label').textContent).toContain('Acme');

    fireEvent.click(screen.getByText('to-ja'));
    expect(screen.getByTestId('locale').textContent).toBe('ja-JP');
    expect(window.localStorage.getItem('memoh:locale')).toBe('ja-JP');
    expect(document.documentElement.lang).toBe('ja-JP');
    expect(/[\u3040-\u30ff]/.test(screen.getByTestId('join-label').textContent ?? '')).toBe(true);
    expect(screen.getByTestId('join-label').textContent).toContain('Acme');

    fireEvent.click(screen.getByText('to-en'));
    expect(screen.getByTestId('locale').textContent).toBe('en-US');
    expect(window.localStorage.getItem('memoh:locale')).toBe('en-US');
    expect(document.documentElement.lang).toBe('en-US');
    expect(screen.getByTestId('save-label').textContent).toBe('Save');
  });

  it('invalidates memoized useMessages consumers when an unloaded locale finishes loading asynchronously', async () => {
    vi.resetModules();
    let resolveZh!: (mod: Record<string, unknown>) => void;
    const deferredZh = new Promise<Record<string, unknown>>((resolve) => {
      resolveZh = resolve;
    });
    const zhCatalogModule = await import('#paraglide/catalogs/zh-CN');
    vi.doMock('#paraglide/catalogs/zh-CN', () => deferredZh);

    try {
      window.localStorage.setItem('memoh:locale', 'zh-CN');
      const fresh = await import('./index');

      function MemoizedConsumer() {
        const m = fresh.useMessages();
        const title = useMemo(() => m.auth_welcomeTitle(), [m]);
        return <span data-testid="memo-title">{title}</span>;
      }

      render(<MemoizedConsumer />);
      // Before zh-CN loads, falls back to static en-US copy rather than raw key.
      expect(screen.getByTestId('memo-title').textContent).toBe('Sign in to Memoh');

      const loadPromise = fresh.preloadPortalLocale('zh-CN');
      await act(async () => {
        resolveZh(zhCatalogModule);
        await loadPromise;
      });

      // Returning a fresh proxy reference on catalogVersion bump invalidates useMemo([m]).
      const updatedTitle = screen.getByTestId('memo-title').textContent ?? '';
      expect(updatedTitle).toBe(zhCatalogModule.auth_welcomeTitle());
      expect(/[\u4e00-\u9fff]/.test(updatedTitle)).toBe(true);
    } finally {
      vi.doUnmock('#paraglide/catalogs/zh-CN');
      vi.resetModules();
    }
  });

  it('retries a failed initial non-base locale load with bounded backoff and recovers without raw keys', async () => {
    vi.useFakeTimers();
    vi.resetModules();
    const zhCatalogModule = await import('#paraglide/catalogs/zh-CN');
    let attempts = 0;
    vi.doMock('#paraglide/catalogs/zh-CN', () => {
      attempts += 1;
      if (attempts === 1) {
        return Promise.reject(new Error('aborted during back navigation'));
      }
      return zhCatalogModule;
    });

    try {
      window.localStorage.setItem('memoh:locale', 'zh-CN');
      const fresh = await import('./index');

      function RetryProbe() {
        const m = fresh.useMessages();
        const title = useMemo(() => m.auth_welcomeTitle(), [m]);
        return <span data-testid="retry-title">{title}</span>;
      }

      render(<RetryProbe />);
      fresh.initLocale();
      await act(async () => {
        await Promise.resolve();
        await Promise.resolve();
      });

      expect(attempts).toBe(1);
      expect(fresh.isPortalLocaleLoaded('zh-CN')).toBe(false);
      expect(screen.getByTestId('retry-title').textContent).toBe('Sign in to Memoh');

      await act(async () => {
        await vi.advanceTimersByTimeAsync(300);
      });

      expect(attempts).toBe(2);
      expect(fresh.isPortalLocaleLoaded('zh-CN')).toBe(true);
      const recoveredTitle = screen.getByTestId('retry-title').textContent ?? '';
      expect(recoveredTitle).toBe(zhCatalogModule.auth_welcomeTitle());
      expect(/[\u4e00-\u9fff]/.test(recoveredTitle)).toBe(true);
    } finally {
      vi.useRealTimers();
      vi.doUnmock('#paraglide/catalogs/zh-CN');
      vi.resetModules();
    }
  });

  it('bounds retry attempts after [300, 1500] ms backoff and cancels pending retries when setPortalLocale runs', async () => {
    vi.useFakeTimers();
    vi.resetModules();
    let attempts = 0;
    vi.doMock('#paraglide/catalogs/zh-CN', () => {
      attempts += 1;
      return Promise.reject(new Error('persistent chunk failure'));
    });

    try {
      window.localStorage.setItem('memoh:locale', 'zh-CN');
      const fresh = await import('./index');

      fresh.initLocale();
      await act(async () => {
        await Promise.resolve();
        await Promise.resolve();
      });
      expect(attempts).toBe(1);

      await act(async () => {
        await vi.advanceTimersByTimeAsync(300);
      });
      expect(attempts).toBe(2);

      await act(async () => {
        await vi.advanceTimersByTimeAsync(1500);
      });
      expect(attempts).toBe(3);

      // Exhausted retries must not schedule additional background loads.
      await act(async () => {
        await vi.advanceTimersByTimeAsync(10_000);
      });
      expect(attempts).toBe(3);

      // Starting a fresh retry via syncPortalLocale and immediately switching locale cancels the timer.
      fresh.syncPortalLocale();
      await act(async () => {
        await Promise.resolve();
        await Promise.resolve();
      });
      expect(attempts).toBe(4);

      await fresh.setPortalLocale('en-US');
      await act(async () => {
        await vi.advanceTimersByTimeAsync(5000);
      });
      expect(attempts).toBe(4);
      expect(fresh.getActiveLocale()).toBe('en-US');
    } finally {
      vi.useRealTimers();
      vi.doUnmock('#paraglide/catalogs/zh-CN');
      vi.resetModules();
    }
  });

  it('preserves active locale in syncPortalLocale when localStorage is empty or restricted', async () => {
    vi.resetModules();
    const fresh = await import('./index');
    await fresh.setPortalLocale('zh-CN');
    expect(fresh.getActiveLocale()).toBe('zh-CN');

    // Empty storage must not revert active locale back to navigator.language.
    window.localStorage.clear();
    expect(fresh.syncPortalLocale()).toBe('zh-CN');
    expect(fresh.getActiveLocale()).toBe('zh-CN');

    // Throwing localStorage (private browsing) must also preserve active locale.
    const getItemSpy = vi.spyOn(Storage.prototype, 'getItem').mockImplementation(() => {
      throw new Error('storage blocked');
    });
    try {
      expect(fresh.syncPortalLocale()).toBe('zh-CN');
      expect(fresh.getActiveLocale()).toBe('zh-CN');
    } finally {
      getItemSpy.mockRestore();
      vi.resetModules();
    }
  });

  it('recovers when portal catalog is loaded while an external host catalog fails transiently, and vice versa', async () => {
    vi.useFakeTimers();
    vi.resetModules();
    const zhCatalogModule = await import('#paraglide/catalogs/zh-CN');

    // Case 1: portal zh-CN succeeds immediately while external host loader fails once then succeeds.
    vi.doMock('#paraglide/catalogs/zh-CN', () => zhCatalogModule);
    try {
      window.localStorage.setItem('memoh:locale', 'zh-CN');
      const fresh = await import('./index');
      let externalAttempts = 0;
      let externalLoaded = false;
      const unregister = fresh.registerPortalLocaleLoader({
        isLoaded: (loc) => loc === 'en-US' || (loc === 'zh-CN' && externalLoaded),
        load: (loc) => {
          if (loc !== 'zh-CN') return Promise.resolve();
          externalAttempts += 1;
          if (externalAttempts === 1) {
            return Promise.reject(new Error('host catalog aborted'));
          }
          externalLoaded = true;
          return Promise.resolve();
        },
      });

      try {
        const beforeProxy = fresh.getMessages('zh-CN');
        fresh.initLocale();
        await act(async () => {
          await Promise.resolve();
          await Promise.resolve();
        });
        expect(externalAttempts).toBe(1);
        expect(fresh.isPortalLocaleLoaded('zh-CN')).toBe(false);

        await act(async () => {
          await vi.advanceTimersByTimeAsync(300);
        });
        expect(externalAttempts).toBe(2);
        expect(fresh.isPortalLocaleLoaded('zh-CN')).toBe(true);
        expect(fresh.getMessages('zh-CN')).not.toBe(beforeProxy);
      } finally {
        unregister();
      }
    } finally {
      vi.doUnmock('#paraglide/catalogs/zh-CN');
      vi.resetModules();
    }

    // Case 2: external host loader succeeds immediately while portal zh-CN fails once then succeeds.
    let portalAttempts = 0;
    vi.doMock('#paraglide/catalogs/zh-CN', () => {
      portalAttempts += 1;
      if (portalAttempts === 1) {
        return Promise.reject(new Error('portal catalog aborted'));
      }
      return zhCatalogModule;
    });

    try {
      window.localStorage.setItem('memoh:locale', 'zh-CN');
      const fresh = await import('./index');
      let externalLoaded = false;
      const unregister = fresh.registerPortalLocaleLoader({
        isLoaded: (loc) => loc === 'en-US' || (loc === 'zh-CN' && externalLoaded),
        load: (loc) => {
          if (loc === 'zh-CN') externalLoaded = true;
          return Promise.resolve();
        },
      });

      try {
        fresh.initLocale();
        await act(async () => {
          await Promise.resolve();
          await Promise.resolve();
        });
        expect(portalAttempts).toBe(1);
        expect(externalLoaded).toBe(true);
        expect(fresh.isPortalLocaleLoaded('zh-CN')).toBe(false);

        await act(async () => {
          await vi.advanceTimersByTimeAsync(300);
        });
        expect(portalAttempts).toBe(2);
        expect(fresh.isPortalLocaleLoaded('zh-CN')).toBe(true);
      } finally {
        unregister();
      }
    } finally {
      vi.useRealTimers();
      vi.doUnmock('#paraglide/catalogs/zh-CN');
      vi.resetModules();
    }
  });

  it('retries switching to a different stored locale when syncPortalLocale hits a transient catalog failure', async () => {
    vi.useFakeTimers();
    vi.resetModules();
    const zhCatalogModule = await import('#paraglide/catalogs/zh-CN');
    let attempts = 0;
    vi.doMock('#paraglide/catalogs/zh-CN', () => {
      attempts += 1;
      if (attempts === 1) {
        return Promise.reject(new Error('transient offline on bfcache restore'));
      }
      return zhCatalogModule;
    });

    try {
      window.localStorage.setItem('memoh:locale', 'en-US');
      const fresh = await import('./index');
      await fresh.setPortalLocale('en-US');
      expect(fresh.getActiveLocale()).toBe('en-US');

      // Sibling tab switched localStorage to zh-CN while this tab was frozen in bfcache.
      window.localStorage.setItem('memoh:locale', 'zh-CN');
      fresh.syncPortalLocale();
      await act(async () => {
        await Promise.resolve();
        await Promise.resolve();
      });

      // First attempt failed so active locale stays en-US, but bounded backoff targets stored zh-CN.
      expect(attempts).toBe(1);
      expect(fresh.getActiveLocale()).toBe('en-US');

      await act(async () => {
        await vi.advanceTimersByTimeAsync(300);
      });

      expect(attempts).toBe(2);
      expect(fresh.getActiveLocale()).toBe('zh-CN');
      expect(document.documentElement.lang).toBe('zh-CN');
      expect(fresh.isPortalLocaleLoaded('zh-CN')).toBe(true);
    } finally {
      vi.useRealTimers();
      vi.doUnmock('#paraglide/catalogs/zh-CN');
      vi.resetModules();
    }
  });

  it('mounts optional simplified Chinese font stylesheet via <link> only for zh-CN without triggering vite:preloadError', async () => {
    vi.resetModules();
    vi.doMock('@memoh/ui/fonts-cjk.css?url', () => ({ default: '/assets/misans-vf-test.css' }));
    document.head.querySelectorAll('link[data-memoh-cjk-fonts]').forEach((node) => node.remove());
    const preloadErrorSpy = vi.fn<() => void>();
    window.addEventListener('vite:preloadError', preloadErrorSpy);

    // Stage font links in a detached container so happy-dom does not auto-fail stylesheet fetches before assertions.
    const stagedHead = document.createElement('div');
    const originalAppend = document.head.append.bind(document.head);
    const originalQuerySelector = document.head.querySelector.bind(document.head);
    const appendSpy = vi.spyOn(document.head, 'append').mockImplementation((...nodes) => {
      for (const node of nodes) {
        if (node instanceof HTMLLinkElement && node.hasAttribute('data-memoh-cjk-fonts')) {
          stagedHead.append(node);
        } else {
          originalAppend(node);
        }
      }
    });
    const querySpy = vi.spyOn(document.head, 'querySelector').mockImplementation((selector: string) => {
      if (selector.includes('data-memoh-cjk-fonts')) {
        return stagedHead.querySelector(selector);
      }
      return originalQuerySelector(selector);
    });

    try {
      const fresh = await import('./index');

      await fresh.setPortalLocale('en-US');
      expect(stagedHead.querySelector('link[data-memoh-cjk-fonts]')).toBeNull();

      await fresh.setPortalLocale('ja-JP');
      expect(stagedHead.querySelector('link[data-memoh-cjk-fonts]')).toBeNull();

      await fresh.setPortalLocale('zh-CN');
      const firstLink = stagedHead.querySelector<HTMLLinkElement>('link[data-memoh-cjk-fonts="loading"]');
      expect(firstLink).not.toBeNull();
      expect(firstLink?.rel).toBe('stylesheet');
      expect(firstLink?.getAttribute('href')).toBe('/assets/misans-vf-test.css');

      // Simulate stylesheet network error; link is removed, zero vite:preloadError is dispatched, and retry works.
      firstLink?.dispatchEvent(new Event('error'));
      expect(preloadErrorSpy).not.toHaveBeenCalled();
      expect(stagedHead.querySelector('link[data-memoh-cjk-fonts]')).toBeNull();

      await fresh.setPortalLocale('zh-CN');
      const retryLink = stagedHead.querySelector<HTMLLinkElement>('link[data-memoh-cjk-fonts="loading"]');
      expect(retryLink).not.toBeNull();

      retryLink?.dispatchEvent(new Event('load'));
      expect(retryLink?.getAttribute('data-memoh-cjk-fonts')).toBe('loaded');

      await fresh.setPortalLocale('zh-CN');
      expect(stagedHead.querySelectorAll('link[data-memoh-cjk-fonts]')).toHaveLength(1);
    } finally {
      appendSpy.mockRestore();
      querySpy.mockRestore();
      vi.doUnmock('@memoh/ui/fonts-cjk.css?url');
      window.removeEventListener('vite:preloadError', preloadErrorSpy);
      document.head.querySelectorAll('link[data-memoh-cjk-fonts]').forEach((node) => node.remove());
      vi.resetModules();
    }
  });
});
