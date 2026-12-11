import type { SiteCapabilities } from '@memoh/api-sdk';
import type { LucideIcon } from 'lucide-react';
import type { ComponentType, ReactNode } from 'react';
import { createContext, createElement, useContext } from 'react';
import { hasAllSiteFeatures, matchesRequiredRole } from '#shared/auth/capabilities';
import type { Locale } from '#shared/i18n';

export interface ExtensionGate {
  readonly requiredFeatures?: readonly string[];
  readonly requiredRoles?: readonly string[];
}

export interface PortalAuthViewProps {
  readonly email: string;
  readonly onEmailChange: (email: string) => void;
  readonly noticeText: string | null;
  readonly onBackToLogin: () => void;
}

export interface PortalAuthExtension {
  readonly id: string;
  /**
   * Optional auth outcome (e.g. 'WAITLIST_REQUIRED') that automatically switches LoginPage into this view.
   */
  readonly triggerOutcome?: 'WAITLIST_REQUIRED';
  readonly isEnabled: (capabilities: SiteCapabilities | undefined) => boolean;
  readonly getTriggerLabel: (locale: Locale) => string;
  readonly getTitle: (locale: Locale) => string;
  readonly getSubtitle: (locale: Locale) => string;
  readonly getOutcomeNotice?: (locale: Locale) => string;
  readonly Component: ComponentType<PortalAuthViewProps>;
}

export interface PortalBannerExtension extends ExtensionGate {
  readonly id: string;
  readonly Component: ComponentType;
}

export interface PortalPrimaryNavExtension extends ExtensionGate {
  readonly id: string;
  readonly to: string;
  readonly icon: LucideIcon;
  readonly getLabel: (locale: Locale) => string;
  readonly order?: number;
}

export interface PortalSettingsSectionExtension extends ExtensionGate {
  readonly id: string;
  readonly group: 'workspace' | 'extensions' | 'system';
  readonly getGroupLabel?: (locale: Locale) => string;
  readonly icon: LucideIcon;
  readonly getLabel: (locale: Locale) => string;
  readonly showInSidebarShortcut?: boolean;
  readonly showInUserMenu?: boolean;
  readonly order?: number;
  readonly Component: ComponentType;
}

export interface PortalRouteExtension extends ExtensionGate {
  readonly path: string;
  readonly Component: ComponentType;
}

export interface PortalHomeWidgetExtension extends ExtensionGate {
  readonly id: string;
  readonly order?: number;
  readonly Component: ComponentType;
}

export interface PortalHomeQuickEntryExtension extends ExtensionGate {
  readonly id: string;
  readonly icon: LucideIcon;
  readonly getTitle: (locale: Locale) => string;
  readonly getDescription: (locale: Locale) => string;
  readonly to: string;
  readonly order?: number;
}

export interface PortalPlugin {
  readonly id: string;
  readonly authViews?: readonly PortalAuthExtension[];
  readonly topBanners?: readonly PortalBannerExtension[];
  readonly primaryNavItems?: readonly PortalPrimaryNavExtension[];
  readonly settingsSections?: readonly PortalSettingsSectionExtension[];
  readonly routes?: readonly PortalRouteExtension[];
  readonly homeWidgets?: readonly PortalHomeWidgetExtension[];
  readonly homeQuickEntries?: readonly PortalHomeQuickEntryExtension[];
}

export interface ResolvedPortalExtensions {
  readonly authViews: readonly PortalAuthExtension[];
  readonly topBanners: readonly PortalBannerExtension[];
  readonly primaryNavItems: readonly PortalPrimaryNavExtension[];
  readonly settingsSections: readonly PortalSettingsSectionExtension[];
  readonly routes: readonly PortalRouteExtension[];
  readonly homeWidgets: readonly PortalHomeWidgetExtension[];
  readonly homeQuickEntries: readonly PortalHomeQuickEntryExtension[];
}

function sortByOrder<T extends { readonly order?: number }>(items: readonly T[]): T[] {
  return items.toSorted((a, b) => (a.order ?? 100) - (b.order ?? 100));
}

export function resolvePortalExtensions(plugins: readonly PortalPlugin[] = []): ResolvedPortalExtensions {
  return {
    authViews: plugins.flatMap((plugin) => plugin.authViews ?? []),
    topBanners: plugins.flatMap((plugin) => plugin.topBanners ?? []),
    primaryNavItems: sortByOrder(plugins.flatMap((plugin) => plugin.primaryNavItems ?? [])),
    settingsSections: sortByOrder(plugins.flatMap((plugin) => plugin.settingsSections ?? [])),
    routes: plugins.flatMap((plugin) => plugin.routes ?? []),
    homeWidgets: sortByOrder(plugins.flatMap((plugin) => plugin.homeWidgets ?? [])),
    homeQuickEntries: sortByOrder(plugins.flatMap((plugin) => plugin.homeQuickEntries ?? [])),
  };
}

export function isExtensionAllowed(
  gate: ExtensionGate,
  capabilities: SiteCapabilities | undefined,
  currentRole: string | undefined,
): boolean {
  return (
    hasAllSiteFeatures(capabilities, gate.requiredFeatures) && matchesRequiredRole(currentRole, gate.requiredRoles)
  );
}

const EMPTY_EXTENSIONS: ResolvedPortalExtensions = resolvePortalExtensions();

const PortalExtensionsContext = createContext<ResolvedPortalExtensions>(EMPTY_EXTENSIONS);

export function PortalExtensionsProvider({
  extensions,
  children,
}: {
  readonly extensions: ResolvedPortalExtensions;
  readonly children: ReactNode;
}) {
  return createElement(PortalExtensionsContext.Provider, { value: extensions }, children);
}

export function usePortalExtensions(): ResolvedPortalExtensions {
  return useContext(PortalExtensionsContext);
}
