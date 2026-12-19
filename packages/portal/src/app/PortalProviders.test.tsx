import { act } from '@testing-library/react';
import type { Root } from 'react-dom/client';
import { afterEach, describe, expect, it, vi } from 'vitest';
import { mountPortalRoot } from './PortalProviders';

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
});
