import { TransportProvider, createReactRootErrorHandlers, installChunkReloadHandler } from '@memoh/api-sdk';
import { TooltipProvider, UiLabelsProvider } from '@memoh/ui';
import { QueryClientProvider, type QueryClient } from '@tanstack/react-query';
import { StrictMode, useEffect, useState, type ReactNode } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { StepUpProvider } from '#features/auth/StepUpProvider';
import { PortalErrorProvider } from '#shared/api/errorContext';
import { portalErrorTracker } from '#shared/api/errorTracking';
import type { PortalErrorCodeResolver } from '#shared/api/errors';
import { PortalNotificationProvider } from '#shared/api/notificationContext';
import type { NotificationCategoryLabelResolver, NotificationChannelLabelResolver } from '#shared/api/notifications';
import { PortalScopeProvider } from '#shared/api/scopeContext';
import type { ScopeDomainLabelResolver, ScopeLabelResolver } from '#shared/api/scopes';
import { portalTransport } from '#shared/api/transport';
import { PortalLifecycleContext, type PortalLifecycleHandlers } from '#shared/auth/lifecycleContext';
import { PortalSiteFeatureProvider, type SiteFeatureLabelResolver } from '#shared/auth/siteFeatureContext';
import type { CaptchaAdapterRegistry } from '#shared/captcha';
import { MemohToaster } from '#shared/feedback/MemohToaster';
import { initLocale, useLocale, useMessages } from '#shared/i18n';
import { initThemeMode } from '#shared/theme/colorMode';
import { PortalCaptchaProvider } from './PortalCaptchaProvider';
import { PortalRuntimeSync } from './PortalRuntimeSync';
import { createPortalQueryClient } from './queryClient';

let uninstallChunkReloadHandler: (() => void) | null = null;

/**
 * Installs the single guarded `vite:preloadError` reload listener idempotently.
 * Call before preloading dynamic locale chunks so stale-asset errors during bootstrap trigger recovery.
 */
export function ensurePortalChunkReloadHandler(): void {
  uninstallChunkReloadHandler?.();
  uninstallChunkReloadHandler = installChunkReloadHandler();
}

function PortalUiLabelsProvider({ children }: { readonly children: ReactNode }) {
  const { locale } = useLocale();
  const m = useMessages();

  return (
    <UiLabelsProvider
      labels={{
        locale,
        copy: m.common_copy(),
        copied: m.common_copied(),
        close: m.common_close(),
        cancel: m.common_cancel(),
        confirm: m.common_confirm(),
        navigation: m.nav_navigation(),
        settings: m.nav_settings(),
        loading: m.common_loading(),
        previousPage: m.common_prev(),
        nextPage: m.common_next(),
        showSecret: m.common_showSecret(),
        hideSecret: m.common_hideSecret(),
        back: m.common_back(),
        clear: m.common_clear(),
        searchPlaceholder: m.common_searchPlaceholder(),
        emptySearch: m.common_emptySearch(),
      }}
    >
      {children}
    </UiLabelsProvider>
  );
}

export interface PortalProvidersProps {
  readonly children: ReactNode;
  readonly queryClient?: QueryClient;
  /** Optional host-domain error code resolver merged ahead of the OSS error catalog. */
  readonly resolveErrorCode?: PortalErrorCodeResolver;
  /** Optional host-domain notification category label resolver merged ahead of built-in OSS categories. */
  readonly resolveNotificationCategory?: NotificationCategoryLabelResolver;
  /** Optional host-domain notification channel label resolver merged ahead of built-in channels. */
  readonly resolveNotificationChannel?: NotificationChannelLabelResolver;
  /** Optional host-domain credential scope domain label resolver merged ahead of built-in OSS domains. */
  readonly resolveScopeDomain?: ScopeDomainLabelResolver;
  /** Optional host-domain credential scope label resolver merged ahead of built-in OSS scopes. */
  readonly resolveScopeLabel?: ScopeLabelResolver;
  /** Optional host-domain site feature label resolver merged ahead of built-in OSS features. */
  readonly resolveSiteFeature?: SiteFeatureLabelResolver;
  /** Optional host-provided captcha adapters keyed by wire provider identifier. */
  readonly captchaAdapters?: CaptchaAdapterRegistry;
  /** Optional navigation override when the default QueryClient redirects on 401; defaults to window.location.replace. */
  readonly onUnauthenticatedNavigate?: (loginUrl: string) => void;
  /** Optional host-defined public route prefixes exempt from 401 and cross-tab session-end redirects. */
  readonly extraPublicPathPrefixes?: readonly string[];
  /** Invoked when the active tenant changes via useSwitchTenant. */
  readonly onTenantChanged?: (tenantId: string, queryClient: QueryClient) => void;
  /** Invoked when the user signs out or the session expires (401). */
  readonly onLoggedOut?: (queryClient: QueryClient) => void;
}

