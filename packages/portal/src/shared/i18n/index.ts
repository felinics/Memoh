import { create } from 'zustand';
import type { m as RawMessages } from '#paraglide/messages';
import { setLocale as setParaglideLocale } from '#paraglide/runtime';
import localeManifest from './manifest.json';

export type Locale = 'en-US' | 'zh-CN' | 'ja-JP';
export type SupportedLocale = Locale;

export interface LocaleDescriptor {
  readonly code: Locale;
  readonly label: string;
  readonly shortLabel: string;
}

export interface PortalLocaleLoader {
  /** Loads an external host message catalog for the requested locale before active locale commits. */
  readonly load: (locale: Locale) => Promise<void>;
  /** Optional synchronous readiness check used to keep already-loaded locale switches synchronous. */
  readonly isLoaded?: (locale: Locale) => boolean;
}

export type PortalMessages = typeof RawMessages;

type MessageFunction = (inputs?: Record<string, unknown>) => string;
type LocaleCatalogModule = Readonly<Record<string, MessageFunction>>;
type MessageCallOptions = { readonly locale?: Locale };

const STORAGE_KEY = 'memoh:locale';
export const LOGIN_LOCALE_OVERRIDE_KEY = 'memoh:login-locale-override';

const CJK_LOCALES: ReadonlySet<Locale> = new Set(['zh-CN', 'ja-JP']);

const LOCALE_LOADERS: Readonly<Record<Locale, () => Promise<Record<string, unknown>>>> = {
  'en-US': () => import('#paraglide/catalogs/en-US'),
  'zh-CN': () => import('#paraglide/catalogs/zh-CN'),
  'ja-JP': () => import('#paraglide/catalogs/ja-JP'),
};

const loadedCatalogs = new Map<Locale, LocaleCatalogModule>();
const inflightCatalogLoads = new Map<Locale, Promise<LocaleCatalogModule>>();
const externalLocaleLoaders = new Set<PortalLocaleLoader>();
let cjkFontsLoaded = false;
let cjkFontsPromise: Promise<void> | null = null;
let localeSwitchSeq = 0;

/**
 * Registers an external host locale loader that `ensurePortalLocaleLoaded` and `setPortalLocale`
 * await before committing an active locale switch. Returns an unregister callback.
 */
export function registerPortalLocaleLoader(loader: PortalLocaleLoader): () => void {
  externalLocaleLoaders.add(loader);
  return () => {
    externalLocaleLoaders.delete(loader);
  };
}

export const SUPPORTED_LOCALES: readonly LocaleDescriptor[] = localeManifest.map((item) => ({
  code: normalizeLocale(item.code),
  label: item.label,
  shortLabel: item.shortLabel,
}));

export function normalizeLocaleTag(raw: string | null | undefined): Locale | null {
  const lower = (raw ?? '').trim().toLowerCase();
  if (!lower) return null;
  if (lower.startsWith('zh')) return 'zh-CN';
  if (lower.startsWith('ja')) return 'ja-JP';
  if (lower.startsWith('en')) return 'en-US';
  return null;
}

export function normalizeLocale(raw: string | null | undefined): Locale {
  return normalizeLocaleTag(raw) ?? 'en-US';
}

function isCjkLocale(locale: Locale): boolean {
  return CJK_LOCALES.has(locale);
}

function ensureCjkFontsLoaded(): Promise<void> {
  if (cjkFontsLoaded || typeof document === 'undefined') {
    cjkFontsLoaded = true;
    return Promise.resolve();
  }
  if (cjkFontsPromise) {
    return cjkFontsPromise;
  }
  cjkFontsPromise = import('@memoh/ui/fonts-cjk.css').then(
    () => {
      cjkFontsLoaded = true;
      cjkFontsPromise = null;
    },
    () => {
      // Allow locale text switching to succeed with system CJK fonts if the optional webfont chunk fails.
      cjkFontsPromise = null;
    },
  );
  return cjkFontsPromise;
}

function extractMessageFunctions(mod: Record<string, unknown>): LocaleCatalogModule {
  const catalog: Record<string, MessageFunction> = {};
  for (const [key, value] of Object.entries(mod)) {
    if (typeof value === 'function') {
      catalog[key] = value as MessageFunction;
    }
  }
  return catalog;
}

