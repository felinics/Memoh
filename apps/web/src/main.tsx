import '@memoh/ui/fonts.css';
import { mountPortalApp } from '@memoh/portal';
import './index.css';

const container = document.getElementById('root');
if (!container) {
  throw new Error('Root element #root not found');
}

mountPortalApp(container);
