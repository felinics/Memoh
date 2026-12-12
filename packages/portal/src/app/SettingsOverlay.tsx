import type { SiteCapabilities } from '@memoh/api-sdk';
import { ModalShell, Separator, Skeleton, cn } from '@memoh/ui';
import { Bell, CircleUserRound, Info, Palette, Users, type LucideIcon } from 'lucide-react';
import { Fragment, Suspense, lazy, type ComponentType } from 'react';
import { isExtensionAllowed, usePortalExtensions } from '#shared/extensions/types';
import { useLocale, useMessages } from '#shared/i18n';

export const CORE_SETTINGS_SECTION_IDS = ['team', 'notifications', 'account', 'appearance', 'about'] as const;

export type CoreSettingsSectionId = (typeof CORE_SETTINGS_SECTION_IDS)[number];

export interface SettingsOverlayProps {
  readonly open: boolean;
  readonly section: string;
  readonly capabilities: SiteCapabilities | undefined;
  readonly currentRole: string | undefined;
  readonly onClose: () => void;
  readonly onSelectSection: (section: string) => void;
}

const LazyTeamSection = lazy(() => import('#features/team/TeamSection').then((mod) => ({ default: mod.TeamSection })));
const LazyNotificationsPanel = lazy(() =>
  import('#features/notifications/NotificationsPanel').then((mod) => ({ default: mod.NotificationsPanel })),
);
const LazyAccountSection = lazy(() =>
  import('#features/account/AccountSection').then((mod) => ({ default: mod.AccountSection })),
);
const LazyAppearanceSection = lazy(() =>
  import('#features/preferences/AppearanceSection').then((mod) => ({ default: mod.AppearanceSection })),
);
const LazyAboutSection = lazy(() =>
  import('#features/preferences/AboutSection').then((mod) => ({ default: mod.AboutSection })),
);

interface ResolvedSettingsNavItem {
  readonly id: string;
  readonly label: string;
  readonly icon: LucideIcon;
  readonly Component: ComponentType;
}

interface ResolvedSettingsNavGroup {
  readonly id: string;
  readonly label: string;
  readonly items: readonly ResolvedSettingsNavItem[];
}

function SectionSkeleton() {
  return (
    <div className="flex flex-col gap-5 py-2">
      <div className="space-y-2.5 rounded-[var(--radius-card)] border border-card-border bg-surface p-4">
        <Skeleton className="h-4 w-32" />
        <Skeleton className="h-9 w-full" />
        <Skeleton className="h-9 w-4/5" />
      </div>
      <div className="space-y-2.5 rounded-[var(--radius-card)] border border-card-border bg-surface p-4">
        <Skeleton className="h-4 w-40" />
        <Skeleton className="h-9 w-full" />
      </div>
    </div>
  );
}

export function SettingsOverlay({
  open,
  section,
  capabilities,
  currentRole,
  onClose,
  onSelectSection,
}: SettingsOverlayProps) {
  const m = useMessages();
  const { locale } = useLocale();
  const extensions = usePortalExtensions();

  const allowedPluginSections = extensions.settingsSections.filter((item) =>
    isExtensionAllowed(item, capabilities, currentRole),
  );

  const workspacePluginItems: ResolvedSettingsNavItem[] = allowedPluginSections
    .filter((item) => item.group === 'workspace')
    .map((item) => ({
      id: item.id,
      label: item.getLabel(locale),
      icon: item.icon,
      Component: item.Component,
    }));

  const extensionPluginSections = allowedPluginSections.filter((item) => item.group === 'extensions');
  const extensionPluginItems: ResolvedSettingsNavItem[] = extensionPluginSections.map((item) => ({
    id: item.id,
    label: item.getLabel(locale),
    icon: item.icon,
    Component: item.Component,
  }));

  const systemPluginItems: ResolvedSettingsNavItem[] = allowedPluginSections
    .filter((item) => item.group === 'system')
    .map((item) => ({
      id: item.id,
      label: item.getLabel(locale),
      icon: item.icon,
      Component: item.Component,
    }));

  const groups: ResolvedSettingsNavGroup[] = [
    {
      id: 'workspace',
      label: m.nav_groupWorkspace(),
      items: [
        { id: 'team', label: m.nav_team(), icon: Users, Component: LazyTeamSection },
        ...workspacePluginItems,
        { id: 'notifications', label: m.nav_notifications(), icon: Bell, Component: LazyNotificationsPanel },
      ],
    },
  ];

  if (extensionPluginItems.length > 0) {
    const extensionGroupLabel =
      extensionPluginSections.find((item) => item.getGroupLabel)?.getGroupLabel?.(locale) ?? m.nav_settings();
    groups.push({
      id: 'extensions',
      label: extensionGroupLabel,
      items: extensionPluginItems,
    });
  }

  groups.push({
    id: 'system',
    label: m.nav_groupSystem(),
    items: [
      { id: 'account', label: m.nav_account(), icon: CircleUserRound, Component: LazyAccountSection },
      { id: 'appearance', label: m.nav_appearance(), icon: Palette, Component: LazyAppearanceSection },
      { id: 'about', label: m.nav_about(), icon: Info, Component: LazyAboutSection },
      ...systemPluginItems,
    ],
  });

  const allItems = groups.flatMap((group) => group.items);
  const activeItem =
    allItems.find((item) => item.id === section) ?? allItems.find((item) => item.id === 'account') ?? allItems[0];
  const ActiveComponent = activeItem?.Component;

  const sidebar = (
    <div className="flex h-full flex-col overflow-y-auto p-3">
      {groups.map((group, idx) => (
        <Fragment key={group.id}>
          {idx > 0 && <Separator className="mx-2 my-2 w-auto" />}
          <div className="px-2.5 pb-1 text-[11px] font-medium text-ink-3 select-none">{group.label}</div>
          <div className="flex flex-col gap-0.5">
            {group.items.map((item) => {
              const Icon = item.icon;
              const isActive = item.id === activeItem?.id;
              return (
                <button
                  key={item.id}
                  type="button"
                  aria-current={isActive ? 'page' : undefined}
                  onClick={() => onSelectSection(item.id)}
                  className={cn(
                    'flex h-8 w-full cursor-pointer items-center gap-2.5 rounded-[var(--radius-item)] px-2.5 text-left text-[13.5px] transition-colors outline-none select-none',
                    isActive
                      ? 'bg-rail-selected font-medium text-ink'
                      : 'text-sidebar-ink hover:bg-rail-hover hover:text-ink',
                  )}
                >
                  <Icon size={16} strokeWidth={1.75} className="shrink-0" aria-hidden="true" />
                  <span className="truncate">{item.label}</span>
                </button>
              );
            })}
          </div>
        </Fragment>
      ))}
    </div>
  );

  return (
    <ModalShell
      open={open}
      onOpenChange={(next) => {
        if (!next) onClose();
      }}
      title={activeItem?.label ?? m.nav_settings()}
      ariaTitle={activeItem?.label ?? m.nav_settings()}
      closeLabel={m.common_close()}
      menuLabel={m.nav_settings()}
      scrollResetKey={activeItem?.id ?? section}
      sidebar={sidebar}
    >
      {open && ActiveComponent ? (
        <Suspense fallback={<SectionSkeleton />}>
          <ActiveComponent />
        </Suspense>
      ) : null}
    </ModalShell>
  );
}
