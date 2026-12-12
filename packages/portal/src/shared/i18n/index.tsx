import { createContext, useCallback, useContext, useEffect, useMemo, useState, type ReactNode } from 'react';
import enUS from './locales/en-US.json';
import jaJP from './locales/ja-JP.json';
import localeManifest from './locales/manifest.json';
import zhCN from './locales/zh-CN.json';
import type { Locale, LocaleDescriptor, PortalMessages } from './types';

export type { Locale, LocaleDescriptor, PortalMessages };

const STORAGE_KEY = 'memoh:locale';

export const SUPPORTED_LOCALES: readonly LocaleDescriptor[] = localeManifest.map((item) => ({
  code: normalizeLocale(item.code),
  label: item.label,
  shortLabel: item.shortLabel,
}));

const MESSAGE_BUNDLES: Readonly<Record<Locale, PortalMessages>> = {
  'zh-CN': zhCN,
  'en-US': enUS,
  'ja-JP': jaJP,
};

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

interface I18nContextValue {
  readonly locale: Locale;
  readonly setLocale: (next: Locale) => void;
  readonly m: PortalMessages;
}

const I18nContext = createContext<I18nContextValue>({
  locale: 'en-US',
  setLocale: () => {},
  m: MESSAGE_BUNDLES['en-US'],
});

export function I18nProvider({ children }: { readonly children: ReactNode }) {
  const [locale, setLocaleState] = useState<Locale>(readInitialLocale);

  useEffect(() => {
    document.documentElement.lang = locale;
  }, [locale]);

  const setLocale = useCallback((next: Locale) => {
    setLocaleState(next);
    try {
      window.localStorage.setItem(STORAGE_KEY, next);
    } catch {
      // Ignore storage restrictions in private browsing mode.
    }
  }, []);

  const contextValue = useMemo<I18nContextValue>(
    () => ({ locale, setLocale, m: MESSAGE_BUNDLES[locale] }),
    [locale, setLocale],
  );

  return <I18nContext.Provider value={contextValue}>{children}</I18nContext.Provider>;
}

export function useI18n(): I18nContextValue {
  return useContext(I18nContext);
}
