import { createContext, useContext, useMemo, type ReactNode } from 'react';
import { useLocale, type Locale } from '#shared/i18n';
import {
  formatNotificationCategoryLabel,
  formatNotificationChannelLabel,
  type NotificationCategoryLabelResolver,
  type NotificationChannelLabelResolver,
  type NotificationLabelResolvers,
} from './notifications';

export interface PortalNotificationContextValue {
  readonly resolveCategory?: NotificationCategoryLabelResolver;
  readonly resolveChannel?: NotificationChannelLabelResolver;
}

export const PortalNotificationContext = createContext<PortalNotificationContextValue>({});

export interface PortalNotificationProviderProps {
  readonly resolveCategory?: NotificationCategoryLabelResolver;
  readonly resolveChannel?: NotificationChannelLabelResolver;
  readonly children: ReactNode;
}

export function PortalNotificationProvider({
  resolveCategory,
  resolveChannel,
  children,
}: PortalNotificationProviderProps) {
  const value = useMemo<PortalNotificationContextValue>(
    () => ({ resolveCategory, resolveChannel }),
    [resolveCategory, resolveChannel],
  );
  return <PortalNotificationContext.Provider value={value}>{children}</PortalNotificationContext.Provider>;
}

export function usePortalNotificationResolvers(): PortalNotificationContextValue {
  return useContext(PortalNotificationContext);
}

function mergeCategoryResolvers(
  overrideResolver: NotificationCategoryLabelResolver | undefined,
  contextResolver: NotificationCategoryLabelResolver | undefined,
): NotificationCategoryLabelResolver | undefined {
  if (!overrideResolver) {
    return contextResolver;
  }
  if (!contextResolver) {
    return overrideResolver;
  }
  return (category, locale) => overrideResolver(category, locale) ?? contextResolver(category, locale);
}

function mergeChannelResolvers(
  overrideResolver: NotificationChannelLabelResolver | undefined,
  contextResolver: NotificationChannelLabelResolver | undefined,
): NotificationChannelLabelResolver | undefined {
  if (!overrideResolver) {
    return contextResolver;
  }
  if (!contextResolver) {
    return overrideResolver;
  }
  return (channel, locale) => overrideResolver(channel, locale) ?? contextResolver(channel, locale);
}

export interface NotificationLabelFormatter {
  readonly locale: Locale;
  readonly formatCategory: (category: string) => string;
  readonly formatChannel: (channel: string) => string;
}

/**
 * Returns locale-reactive notification category and channel label formatters
 * pre-wired with any host-provided resolvers from PortalProviders and optional local overrides.
 */
export function useNotificationLabels(overrides?: NotificationLabelResolvers): NotificationLabelFormatter {
  const { locale } = useLocale();
  const contextResolvers = usePortalNotificationResolvers();
  const resolveCategoryOverride = overrides?.resolveCategory;
  const resolveChannelOverride = overrides?.resolveChannel;

  return useMemo<NotificationLabelFormatter>(() => {
    const mergedCategory = mergeCategoryResolvers(resolveCategoryOverride, contextResolvers.resolveCategory);
    const mergedChannel = mergeChannelResolvers(resolveChannelOverride, contextResolvers.resolveChannel);

    return {
      locale,
      formatCategory(category: string) {
        return formatNotificationCategoryLabel(category, {
          locale,
          resolveCategory: mergedCategory,
        });
      },
      formatChannel(channel: string) {
        return formatNotificationChannelLabel(channel, {
          locale,
          resolveChannel: mergedChannel,
        });
      },
    };
  }, [
    contextResolvers.resolveCategory,
    contextResolvers.resolveChannel,
    locale,
    resolveCategoryOverride,
    resolveChannelOverride,
  ]);
}
