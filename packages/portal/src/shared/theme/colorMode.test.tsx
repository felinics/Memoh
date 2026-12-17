import { cleanup, render } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  acquireSystemThemeFollow,
  initThemeMode,
  isSystemThemeAuthPath,
  setThemeMode,
  useSystemThemeFollow,
  useThemeMode,
} from './colorMode';

function mockMatchMedia(prefersDark: boolean) {
  let matches = prefersDark;
  vi.spyOn(window, 'matchMedia').mockImplementation((query: string): MediaQueryList => {
    const list: MediaQueryList = {
      get matches() {
        return query.includes('prefers-color-scheme: dark') ? matches : false;
      },
      media: query,
      onchange: null,
      addEventListener: vi.fn<MediaQueryList['addEventListener']>(),
      removeEventListener: vi.fn<MediaQueryList['removeEventListener']>(),
      addListener: vi.fn<MediaQueryList['addListener']>(),
      removeListener: vi.fn<MediaQueryList['removeListener']>(),
      dispatchEvent: () => true,
    };
    return list;
  });
  return {
    setDark(next: boolean) {
      matches = next;
    },
  };
}

function AuthPageStub() {
  useSystemThemeFollow();
  const { mode, resolvedDark } = useThemeMode();
  return <div data-testid="theme-state">{`${mode}:${resolvedDark ? 'dark' : 'light'}`}</div>;
}

describe('colorMode auth system-theme follow', () => {
  beforeEach(() => {
    window.localStorage.clear();
    document.documentElement.classList.remove('dark');
    document.documentElement.style.colorScheme = '';
  });

  afterEach(() => {
    cleanup();
    setThemeMode('system');
    vi.restoreAllMocks();
  });

  it('matches public auth routes and excludes authenticated routes', () => {
    expect(isSystemThemeAuthPath('/login')).toBe(true);
    expect(isSystemThemeAuthPath('/login/')).toBe(true);
    expect(isSystemThemeAuthPath('/login/mfa')).toBe(true);
    expect(isSystemThemeAuthPath('/signup/complete')).toBe(true);
    expect(isSystemThemeAuthPath('/teams/invites/tok_123')).toBe(true);
    expect(isSystemThemeAuthPath('/settings/email-change')).toBe(true);

    expect(isSystemThemeAuthPath('/')).toBe(false);
    expect(isSystemThemeAuthPath('/notifications')).toBe(false);
    expect(isSystemThemeAuthPath('/device')).toBe(false);
    expect(isSystemThemeAuthPath('/settings')).toBe(false);
    expect(isSystemThemeAuthPath('/signup')).toBe(false);
    expect(isSystemThemeAuthPath('/signup/other')).toBe(false);
    expect(isSystemThemeAuthPath('/login/unknown')).toBe(false);
    expect(isSystemThemeAuthPath('/login/mfa/extra')).toBe(false);
    expect(isSystemThemeAuthPath('/teams/invites/')).toBe(false);
    expect(isSystemThemeAuthPath('/teams/invites/tok_123/extra')).toBe(false);
    expect(isSystemThemeAuthPath('/settings/email-change/extra')).toBe(false);
  });

  it('follows the OS theme while an auth route is mounted and restores the stored theme on unmount', () => {
    mockMatchMedia(false);
    initThemeMode(false);
    setThemeMode('dark');
    expect(document.documentElement.classList.contains('dark')).toBe(true);

    const { getByTestId, unmount } = render(<AuthPageStub />);

    // Auth route forces system mode (light OS) despite stored 'dark' preference.
    expect(getByTestId('theme-state').textContent).toBe('system:light');
    expect(document.documentElement.classList.contains('dark')).toBe(false);
    expect(document.documentElement.style.colorScheme).toBe('light');

    // Overlapping auth transition (e.g. /login -> /login/mfa) stays in system mode without flashing stored theme.
    const releaseNextRoute = acquireSystemThemeFollow();
    unmount();
    expect(document.documentElement.classList.contains('dark')).toBe(false);

    // Leaving the last auth route restores the stored dark preference synchronously.
    releaseNextRoute();
    expect(document.documentElement.classList.contains('dark')).toBe(true);
    expect(document.documentElement.style.colorScheme).toBe('dark');
  });
});
