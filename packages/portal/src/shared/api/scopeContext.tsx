import { createContext, useContext, useMemo, type ReactNode } from 'react';
import { useLocale, useLocaleStore, type Locale } from '#shared/i18n';
import {
  formatScopeDomainLabel,
  formatScopeLabel,
  lookupScopeDomainLabel,
  lookupScopeLabel,
  type ScopeDomainLabelResolver,
  type ScopeLabelResolver,
  type ScopeLabelResolvers,
} from './scopes';

export interface PortalScopeContextValue {
  readonly resolveScopeDomain?: ScopeDomainLabelResolver;
  readonly resolveScopeLabel?: ScopeLabelResolver;
}

export const PortalScopeContext = createContext<PortalScopeContextValue>({});

export interface PortalScopeProviderProps {
  readonly resolveScopeDomain?: ScopeDomainLabelResolver;
  readonly resolveScopeLabel?: ScopeLabelResolver;
  readonly children: ReactNode;
}

export function PortalScopeProvider({ resolveScopeDomain, resolveScopeLabel, children }: PortalScopeProviderProps) {
  const value = useMemo<PortalScopeContextValue>(
    () => ({ resolveScopeDomain, resolveScopeLabel }),
    [resolveScopeDomain, resolveScopeLabel],
  );
  return <PortalScopeContext.Provider value={value}>{children}</PortalScopeContext.Provider>;
}

export function usePortalScopeResolvers(): PortalScopeContextValue {
  return useContext(PortalScopeContext);
}

function mergeDomainResolvers(
  overrideResolver: ScopeDomainLabelResolver | undefined,
  contextResolver: ScopeDomainLabelResolver | undefined,
): ScopeDomainLabelResolver | undefined {
  if (!overrideResolver) {
    return contextResolver;
  }
  if (!contextResolver) {
    return overrideResolver;
  }
  return (domain, locale) => {
    const local = overrideResolver(domain, locale)?.trim();
    if (local) {
      return local;
    }
    return contextResolver(domain, locale);
  };
}

function mergeScopeResolvers(
  overrideResolver: ScopeLabelResolver | undefined,
  contextResolver: ScopeLabelResolver | undefined,
): ScopeLabelResolver | undefined {
  if (!overrideResolver) {
    return contextResolver;
  }
  if (!contextResolver) {
    return overrideResolver;
  }
  return (scope, locale) => {
    const local = overrideResolver(scope, locale)?.trim();
    if (local) {
      return local;
    }
    return contextResolver(scope, locale);
  };
}

export interface ScopeLabelFormatter {
  readonly locale: Locale;
  /** Resolves a localized domain title, or undefined when unrecognized. */
  readonly lookupDomain: (domain: string) => string | undefined;
  /** Formats a localized domain title with a readable fallback for unknown domains. */
  readonly formatDomain: (domain: string) => string;
  /** Resolves a localized scope label, or undefined when unrecognized. */
  readonly lookupScope: (scope: string) => string | undefined;
  /** Formats a localized scope label, falling back to the raw scope code when unrecognized. */
  readonly formatScope: (scope: string) => string;
}

function createScopeLabelFormatter(
  locale: Locale,
  resolveDomainOverride: ScopeDomainLabelResolver | undefined,
  resolveLabelOverride: ScopeLabelResolver | undefined,
  contextDomainResolver: ScopeDomainLabelResolver | undefined,
  contextLabelResolver: ScopeLabelResolver | undefined,
  _catalogVersion: number,
): ScopeLabelFormatter {
  const mergedDomain = mergeDomainResolvers(resolveDomainOverride, contextDomainResolver);
  const mergedLabel = mergeScopeResolvers(resolveLabelOverride, contextLabelResolver);

  return {
    locale,
    lookupDomain(domain: string) {
      return lookupScopeDomainLabel(domain, {
        locale,
        resolveScopeDomain: mergedDomain,
      });
    },
    formatDomain(domain: string) {
      return formatScopeDomainLabel(domain, {
        locale,
        resolveScopeDomain: mergedDomain,
      });
    },
    lookupScope(scope: string) {
      return lookupScopeLabel(scope, {
        locale,
        resolveScopeLabel: mergedLabel,
      });
    },
    formatScope(scope: string) {
      return formatScopeLabel(scope, {
        locale,
        resolveScopeLabel: mergedLabel,
      });
    },
  };
}

/**
 * Returns locale-reactive credential scope domain and label formatters
 * pre-wired with any host-provided resolvers from PortalProviders and optional local overrides.
 */
export function useScopeLabels(overrides?: ScopeLabelResolvers): ScopeLabelFormatter {
  const { locale } = useLocale();
  const catalogVersion = useLocaleStore((state) => state.catalogVersion);
  const contextResolvers = usePortalScopeResolvers();
  const resolveDomainOverride = overrides?.resolveScopeDomain;
  const resolveLabelOverride = overrides?.resolveScopeLabel;

  return useMemo<ScopeLabelFormatter>(
    () =>
      createScopeLabelFormatter(
        locale,
        resolveDomainOverride,
        resolveLabelOverride,
        contextResolvers.resolveScopeDomain,
        contextResolvers.resolveScopeLabel,
        catalogVersion,
      ),
    [
      catalogVersion,
      contextResolvers.resolveScopeDomain,
      contextResolvers.resolveScopeLabel,
      locale,
      resolveDomainOverride,
      resolveLabelOverride,
    ],
  );
}
