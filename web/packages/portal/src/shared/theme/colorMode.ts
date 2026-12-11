import { useCallback, useSyncExternalStore } from 'react';

export type ThemeMode = 'system' | 'light' | 'dark';

const STORAGE_KEY = 'memoh:theme-mode';
const listeners = new Set<() => void>();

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

let currentMode: ThemeMode = readStoredMode();
let initialized = false;

function resolveDark(mode: ThemeMode): boolean {
  if (mode === 'dark') return true;
  if (mode === 'light') return false;
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') return false;
  return window.matchMedia('(prefers-color-scheme: dark)').matches;
}

function applyThemeToDom(mode: ThemeMode): void {
  if (typeof document === 'undefined') return;
  const dark = resolveDark(mode);
  document.documentElement.classList.toggle('dark', dark);
  document.documentElement.style.colorScheme = dark ? 'dark' : 'light';
}

export function setThemeMode(mode: ThemeMode): void {
  currentMode = mode;
  try {
    window.localStorage.setItem(STORAGE_KEY, mode);
  } catch {
    // Ignore storage restrictions in private browsing mode.
  }
  applyThemeToDom(mode);
  for (const listener of listeners) {
    listener();
  }
}

export function initThemeMode(): void {
  if (initialized) return;
  initialized = true;
  currentMode = readStoredMode();
  applyThemeToDom(currentMode);
  if (typeof window !== 'undefined' && typeof window.matchMedia === 'function') {
    const media = window.matchMedia('(prefers-color-scheme: dark)');
    media.addEventListener('change', () => {
      if (currentMode === 'system') {
        applyThemeToDom('system');
        for (const listener of listeners) {
          listener();
        }
      }
    });
  }
}

function subscribe(callback: () => void): () => void {
  listeners.add(callback);
  return () => {
    listeners.delete(callback);
  };
}

export function useThemeMode(): { readonly mode: ThemeMode; readonly setMode: (next: ThemeMode) => void } {
  const mode = useSyncExternalStore<ThemeMode>(
    subscribe,
    () => currentMode,
    () => 'system',
  );
  const setMode = useCallback((next: ThemeMode) => setThemeMode(next), []);
  return { mode, setMode };
}
