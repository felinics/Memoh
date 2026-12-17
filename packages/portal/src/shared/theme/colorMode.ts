import { useLayoutEffect } from 'react';
import { create } from 'zustand';

export type ThemeMode = 'system' | 'light' | 'dark';

const STORAGE_KEY = 'memoh:theme-mode';
const SYSTEM_THEME_AUTH_PATH_RE =
  /^\/(?:login(?:\/mfa)?|signup\/complete|teams\/invites\/[^/]+|settings\/email-change)\/?$/;

export function isSystemThemeAuthPath(pathname: string): boolean {
  return SYSTEM_THEME_AUTH_PATH_RE.test(pathname);
}

function readStoredMode(): ThemeMode {
  if (typeof window === 'undefined') return 'system';
  try {
    const raw = window.localStorage.getItem(STORAGE_KEY);
    if (raw === 'light' || raw === 'dark' || raw === 'system') {
      return raw;
    }
  } catch {
    // Ignore storage restrictions in private browsing mode.
  }
  return 'system';
}

function writeStoredMode(mode: ThemeMode): void {
  if (typeof window === 'undefined') return;
  try {
    window.localStorage.setItem(STORAGE_KEY, mode);
  } catch {
    // Ignore storage restrictions in private browsing mode.
  }
}

function readSystemDark(): boolean {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return false;
  return window.matchMedia('(prefers-color-scheme: dark)').matches;
}

function resolveDark(mode: ThemeMode, systemDark: boolean): boolean {
  if (mode === 'dark') return true;
  if (mode === 'light') return false;
  return systemDark;
}

function applyThemeToDom(mode: ThemeMode, systemDark: boolean): void {
  if (typeof document === 'undefined') return;
  const dark = resolveDark(mode, systemDark);
  document.documentElement.classList.toggle('dark', dark);
  document.documentElement.style.colorScheme = dark ? 'dark' : 'light';
}

export interface ThemeStoreState {
  readonly mode: ThemeMode;
  readonly systemDark: boolean;
  readonly followSystemOnly: boolean;
  readonly setMode: (next: ThemeMode) => void;
}

let initialized = false;
let bootSystemOnly = false;
let systemThemeHoldCount = 0;

function computeFollowSystemOnly(): boolean {
  return systemThemeHoldCount > 0 || bootSystemOnly;
}

function syncThemeToDom(): void {
  const followSystemOnly = computeFollowSystemOnly();
  const state = useThemeStore.getState();
  const systemDark = readSystemDark();
  const effectiveMode: ThemeMode = followSystemOnly ? 'system' : state.mode;
  applyThemeToDom(effectiveMode, systemDark);
  if (state.followSystemOnly !== followSystemOnly || state.systemDark !== systemDark) {
    useThemeStore.setState({ followSystemOnly, systemDark });
  }
}

export const useThemeStore = create<ThemeStoreState>((set, get) => ({
  mode: readStoredMode(),
  systemDark: readSystemDark(),
  followSystemOnly: false,
  setMode(mode) {
    writeStoredMode(mode);
    if (systemThemeHoldCount === 0) {
      bootSystemOnly = false;
    }
    const followSystemOnly = computeFollowSystemOnly();
    const systemDark = readSystemDark();
    applyThemeToDom(followSystemOnly ? 'system' : mode, systemDark);
    if (get().mode !== mode || get().systemDark !== systemDark || get().followSystemOnly !== followSystemOnly) {
      set({ mode, systemDark, followSystemOnly });
    }
  },
}));

export function setThemeMode(mode: ThemeMode): void {
  useThemeStore.getState().setMode(mode);
}

/**
 * Acquires a ref-counted hold forcing the document to follow the OS color scheme
 * while an auth page is mounted, restoring the stored preference on release.
 */
export function acquireSystemThemeFollow(): () => void {
  bootSystemOnly = false;
  systemThemeHoldCount += 1;
  syncThemeToDom();
  let released = false;
  return () => {
    if (released) return;
    released = true;
    systemThemeHoldCount = Math.max(0, systemThemeHoldCount - 1);
    syncThemeToDom();
  };
}

/**
 * Forces the document theme to follow the OS color scheme for the lifetime of an auth page,
 * switching synchronously before paint to avoid flashes when entering or leaving auth routes.
 */
export function useSystemThemeFollow(): void {
  useLayoutEffect(() => acquireSystemThemeFollow(), []);
}

export function initThemeMode(systemOnly?: boolean): void {
  if (initialized) {
    if (typeof systemOnly === 'boolean') {
      bootSystemOnly = systemOnly;
      syncThemeToDom();
    }
    return;
  }
  initialized = true;
  bootSystemOnly = systemOnly ?? (typeof window !== 'undefined' && isSystemThemeAuthPath(window.location.pathname));
  const mode = readStoredMode();
  const systemDark = readSystemDark();
  const followSystemOnly = computeFollowSystemOnly();
  useThemeStore.setState({ mode, systemDark, followSystemOnly });
  applyThemeToDom(followSystemOnly ? 'system' : mode, systemDark);

  if (typeof window !== 'undefined' && typeof window.matchMedia === 'function') {
    const media = window.matchMedia('(prefers-color-scheme: dark)');
    media.addEventListener('change', (event) => {
      const nextSystemDark = event.matches;
      const { mode: currentMode, followSystemOnly: currentFollow } = useThemeStore.getState();
      useThemeStore.setState({ systemDark: nextSystemDark });
      if (currentFollow || currentMode === 'system') {
        applyThemeToDom('system', nextSystemDark);
      }
    });
  }
}

export function useThemeMode(): {
  readonly mode: ThemeMode;
  readonly resolvedDark: boolean;
  readonly setMode: (next: ThemeMode) => void;
} {
  const storedMode = useThemeStore((state) => state.mode);
  const followSystemOnly = useThemeStore((state) => state.followSystemOnly);
  const systemDark = useThemeStore((state) => state.systemDark);
  const setMode = useThemeStore((state) => state.setMode);
  const mode: ThemeMode = followSystemOnly ? 'system' : storedMode;
  const resolvedDark = resolveDark(mode, systemDark);
  return { mode, resolvedDark, setMode };
}
