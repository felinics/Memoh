import '@memoh/ui/fonts.css';
import { PortalProviders, mountPortalRoot } from '@memoh/portal';
import { RouterProvider } from '@tanstack/react-router';
import './index.css';
import { createOssRouter } from './router';

const container = document.getElementById('root');
if (!container) {
  throw new Error('Root element #root not found');
}

const router = createOssRouter();

mountPortalRoot(
  container,
  <PortalProviders>
    <RouterProvider router={router} />
  </PortalProviders>,
);
