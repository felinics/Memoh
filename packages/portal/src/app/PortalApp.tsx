import { TransportProvider, createReactRootErrorHandlers } from '@memoh/api-sdk';
import { TooltipProvider, UiLabelsProvider } from '@memoh/ui';
import { QueryClientProvider, type QueryClient } from '@tanstack/react-query';
import { RouterProvider } from '@tanstack/react-router';
import { StrictMode, useState, type ReactNode } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { Toaster } from 'sonner';
import { StepUpProvider } from '#features/auth/StepUpProvider';
import { portalErrorTracker } from '#shared/api/errorTracking';
import { portalTransport } from '#shared/api/transport';
import { PortalExtensionsProvider, resolvePortalExtensions, type PortalPlugin } from '#shared/extensions/types';
import { initLocale, useLocale, useMessages } from '#shared/i18n';
import { initThemeMode, useThemeMode } from '#shared/theme/colorMode';
import { PortalRuntimeSync } from './PortalRuntimeSync';
import { createPortalQueryClient } from './queryClient';
import { createPortalRouter } from './router';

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

export interface PortalAppProps {
  readonly plugins?: readonly PortalPlugin[];
  readonly queryClient?: QueryClient;
}

const EMPTY_PLUGINS: readonly PortalPlugin[] = [];

export function PortalApp({ plugins = EMPTY_PLUGINS, queryClient }: PortalAppProps) {
  const [defaultQueryClient] = useState(() => createPortalQueryClient());
  const [extensions] = useState(() => resolvePortalExtensions(plugins));
  const [router] = useState(() => createPortalRouter(extensions));

  const resolvedQueryClient = queryClient ?? defaultQueryClient;

  return (
    <TransportProvider transport={portalTransport}>
      <QueryClientProvider client={resolvedQueryClient}>
        <PortalUiLabelsProvider>
          <TooltipProvider>
            <PortalExtensionsProvider extensions={extensions}>
              <PortalRuntimeSync />
              <StepUpProvider>
                <RouterProvider router={router} />
                <AppToaster />
              </StepUpProvider>
            </PortalExtensionsProvider>
          </TooltipProvider>
        </PortalUiLabelsProvider>
      </QueryClientProvider>
    </TransportProvider>
  );
}

export interface MountPortalAppOptions {
  readonly plugins?: readonly PortalPlugin[];
}

export function mountPortalApp(container: HTMLElement, options: MountPortalAppOptions = {}): Root {
  initThemeMode();
  initLocale();
  const errorHandlers = createReactRootErrorHandlers(portalErrorTracker);
  const root = createRoot(container, errorHandlers);
  root.render(
    <StrictMode>
      <PortalApp plugins={options.plugins} />
    </StrictMode>,
  );
  return root;
}
