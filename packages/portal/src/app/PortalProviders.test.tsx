import { act } from '@testing-library/react';
import type { Root } from 'react-dom/client';
import { afterEach, describe, expect, it } from 'vitest';
import { mountPortalRoot } from './PortalProviders';

function createBootSplashDom(): { rootEl: HTMLDivElement; splashEl: HTMLDivElement; detailEl: HTMLParagraphElement } {
  const rootEl = document.createElement('div');
  rootEl.id = 'root';

  const splashEl = document.createElement('div');
  splashEl.id = 'boot-splash';
  splashEl.className = 'boot-splash';

  const detailEl = document.createElement('p');
  detailEl.id = 'boot-splash-detail';
  detailEl.hidden = true;
  splashEl.append(detailEl);

  document.body.append(rootEl, splashEl);
  return { rootEl, splashEl, detailEl };
}

describe('mountPortalRoot boot stylesheet sentinel', () => {
  let mountedRoot: Root | null = null;

  afterEach(() => {
    if (mountedRoot) {
      act(() => {
        mountedRoot?.unmount();
      });
      mountedRoot = null;
    }
    document.documentElement.style.removeProperty('--memoh-styles-loaded');
    document.body.innerHTML = '';
  });

  it('reveals #boot-splash.is-failed and skips React mount when --memoh-styles-loaded is missing', () => {
    const { rootEl, splashEl, detailEl } = createBootSplashDom();

    act(() => {
      mountedRoot = mountPortalRoot(rootEl, <div data-testid="mounted-app">App</div>);
    });

    expect(mountedRoot).toBeNull();
    expect(rootEl.childElementCount).toBe(0);
    expect(splashEl.isConnected).toBe(true);
    expect(splashEl.classList.contains('is-failed')).toBe(true);
    expect(detailEl.textContent).toBe('Failed to load the main stylesheet');
  });

  it('keeps an existing early entry-asset failure untouched and skips React mount', () => {
    const { rootEl, splashEl, detailEl } = createBootSplashDom();
    document.documentElement.style.setProperty('--memoh-styles-loaded', '1');
    splashEl.classList.add('is-failed');
    detailEl.textContent = 'Failed to load /assets/index.js';

    act(() => {
      mountedRoot = mountPortalRoot(rootEl, <div data-testid="mounted-app">App</div>);
    });

    expect(mountedRoot).toBeNull();
    expect(rootEl.childElementCount).toBe(0);
    expect(splashEl.isConnected).toBe(true);
    expect(splashEl.classList.contains('is-failed')).toBe(true);
    expect(detailEl.textContent).toBe('Failed to load /assets/index.js');
  });

  it('dismisses #boot-splash and mounts the app when --memoh-styles-loaded is present', () => {
    const { rootEl, splashEl } = createBootSplashDom();
    document.documentElement.style.setProperty('--memoh-styles-loaded', '1');

    act(() => {
      mountedRoot = mountPortalRoot(rootEl, <div data-testid="mounted-app">App</div>);
    });

    expect(mountedRoot).not.toBeNull();
    expect(splashEl.isConnected).toBe(false);
    expect(document.getElementById('boot-splash')).toBeNull();
    expect(rootEl.querySelector('[data-testid="mounted-app"]')?.textContent).toBe('App');
  });

  it('mounts normally without checking --memoh-styles-loaded when #boot-splash is absent', () => {
    const rootEl = document.createElement('div');
    document.body.append(rootEl);

    act(() => {
      mountedRoot = mountPortalRoot(rootEl, <div data-testid="mounted-app">App</div>);
    });

    expect(mountedRoot).not.toBeNull();
    expect(rootEl.querySelector('[data-testid="mounted-app"]')?.textContent).toBe('App');
  });
});
