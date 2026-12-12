import { create } from 'zustand';
import { m as rawMessages } from '#paraglide/messages';
import { setLocale as setParaglideLocale } from '#paraglide/runtime';
import localeManifest from './manifest.json';

export type Locale = 'en-US' | 'zh-CN' | 'ja-JP';

export interface LocaleDescriptor {
  readonly code: Locale;
  readonly label: string;
  readonly shortLabel: string;
}

export type PortalMessages = typeof rawMessages;

const STORAGE_KEY = 'memoh:locale';

export const SUPPORTED_LOCALES: readonly LocaleDescriptor[] = localeManifest.map((item) => ({
  code: normalizeLocale(item.code),
  label: item.label,
  shortLabel: item.shortLabel,
}));

export function normalizeLocale(raw: string | null | undefined): Locale {
  const lower = (raw ?? '').trim().toLowerCase();
  if (lower.startsWith('zh')) return 'zh-CN';
  if (lower.startsWith('ja')) return 'ja-JP';
  if (lower.startsWith('en')) return 'en-US';
  return 'en-US';
}

function readInitialLocale(): Locale {
  if (typeof window === 'undefined') return 'en-US';
  try {
    const stored = window.localStorage.getItem(STORAGE_KEY);
    if (stored) return normalizeLocale(stored);
  } catch {
    // Ignore storage restrictions in private browsing mode.
  }
  return normalizeLocale(typeof navigator !== 'undefined' ? navigator.language : 'en-US');
}

function persistLocale(locale: Locale): void {
  if (typeof window === 'undefined') return;
  try {
    window.localStorage.setItem(STORAGE_KEY, locale);
  } catch {
    // Ignore storage restrictions in private browsing mode.
  }
}

function applyLocaleRuntime(locale: Locale): void {
  if (typeof document !== 'undefined') {
    document.documentElement.lang = locale;
  }
  void setParaglideLocale(locale, { reload: false });
}

interface LocaleStoreState {
  readonly locale: Locale;
  readonly setLocale: (next: Locale) => void;
}

export const useLocaleStore = create<LocaleStoreState>((set) => ({
  locale: readInitialLocale(),
  setLocale: (next) => {
    const normalized = normalizeLocale(next);
    persistLocale(normalized);
    applyLocaleRuntime(normalized);
    set({ locale: normalized });
  },
}));

export function initLocale(): Locale {
  const initial = readInitialLocale();
  if (useLocaleStore.getState().locale !== initial) {
    useLocaleStore.setState({ locale: initial });
  }
  applyLocaleRuntime(initial);
  return initial;
}

export function getActiveLocale(): Locale {
  return useLocaleStore.getState().locale;
}

export function setActiveLocale(next: Locale): void {
  useLocaleStore.getState().setLocale(next);
}

export function useLocale(): {
  readonly locale: Locale;
  readonly setLocale: (next: Locale) => void;
} {
  const locale = useLocaleStore((state) => state.locale);
  const setLocale = useLocaleStore((state) => state.setLocale);
  return { locale, setLocale };
}

type MessageCallOptions = { readonly locale?: Locale };

const rawMessagesSnapshot: PortalMessages = { ...rawMessages };
const messageProxyCache = new Map<Locale, PortalMessages>();

function createLocaleMessagesProxy(locale: Locale): PortalMessages {
  const boundCache = new Map<PropertyKey, unknown>();
  return new Proxy(rawMessagesSnapshot, {
    get(target, prop, receiver) {
      const cached = boundCache.get(prop);
      if (cached !== undefined) {
        return cached;
      }
      const value: unknown = Reflect.get(target, prop, receiver);
      if (typeof value !== 'function') {
        return value;
      }
      const bound = (inputs?: unknown, options?: MessageCallOptions): unknown =>
        Reflect.apply(value, target, [inputs, options?.locale ? options : { ...options, locale }]);
      boundCache.set(prop, bound);
      return bound;
    },
  });
}

export function getMessages(locale: Locale = getActiveLocale()): PortalMessages {
  const normalized = normalizeLocale(locale);
  const cached = messageProxyCache.get(normalized);
  if (cached) {
    return cached;
  }
  const proxy = createLocaleMessagesProxy(normalized);
  messageProxyCache.set(normalized, proxy);
  return proxy;
}

export function useMessages(): PortalMessages {
  const locale = useLocaleStore((state) => state.locale);
  return getMessages(locale);
}
