import cjkFontsStylesheetUrl from '@memoh/ui/fonts-cjk.css?url';
import { create } from 'zustand';
import * as enUsCatalogModule from '#paraglide/catalogs/en-US';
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
  /** Optional subscription fired whenever the external catalog store updates outside ensurePortalLocaleLoaded. */
  readonly subscribe?: (listener: () => void) => () => void;
}

export type PortalMessages = typeof RawMessages;

type MessageFunction = (inputs?: Record<string, unknown>) => string;
type LocaleCatalogModule = Readonly<Record<string, MessageFunction>>;
type MessageCallOptions = { readonly locale?: Locale };

const STORAGE_KEY = 'memoh:locale';
export const LOGIN_LOCALE_OVERRIDE_KEY = 'memoh:login-locale-override';

const ZH_FONT_LOCALES: ReadonlySet<Locale> = new Set(['zh-CN']);
const CJK_FONT_LINK_ATTR = 'data-memoh-cjk-fonts';
const LOCALE_RETRY_DELAYS_MS: readonly number[] = [300, 1500];

function extractMessageFunctions(mod: unknown): LocaleCatalogModule {
  if (typeof mod !== 'object' || mod === null) {
    throw new Error('Locale catalog module is empty or invalid');
  }
  const catalog: Record<string, MessageFunction> = {};
  let count = 0;
  for (const [key, value] of Object.entries(mod)) {
    if (typeof value === 'function') {
      catalog[key] = value as MessageFunction;
      count += 1;
    }
  }
  if (count === 0) {
    throw new Error('Locale catalog module exported no message functions');
  }
  return catalog;
}

const BASE_FALLBACK_CATALOG = extractMessageFunctions(enUsCatalogModule);

const DYNAMIC_LOCALE_LOADERS: Readonly<Partial<Record<Locale, () => Promise<Record<string, unknown>>>>> = {
  'zh-CN': () => import('#paraglide/catalogs/zh-CN'),
  'ja-JP': () => import('#paraglide/catalogs/ja-JP'),
};

const loadedCatalogs = new Map<Locale, LocaleCatalogModule>([['en-US', BASE_FALLBACK_CATALOG]]);
const inflightCatalogLoads = new Map<Locale, Promise<LocaleCatalogModule>>();
const externalLocaleLoaders = new Set<PortalLocaleLoader>();
let cjkFontsLoaded = false;
let cjkFontsPromise: Promise<void> | null = null;
let localeSwitchSeq = 0;
let localeRetryTimer: number | null = null;
let localeRetryGeneration = 0;
let pendingRetryTarget: Locale | null = null;
let messageProxyCacheVersion = 0;
const messageProxyCache = new Map<Locale, PortalMessages>();

function bumpCatalogVersion(): void {
  useLocaleStore.setState((state) => {
    const nextVersion = state.catalogVersion + 1;
    messageProxyCacheVersion = nextVersion;
    messageProxyCache.clear();
    return { catalogVersion: nextVersion };
  });
}

function cancelPendingLocaleRetry(): void {
  localeRetryGeneration += 1;
  pendingRetryTarget = null;
  if (localeRetryTimer !== null && typeof window !== 'undefined') {
    window.clearTimeout(localeRetryTimer);
    localeRetryTimer = null;
  }
}

/** Cancels any scheduled background locale retry timer (for example on runtime coordinator unmount). */
export function cancelPendingPortalLocaleRetry(): void {
  cancelPendingLocaleRetry();
}

/**
 * Registers an external host locale loader that `ensurePortalLocaleLoaded` and `setPortalLocale`
 * await before committing an active locale switch. Returns an unregister callback.
 */
