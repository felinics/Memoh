import { TransportProvider, createReactRootErrorHandlers, installChunkReloadHandler } from '@memoh/api-sdk';
import { TooltipProvider, UiLabelsProvider } from '@memoh/ui';
import { QueryClientProvider, type QueryClient } from '@tanstack/react-query';
import { StrictMode, useEffect, useState, type ReactNode } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { Toaster } from 'sonner';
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
import { initLocale, useLocale, useMessages } from '#shared/i18n';
import { initThemeMode, useThemeMode } from '#shared/theme/colorMode';
import { PortalRuntimeSync } from './PortalRuntimeSync';
import { createPortalQueryClient } from './queryClient';

let uninstallChunkReloadHandler: (() => void) | null = null;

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
        navigation: m.nav_workspace(),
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

function AppToaster() {
  const { mode } = useThemeMode();
  return <Toaster theme={mode} position="bottom-right" richColors closeButton />;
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
  /** Invoked when the active team changes via useSwitchTeam. */
  readonly onTeamChanged?: (teamId: string) => void;
  /** Invoked when the user signs out or the session expires (401). */
  readonly onLoggedOut?: () => void;
}

interface PortalRuntimeBundle {
  readonly setHandlers: (handlers: PortalLifecycleHandlers) => void;
  readonly lifecycleHandlers: PortalLifecycleHandlers;
  readonly defaultQueryClient: QueryClient;
}

function createPortalRuntimeBundle(): PortalRuntimeBundle {
  let currentHandlers: PortalLifecycleHandlers = {};
  const lifecycleHandlers: PortalLifecycleHandlers = {
    onTeamChanged(teamId) {
      currentHandlers.onTeamChanged?.(teamId);
    },
    onLoggedOut() {
      currentHandlers.onLoggedOut?.();
    },
  };
  const defaultQueryClient = createPortalQueryClient({
    onUnauthenticated() {
      currentHandlers.onLoggedOut?.();
    },
  });
  return {
    setHandlers(next) {
      currentHandlers = next;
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
  onTeamChanged,
  onLoggedOut,
}: PortalProvidersProps) {
  const [runtime] = useState(createPortalRuntimeBundle);

  useEffect(() => {
    runtime.setHandlers({ onTeamChanged, onLoggedOut });
  }, [onTeamChanged, onLoggedOut, runtime]);

  const resolvedQueryClient = queryClient ?? runtime.defaultQueryClient;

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
                      <PortalRuntimeSync />
                      <StepUpProvider>
                        {children}
                        <AppToaster />
                      </StepUpProvider>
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

export function mountPortalRoot(container: HTMLElement, node: ReactNode): Root {
  initThemeMode();
  initLocale();
  uninstallChunkReloadHandler?.();
  uninstallChunkReloadHandler = installChunkReloadHandler();
  const errorHandlers = createReactRootErrorHandlers(portalErrorTracker);
  const root = createRoot(container, errorHandlers);
  root.render(<StrictMode>{node}</StrictMode>);
  return root;
}
