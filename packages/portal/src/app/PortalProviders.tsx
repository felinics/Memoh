import { TransportProvider, createReactRootErrorHandlers } from '@memoh/api-sdk';
import { TooltipProvider, UiLabelsProvider } from '@memoh/ui';
import { QueryClientProvider, type QueryClient } from '@tanstack/react-query';
import { StrictMode, useEffect, useState, type ReactNode } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { Toaster } from 'sonner';
import { StepUpProvider } from '#features/auth/StepUpProvider';
import { portalErrorTracker } from '#shared/api/errorTracking';
import { portalTransport } from '#shared/api/transport';
import { PortalLifecycleContext, type PortalLifecycleHandlers } from '#shared/auth/lifecycleContext';
import { initLocale, useLocale, useMessages } from '#shared/i18n';
import { initThemeMode, useThemeMode } from '#shared/theme/colorMode';
import { PortalRuntimeSync } from './PortalRuntimeSync';
import { createPortalQueryClient } from './queryClient';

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

export function PortalProviders({ children, queryClient, onTeamChanged, onLoggedOut }: PortalProvidersProps) {
  const [runtime] = useState(createPortalRuntimeBundle);

  useEffect(() => {
    runtime.setHandlers({ onTeamChanged, onLoggedOut });
  }, [onTeamChanged, onLoggedOut, runtime]);

  const resolvedQueryClient = queryClient ?? runtime.defaultQueryClient;

  return (
    <TransportProvider transport={portalTransport}>
      <QueryClientProvider client={resolvedQueryClient}>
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
      </QueryClientProvider>
    </TransportProvider>
  );
}

export function mountPortalRoot(container: HTMLElement, node: ReactNode): Root {
  initThemeMode();
  initLocale();
  const errorHandlers = createReactRootErrorHandlers(portalErrorTracker);
  const root = createRoot(container, errorHandlers);
  root.render(<StrictMode>{node}</StrictMode>);
  return root;
}
