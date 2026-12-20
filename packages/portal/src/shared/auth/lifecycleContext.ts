import { createContext, useContext } from 'react';

export interface PortalLifecycleHandlers {
  readonly onTenantChanged?: (tenantId: string) => void;
  readonly onLoggedOut?: () => void;
}

export const PortalLifecycleContext = createContext<PortalLifecycleHandlers>({});

export function usePortalLifecycle(): PortalLifecycleHandlers {
  return useContext(PortalLifecycleContext);
}