export function registerPortalLocaleLoader(loader: PortalLocaleLoader): () => void {
  externalLocaleLoaders.add(loader);
  const unsubscribe = loader.subscribe?.(() => {
    bumpCatalogVersion();
  });
  return () => {
    externalLocaleLoaders.delete(loader);
    unsubscribe?.();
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

function needsSimplifiedChineseFonts(locale: Locale): boolean {
  return ZH_FONT_LOCALES.has(locale);
}

function loadCjkFonts(): Promise<void> {
  if (typeof document === 'undefined' || !document.head || !cjkFontsStylesheetUrl) {
    return Promise.resolve();
  }

  const existing = document.head.querySelector(`link[${CJK_FONT_LINK_ATTR}="loaded"]`);
  if (existing) {
    cjkFontsLoaded = true;
    return Promise.resolve();
  }

  // Mount the optional stylesheet via a plain <link> tag instead of dynamic import() so a CDN or CSP
  // failure never dispatches vite:preloadError or triggers a full-page chunk-reload loop.
  let settled = false;
  let promise: Promise<void> | null = null;

  promise = new Promise<void>((resolve) => {
    const link = document.createElement('link');
    link.rel = 'stylesheet';
    link.href = cjkFontsStylesheetUrl;
    link.setAttribute(CJK_FONT_LINK_ATTR, 'loading');

    const cleanup = () => {
      settled = true;
      link.removeEventListener('load', onLoad);
      link.removeEventListener('error', onError);
      if (cjkFontsPromise === promise) {
        cjkFontsPromise = null;
      }
    };

    const onLoad = () => {
      cleanup();
      link.setAttribute(CJK_FONT_LINK_ATTR, 'loaded');
      cjkFontsLoaded = true;
      resolve();
    };

    const onError = () => {
      cleanup();
      link.remove();
      resolve();
    };

    link.addEventListener('load', onLoad, { once: true });
    link.addEventListener('error', onError, { once: true });
    document.head.append(link);
  });

  if (!settled) {
    cjkFontsPromise = promise;
  }
  return promise;
}

function ensureCjkFontsLoaded(): Promise<void> {
  if (cjkFontsLoaded) {
    return Promise.resolve();
  }
  if (typeof document === 'undefined' || !document.head) {
    return Promise.resolve();
  }
  if (cjkFontsPromise) {
    return cjkFontsPromise;
  }
  return loadCjkFonts();
}

function loadLocaleCatalog(locale: Locale): Promise<LocaleCatalogModule> {
  const cached = loadedCatalogs.get(locale);
  if (cached) {
    return Promise.resolve(cached);
  }
  const loader = DYNAMIC_LOCALE_LOADERS[locale];
  if (!loader) {
    return Promise.resolve(BASE_FALLBACK_CATALOG);
  }
  const existing = inflightCatalogLoads.get(locale);
  if (existing) {
    return existing;
  }
  const loadPromise = loader()
    .then((mod) => {
      const catalog = extractMessageFunctions(mod);
      loadedCatalogs.set(locale, catalog);
      inflightCatalogLoads.delete(locale);
      bumpCatalogVersion();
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
  for (const loader of externalLocaleLoaders) {
    if (!loader.isLoaded || !loader.isLoaded(normalized)) {
      return false;
    }
  }
  return true;
}

export interface EnsurePortalLocaleOptions {
  /** Whether to kick off best-effort CJK webfont loading. Set false during pre-mount bootstrap before boot guards clear. */
  readonly loadFonts?: boolean;
}

export async function ensurePortalLocaleLoaded(locale: Locale, options?: EnsurePortalLocaleOptions): Promise<void> {
  const normalized = normalizeLocale(locale);
  if (options?.loadFonts !== false && needsSimplifiedChineseFonts(normalized)) {
    void ensureCjkFontsLoaded();
  }
  const tasks: Promise<unknown>[] = [loadLocaleCatalog(normalized)];
  const externalTasks: { readonly loader: PortalLocaleLoader; readonly promise: Promise<void> }[] = [];
  for (const loader of externalLocaleLoaders) {
    if (!loader.isLoaded || !loader.isLoaded(normalized)) {
      externalTasks.push({ loader, promise: loader.load(normalized) });
    }
  }
  const results = await Promise.allSettled([...tasks, ...externalTasks.map((item) => item.promise)]);
  const externalResults = results.slice(tasks.length);
  if (externalTasks.some((item, index) => !item.loader.subscribe && externalResults[index]?.status === 'fulfilled')) {
    bumpCatalogVersion();
  }
  const firstRejected = results.find((result): result is PromiseRejectedResult => result.status === 'rejected');
  if (firstRejected) {
    throw firstRejected.reason;
  }
}

function scheduleLocaleRetry(target: Locale, attempt: number, generation: number): void {
  if (typeof window === 'undefined') return;
  if (generation !== localeRetryGeneration || getActiveLocale() !== target) return;
  const delay = LOCALE_RETRY_DELAYS_MS[attempt];
  if (delay === undefined) return;
  if (localeRetryTimer !== null) {
    window.clearTimeout(localeRetryTimer);
  }
  pendingRetryTarget = target;
  localeRetryTimer = window.setTimeout(() => {
    localeRetryTimer = null;
    pendingRetryTarget = null;
    if (generation !== localeRetryGeneration || getActiveLocale() !== target) return;
    ensureActiveLocaleWithRetry(target, attempt + 1, generation);
  }, delay);
}

function scheduleStoredLocaleRetry(target: Locale, expectedSeq: number, attempt: number, generation: number): void {
  if (typeof window === 'undefined') return;
  if (
    generation !== localeRetryGeneration ||
    localeSwitchSeq !== expectedSeq ||
    readStoredLocale() !== target ||
    getActiveLocale() === target
  ) {
    return;
  }
  const delay = LOCALE_RETRY_DELAYS_MS[attempt];
  if (delay === undefined) return;
  if (localeRetryTimer !== null) {
    window.clearTimeout(localeRetryTimer);
  }
  pendingRetryTarget = target;
  localeRetryTimer = window.setTimeout(() => {
    localeRetryTimer = null;
    pendingRetryTarget = null;
    if (
      generation !== localeRetryGeneration ||
      localeSwitchSeq !== expectedSeq ||
      readStoredLocale() !== target ||
      getActiveLocale() === target
    ) {
      return;
    }
    void ensurePortalLocaleLoaded(target)
      .then(() => {
        if (generation !== localeRetryGeneration || localeSwitchSeq !== expectedSeq || readStoredLocale() !== target) {
          return;
        }
        commitActiveLocale(target);
      })
      .catch(() => {
        scheduleStoredLocaleRetry(target, expectedSeq, attempt + 1, generation);
      });
  }, delay);
}

function ensureActiveLocaleWithRetry(target: Locale, attempt = 0, generation?: number): void {
  let activeGeneration = generation;
  if (activeGeneration === undefined) {
    cancelPendingLocaleRetry();
    activeGeneration = localeRetryGeneration;
  }
  if (isPortalLocaleLoaded(target)) {
    if (needsSimplifiedChineseFonts(target)) {
      void ensureCjkFontsLoaded();
    }
    return;
  }
  void ensurePortalLocaleLoaded(target).catch(() => {
    scheduleLocaleRetry(target, attempt, activeGeneration);
  });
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

function readStoredLocale(): Locale | null {
  if (typeof window === 'undefined') return null;
  try {
    return normalizeLocaleTag(window.localStorage.getItem(STORAGE_KEY));
  } catch {
    // Ignore storage restrictions in private browsing mode.
    return null;
  }
}

function readInitialLocale(): Locale {
  return readStoredLocale() ?? normalizeLocale(typeof navigator !== 'undefined' ? navigator.language : 'en-US');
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
  cancelPendingLocaleRetry();
  if (isPortalLocaleLoaded(normalized)) {
    if (needsSimplifiedChineseFonts(normalized)) {
      void ensureCjkFontsLoaded();
    }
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
  if (localeRetryTimer !== null && pendingRetryTarget === initial) {
    if (needsSimplifiedChineseFonts(initial)) {
      void ensureCjkFontsLoaded();
    }
    return initial;
  }
  ensureActiveLocaleWithRetry(initial);
  return initial;
}

/**
 * Re-synchronizes active locale state and retries any unloaded dynamic locale catalog
 * (e.g. after bfcache restore or an interrupted navigation fetch).
 */
export function syncPortalLocale(): Locale {
  const active = getActiveLocale();
  const stored = readStoredLocale();
  if (stored && stored !== active) {
    const expectedSeq = localeSwitchSeq + 1;
    void setPortalLocale(stored).catch(() => {
      if (localeSwitchSeq !== expectedSeq) return;
      if (readStoredLocale() !== stored || getActiveLocale() === stored) return;
      scheduleStoredLocaleRetry(stored, expectedSeq, 0, localeRetryGeneration);
    });
    return getActiveLocale();
  }
  applyLocaleRuntime(active);
  ensureActiveLocaleWithRetry(active);
  return active;
}

export async function preloadPortalLocale(locale?: Locale): Promise<void> {
  if (locale !== undefined) {
    await ensurePortalLocaleLoaded(normalizeLocale(locale), { loadFonts: false });
    return;
  }
  const initial = readInitialLocale();
  if (useLocaleStore.getState().locale !== initial) {
    useLocaleStore.setState({ locale: initial });
  }
  applyLocaleRuntime(initial);
  await ensurePortalLocaleLoaded(initial, { loadFonts: false });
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

function resolveCatalog(targetLocale: Locale): LocaleCatalogModule {
  return (
    loadedCatalogs.get(targetLocale) ??
    loadedCatalogs.get(getActiveLocale()) ??
    loadedCatalogs.get('en-US') ??
    BASE_FALLBACK_CATALOG
  );
}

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
      const fn = catalog[key];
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
      return Object.hasOwn(catalog, prop);
    },
    ownKeys() {
      const catalog = resolveCatalog(pinnedLocale ?? getActiveLocale());
      return Object.keys(catalog);
    },
    getOwnPropertyDescriptor(_proxyTarget, prop) {
      if (typeof prop !== 'string') return undefined;
      const catalog = resolveCatalog(pinnedLocale ?? getActiveLocale());
      if (!Object.hasOwn(catalog, prop)) {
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

function getVersionedMessages(locale: Locale, catalogVersion: number): PortalMessages {
  const normalized = normalizeLocale(locale);
  if (messageProxyCacheVersion !== catalogVersion) {
    messageProxyCacheVersion = catalogVersion;
    messageProxyCache.clear();
  }
  const cached = messageProxyCache.get(normalized);
  if (cached) {
    return cached;
  }
  const proxy = createLocaleMessagesProxy(normalized);
  messageProxyCache.set(normalized, proxy);
  return proxy;
}

export function getMessages(locale: Locale = getActiveLocale()): PortalMessages {
  return getVersionedMessages(locale, useLocaleStore.getState().catalogVersion);
}

export function useMessages(): PortalMessages {
  const locale = useLocaleStore((state) => state.locale);
  const catalogVersion = useLocaleStore((state) => state.catalogVersion);
  return getVersionedMessages(locale, catalogVersion);
}
