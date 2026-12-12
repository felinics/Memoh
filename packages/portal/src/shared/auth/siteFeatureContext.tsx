import { createContext, useContext, type ReactNode } from 'react';
import { useMessages } from '#shared/i18n';
import { formatSiteFeatureLabel } from './labels';

export type SiteFeatureLabelResolver = (feature: string) => string | undefined;

const SiteFeatureLabelContext = createContext<SiteFeatureLabelResolver | undefined>(undefined);

export interface PortalSiteFeatureProviderProps {
  readonly resolveSiteFeature?: SiteFeatureLabelResolver;
  readonly children: ReactNode;
}

export function PortalSiteFeatureProvider({ resolveSiteFeature, children }: PortalSiteFeatureProviderProps) {
  return <SiteFeatureLabelContext.Provider value={resolveSiteFeature}>{children}</SiteFeatureLabelContext.Provider>;
}

export function useSiteFeatureFormatter() {
  const m = useMessages();
  const hostResolver = useContext(SiteFeatureLabelContext);

  return function formatFeature(feature: string): string {
    const resolved = hostResolver?.(feature);
    if (resolved) return resolved;
    return formatSiteFeatureLabel(feature, m);
  };
}
