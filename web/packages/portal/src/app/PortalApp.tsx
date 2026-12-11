import { TransportProvider, createReactRootErrorHandlers } from '@memoh/api-sdk';
import { QueryClientProvider, type QueryClient } from '@tanstack/react-query';
import { StrictMode, useMemo } from 'react';
import { createRoot, type Root } from 'react-dom/client';
import { RouterProvider } from 'react-router';
import { Toaster } from 'sonner';
import { StepUpProvider } from '#features/auth/StepUpProvider';
import { portalErrorTracker } from '#shared/api/errorTracking';
import { portalTransport } from '#shared/api/transport';
import { PortalExtensionsProvider, resolvePortalExtensions, type PortalPlugin } from '#shared/extensions/types';
import { I18nProvider } from '#shared/i18n';
import { initThemeMode, useThemeMode } from '#shared/theme/colorMode';
import { createPortalQueryClient } from './queryClient';
import { createPortalRouter } from './router';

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
  const extensions = useMemo(() => resolvePortalExtensions(plugins), [plugins]);
  const resolvedQueryClient = useMemo(() => queryClient ?? createPortalQueryClient(), [queryClient]);
  const router = useMemo(() => createPortalRouter(extensions), [extensions]);

  return (
    <TransportProvider transport={portalTransport}>
      <QueryClientProvider client={resolvedQueryClient}>
        <I18nProvider>
          <PortalExtensionsProvider extensions={extensions}>
            <StepUpProvider>
              <RouterProvider router={router} />
              <AppToaster />
            </StepUpProvider>
          </PortalExtensionsProvider>
        </I18nProvider>
      </QueryClientProvider>
    </TransportProvider>
  );
}

export interface MountPortalAppOptions {
  readonly plugins?: readonly PortalPlugin[];
}

export function mountPortalApp(container: HTMLElement, options: MountPortalAppOptions = {}): Root {
  initThemeMode();
  const errorHandlers = createReactRootErrorHandlers(portalErrorTracker);
  const root = createRoot(container, errorHandlers);
  root.render(
    <StrictMode>
      <PortalApp plugins={options.plugins} />
    </StrictMode>,
  );
  return root;
}