interface PortalRuntimeConfig {
  readonly queryClient: QueryClient;
  readonly extraPublicPathPrefixes?: readonly string[];
  readonly onUnauthenticatedNavigate?: (loginUrl: string) => void;
  readonly onTenantChanged?: (tenantId: string, queryClient: QueryClient) => void;
  readonly onLoggedOut?: (queryClient: QueryClient) => void;
}

interface PortalRuntimeInitialConfig {
  readonly queryClient?: QueryClient;
  readonly extraPublicPathPrefixes?: readonly string[];
  readonly onUnauthenticatedNavigate?: (loginUrl: string) => void;
  readonly onTenantChanged?: (tenantId: string, queryClient: QueryClient) => void;
  readonly onLoggedOut?: (queryClient: QueryClient) => void;
}

interface PortalRuntimeBundle {
  readonly setConfig: (config: PortalRuntimeConfig) => void;
  readonly lifecycleHandlers: PortalLifecycleHandlers;
  readonly defaultQueryClient: QueryClient;
}

function createPortalRuntimeBundle(initial: PortalRuntimeInitialConfig): PortalRuntimeBundle {
  let currentConfig!: PortalRuntimeConfig;
  const defaultQueryClient = createPortalQueryClient({
    extraPublicPathPrefixes: () => currentConfig.extraPublicPathPrefixes,
    onUnauthenticated() {
      currentConfig.onLoggedOut?.(defaultQueryClient);
    },
    onUnauthenticatedNavigate(loginUrl) {
      if (currentConfig.onUnauthenticatedNavigate) {
        currentConfig.onUnauthenticatedNavigate(loginUrl);
      } else {
        window.location.replace(loginUrl);
      }
    },
  });
  currentConfig = {
    queryClient: initial.queryClient ?? defaultQueryClient,
    extraPublicPathPrefixes: initial.extraPublicPathPrefixes,
    onUnauthenticatedNavigate: initial.onUnauthenticatedNavigate,
    onTenantChanged: initial.onTenantChanged,
    onLoggedOut: initial.onLoggedOut,
  };
  const lifecycleHandlers: PortalLifecycleHandlers = {
    onTenantChanged(tenantId) {
      currentConfig.onTenantChanged?.(tenantId, currentConfig.queryClient);
    },
    onLoggedOut() {
      currentConfig.onLoggedOut?.(currentConfig.queryClient);
    },
  };
  return {
    setConfig(next) {
      currentConfig = next;
    },
    lifecycleHandlers,
    defaultQueryClient,
  };
}

export function PortalProviders({
  children,
  queryClient,
  resolveErrorCode,
  resolveNotificationCategory,
  resolveNotificationChannel,
  resolveScopeDomain,
  resolveScopeLabel,
  resolveSiteFeature,
  captchaAdapters,
  onUnauthenticatedNavigate,
  extraPublicPathPrefixes,
  onTenantChanged,
  onLoggedOut,
}: PortalProvidersProps) {
  const [runtime] = useState(() =>
    createPortalRuntimeBundle({
      queryClient,
      extraPublicPathPrefixes,
      onUnauthenticatedNavigate,
      onTenantChanged,
      onLoggedOut,
    }),
  );

  const resolvedQueryClient = queryClient ?? runtime.defaultQueryClient;

  useEffect(() => {
    runtime.setConfig({
      queryClient: resolvedQueryClient,
      extraPublicPathPrefixes,
      onUnauthenticatedNavigate,
      onTenantChanged,
      onLoggedOut,
    });
  }, [extraPublicPathPrefixes, onLoggedOut, onTenantChanged, onUnauthenticatedNavigate, resolvedQueryClient, runtime]);

  return (
    <TransportProvider transport={portalTransport}>
      <QueryClientProvider client={resolvedQueryClient}>
        <PortalErrorProvider resolveErrorCode={resolveErrorCode}>
          <PortalNotificationProvider
            resolveCategory={resolveNotificationCategory}
            resolveChannel={resolveNotificationChannel}
          >
            <PortalScopeProvider resolveScopeDomain={resolveScopeDomain} resolveScopeLabel={resolveScopeLabel}>
              <PortalSiteFeatureProvider resolveSiteFeature={resolveSiteFeature}>
                <PortalUiLabelsProvider>
                  <TooltipProvider>
                    <PortalLifecycleContext.Provider value={runtime.lifecycleHandlers}>
                      <PortalRuntimeSync extraPublicPathPrefixes={extraPublicPathPrefixes} />
                      <PortalCaptchaProvider adapters={captchaAdapters}>
                        <StepUpProvider>
                          {children}
                          <MemohToaster />
                        </StepUpProvider>
                      </PortalCaptchaProvider>
                    </PortalLifecycleContext.Provider>
                  </TooltipProvider>
                </PortalUiLabelsProvider>
              </PortalSiteFeatureProvider>
            </PortalScopeProvider>
          </PortalNotificationProvider>
        </PortalErrorProvider>
      </QueryClientProvider>
    </TransportProvider>
  );
}