function loadLocaleCatalog(locale: Locale): Promise<LocaleCatalogModule> {
  const cached = loadedCatalogs.get(locale);
  if (cached) {
    return Promise.resolve(cached);
  }
  const existing = inflightCatalogLoads.get(locale);
  if (existing) {
    return existing;
  }
  const loadPromise = LOCALE_LOADERS[locale]()
    .then((mod) => {
      const catalog = extractMessageFunctions(mod);
      loadedCatalogs.set(locale, catalog);
      inflightCatalogLoads.delete(locale);
      useLocaleStore.setState((state) => ({ catalogVersion: state.catalogVersion + 1 }));
      return catalog;
    })
    .catch((error: unknown) => {
      inflightCatalogLoads.delete(locale);
      throw error;
    });
  inflightCatalogLoads.set(locale, loadPromise);
  return loadPromise;
}

export function isPortalLocaleLoaded(locale: Locale): boolean {
  const normalized = normalizeLocale(locale);
  if (!loadedCatalogs.has(normalized)) {
    return false;
  }
  if (isCjkLocale(normalized) && !cjkFontsLoaded && typeof document !== 'undefined') {
    return false;
  }
  for (const loader of externalLocaleLoaders) {
    if (!loader.isLoaded || !loader.isLoaded(normalized)) {
      return false;
    }
  }
  return true;
}

export async function ensurePortalLocaleLoaded(locale: Locale): Promise<void> {
  const normalized = normalizeLocale(locale);
  const tasks: Promise<unknown>[] = [loadLocaleCatalog(normalized)];
  if (isCjkLocale(normalized)) {
    tasks.push(ensureCjkFontsLoaded());
  }
  const externalTasks: Promise<void>[] = [];
  for (const loader of externalLocaleLoaders) {
    if (!loader.isLoaded || !loader.isLoaded(normalized)) {
      externalTasks.push(loader.load(normalized));
    }
  }
  await Promise.all([...tasks, ...externalTasks]);
  if (externalTasks.length > 0) {
    useLocaleStore.setState((state) => ({ catalogVersion: state.catalogVersion + 1 }));
  }
}

export function markPreLoginLocaleOverride(locale: Locale): void {
  if (typeof window === 'undefined') return;
  try {
    window.sessionStorage.setItem(LOGIN_LOCALE_OVERRIDE_KEY, normalizeLocale(locale));
  } catch {
    // Ignore storage restrictions in private browsing mode.
  }
}

export function readPreLoginLocaleOverride(): Locale | null {
  if (typeof window === 'undefined') return null;
  try {
    return normalizeLocaleTag(window.sessionStorage.getItem(LOGIN_LOCALE_OVERRIDE_KEY));
  } catch {
    return null;
  }
}

export function clearPreLoginLocaleOverride(): void {
  if (typeof window === 'undefined') return;
  try {
    window.sessionStorage.removeItem(LOGIN_LOCALE_OVERRIDE_KEY);
  } catch {
    // Ignore storage restrictions in private browsing mode.
  }
}

