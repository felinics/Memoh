import '@memoh/ui/fonts-latin.css';
import { PortalProviders, ensurePortalChunkReloadHandler, mountPortalRoot, preloadPortalLocale } from '@memoh/portal';
import { RouterProvider } from '@tanstack/react-router';
import './index.css';
import { createOssRouter } from './router';

const container = document.getElementById('root');
if (!container) {
  throw new Error('Root element #root not found');
}

async function bootstrap(rootContainer: HTMLElement) {
  ensurePortalChunkReloadHandler();
  await preloadPortalLocale().catch(() => undefined);

  const router = createOssRouter();

  mountPortalRoot(
    rootContainer,
    <PortalProviders>
      <RouterProvider router={router} />
    </PortalProviders>,
  );
}

void bootstrap(container);
