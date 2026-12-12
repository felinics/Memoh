import { create } from 'zustand';

export type ThemeMode = 'system' | 'light' | 'dark';

const STORAGE_KEY = 'memoh:theme-mode';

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
  readonly setMode: (next: ThemeMode) => void;
}

export const useThemeStore = create<ThemeStoreState>((set, get) => ({
  mode: readStoredMode(),
  systemDark: readSystemDark(),
  setMode(mode) {
    writeStoredMode(mode);
    const systemDark = readSystemDark();
    applyThemeToDom(mode, systemDark);
    if (get().mode !== mode || get().systemDark !== systemDark) {
      set({ mode, systemDark });
    }
  },
}));

let initialized = false;

export function setThemeMode(mode: ThemeMode): void {
  useThemeStore.getState().setMode(mode);
}

export function initThemeMode(): void {
  if (initialized) return;
  initialized = true;
  const mode = readStoredMode();
  const systemDark = readSystemDark();
  useThemeStore.setState({ mode, systemDark });
  applyThemeToDom(mode, systemDark);

  if (typeof window !== 'undefined' && typeof window.matchMedia === 'function') {
    const media = window.matchMedia('(prefers-color-scheme: dark)');
    media.addEventListener('change', (event) => {
      const nextSystemDark = event.matches;
      const currentMode = useThemeStore.getState().mode;
      useThemeStore.setState({ systemDark: nextSystemDark });
      if (currentMode === 'system') {
        applyThemeToDom('system', nextSystemDark);
      }
    });
  }
}

export function useThemeMode(): { readonly mode: ThemeMode; readonly setMode: (next: ThemeMode) => void } {
  const mode = useThemeStore((state) => state.mode);
  useThemeStore((state) => (state.mode === 'system' ? state.systemDark : false));
  const setMode = useThemeStore((state) => state.setMode);
  return { mode, setMode };
}