export function consumePreLoginLocaleOverride(): Locale | null {
  const override = readPreLoginLocaleOverride();
  clearPreLoginLocaleOverride();
  return override;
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

function commitActiveLocale(normalized: Locale): void {
  persistLocale(normalized);
  applyLocaleRuntime(normalized);
  useLocaleStore.setState({ locale: normalized });
}

export function setPortalLocale(next: Locale): Promise<void> {
  const normalized = normalizeLocale(next);
  const seq = ++localeSwitchSeq;
  if (isPortalLocaleLoaded(normalized)) {
    commitActiveLocale(normalized);
    return Promise.resolve();
  }
  return ensurePortalLocaleLoaded(normalized).then(() => {
    if (seq !== localeSwitchSeq) return;
    commitActiveLocale(normalized);
  });
}

interface LocaleStoreState {
  readonly locale: Locale;
  readonly catalogVersion: number;
  readonly setLocale: (next: Locale) => void;
}

export const useLocaleStore = create<LocaleStoreState>(() => ({
  locale: readInitialLocale(),
  catalogVersion: 0,
  setLocale: (next) => {
    void setPortalLocale(next).catch(() => undefined);
  },
}));

export function initLocale(): Locale {
  const initial = readInitialLocale();
  if (useLocaleStore.getState().locale !== initial) {
    useLocaleStore.setState({ locale: initial });
  }
  applyLocaleRuntime(initial);
  if (!isPortalLocaleLoaded(initial)) {
    void ensurePortalLocaleLoaded(initial).catch(() => undefined);
  }
  return initial;
}

export async function preloadPortalLocale(locale?: Locale): Promise<void> {
  if (locale !== undefined) {
    await ensurePortalLocaleLoaded(normalizeLocale(locale));
    return;
  }
  const initial = readInitialLocale();
  if (useLocaleStore.getState().locale !== initial) {
    useLocaleStore.setState({ locale: initial });
  }
  applyLocaleRuntime(initial);
  await ensurePortalLocaleLoaded(initial);
}

export function getActiveLocale(): Locale {
  return useLocaleStore.getState().locale;
}

export function setActiveLocale(next: Locale): void {
  void setPortalLocale(next).catch(() => undefined);
}

export function useLocale(): {
  readonly locale: Locale;
  readonly setLocale: (next: Locale) => void;
} {
  const locale = useLocaleStore((state) => state.locale);
  const setLocale = useLocaleStore((state) => state.setLocale);
  return { locale, setLocale };
}

function resolveCatalog(targetLocale: Locale): LocaleCatalogModule | undefined {
  return (
    loadedCatalogs.get(targetLocale) ??
    loadedCatalogs.get(getActiveLocale()) ??
    loadedCatalogs.get('en-US') ??
    loadedCatalogs.values().next().value
  );
}

const messageProxyCache = new Map<Locale, PortalMessages>();

function createLocaleMessagesProxy(pinnedLocale: Locale | null): PortalMessages {
  const target = {} as PortalMessages;
  const boundCache = new Map<string, MessageFunction>();

  function getBoundMessage(key: string): MessageFunction {
    const cached = boundCache.get(key);
    if (cached) {
      return cached;
    }
    const bound = (inputs?: Record<string, unknown>, options?: MessageCallOptions): string => {
      const effectiveLocale = options?.locale ? normalizeLocale(options.locale) : (pinnedLocale ?? getActiveLocale());
      const catalog = resolveCatalog(effectiveLocale);
      const fn = catalog?.[key];
      if (typeof fn === 'function') {
        return fn(inputs ?? {});
      }
      return key;
    };
    boundCache.set(key, bound);
    return bound;
  }

  return new Proxy(target, {
    get(proxyTarget, prop, receiver) {
      if (typeof prop !== 'string' || prop === 'then' || prop in Object.prototype) {
        return Reflect.get(proxyTarget, prop, receiver);
      }
      return getBoundMessage(prop);
    },
    has(_proxyTarget, prop) {
      if (typeof prop !== 'string') return false;
      const catalog = resolveCatalog(pinnedLocale ?? getActiveLocale());
      return Boolean(catalog && Object.hasOwn(catalog, prop));
    },
    ownKeys() {
      const catalog = resolveCatalog(pinnedLocale ?? getActiveLocale());
      return catalog ? Object.keys(catalog) : [];
    },
    getOwnPropertyDescriptor(_proxyTarget, prop) {
      if (typeof prop !== 'string') return undefined;
      const catalog = resolveCatalog(pinnedLocale ?? getActiveLocale());
      if (!catalog || !Object.hasOwn(catalog, prop)) {
        return undefined;
      }
      return {
        configurable: true,
        enumerable: true,
        value: getBoundMessage(prop),
      };
    },
  });
}

/** Live typed message facade backed by the active dynamically loaded locale catalog. */
export const m: PortalMessages = createLocaleMessagesProxy(null);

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
  // Subscribe to catalogVersion so components re-render if a locale bundle loads asynchronously.
  useLocaleStore((state) => state.catalogVersion);
  return getMessages(locale);
}