declare global {
  interface Window {
    __memohClearBootGuard?: () => void;
  }
}

const BOOT_SPLASH_ID = 'boot-splash';
const BOOT_SPLASH_DETAIL_ID = 'boot-splash-detail';
const STYLES_LOADED_VAR = '--memoh-styles-loaded';
const BOOT_SPLASH_REVEAL_DELAY_MS = 200;
const BOOT_SPLASH_EXIT_FALLBACK_MS = 220;

function getBootSplash(): HTMLElement | null {
  return typeof document === 'undefined' ? null : document.getElementById(BOOT_SPLASH_ID);
}

function hasLoadedMainStylesheet(): boolean {
  if (typeof window === 'undefined' || typeof document === 'undefined') return true;
  return window.getComputedStyle(document.documentElement).getPropertyValue(STYLES_LOADED_VAR).trim().length > 0;
}

function showBootFailure(splash: HTMLElement, detail: string): void {
  if (splash.classList.contains('is-failed')) return;
  const detailEl = splash.querySelector(`#${BOOT_SPLASH_DETAIL_ID}`);
  if (detailEl) {
    detailEl.textContent = detail;
  }
  splash.setAttribute('role', 'alert');
  splash.setAttribute('aria-live', 'assertive');
  splash.classList.add('is-failed');
}

const POSITIVE_CSS_DURATION_RE = /\b(?:0*\.[0-9]*[1-9][0-9]*|[1-9][0-9]*(?:\.[0-9]+)?)(?:ms|s)\b/i;

function hasExitTransition(splash: HTMLElement): boolean {
  if (typeof window === 'undefined' || typeof window.getComputedStyle !== 'function') {
    return false;
  }
  const style = window.getComputedStyle(splash);
  return POSITIVE_CSS_DURATION_RE.test(style.transitionDuration) || POSITIVE_CSS_DURATION_RE.test(style.transition);
}

function shouldDismissBootSplashImmediately(splash: HTMLElement): boolean {
  if (typeof window === 'undefined' || typeof window.matchMedia !== 'function') {
    return true;
  }
  if (typeof splash.getAnimations !== 'function' || !hasExitTransition(splash)) {
    return true;
  }
  if (window.matchMedia('(prefers-reduced-motion: reduce)').matches) {
    return true;
  }
  if (
    typeof performance !== 'undefined' &&
    typeof performance.now === 'function' &&
    performance.now() < BOOT_SPLASH_REVEAL_DELAY_MS
  ) {
    return true;
  }
  return false;
}

function dismissBootSplash(splash: HTMLElement): void {
  if (splash.classList.contains('is-failed')) return;
  if (shouldDismissBootSplashImmediately(splash)) {
    splash.remove();
    return;
  }
  if (splash.classList.contains('is-leaving')) return;
  splash.classList.add('is-leaving');
  let removed = false;
  const finish = () => {
    if (removed) return;
    removed = true;
    window.clearTimeout(fallbackTimer);
    splash.removeEventListener('transitionend', onTransitionEnd);
    splash.remove();
  };
  const onTransitionEnd = (event: TransitionEvent) => {
    if (event.target === splash) {
      finish();
    }
  };
  const fallbackTimer = window.setTimeout(finish, BOOT_SPLASH_EXIT_FALLBACK_MS);
  splash.addEventListener('transitionend', onTransitionEnd);
}

export function mountPortalRoot(container: HTMLElement, node: ReactNode): Root | null {
  ensurePortalChunkReloadHandler();
  initThemeMode();

  const bootSplash = getBootSplash();
  if (bootSplash) {
    // Abort React mount when the early head listener already flagged an entry asset failure or when
    // the main stylesheet failed silently (e.g. a fallback HTML page served with HTTP 200).
    if (bootSplash.classList.contains('is-failed')) {
      return null;
    }
    if (!hasLoadedMainStylesheet()) {
      showBootFailure(bootSplash, 'Failed to load the main stylesheet');
      return null;
    }
  }

  if (typeof window !== 'undefined') {
    window.__memohClearBootGuard?.();
  }
  // Initialize locale and optional CJK webfonts after clearing the pre-mount stylesheet error guard
  // so a failed optional font stylesheet cannot trip #boot-splash.is-failed.
  initLocale();

  const errorHandlers = createReactRootErrorHandlers(portalErrorTracker);
  const root = createRoot(container, errorHandlers);
  root.render(<StrictMode>{node}</StrictMode>);
  if (bootSplash) {
    dismissBootSplash(bootSplash);
  }
  return root;
}
