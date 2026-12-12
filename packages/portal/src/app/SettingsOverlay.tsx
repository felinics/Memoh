import { ModalShell, Separator, Skeleton, cn } from '@memoh/ui';
import { Bell, CircleUserRound, Info, Palette, Users, type LucideIcon } from 'lucide-react';
import { Fragment, Suspense, type ReactNode } from 'react';
import { useMessages, type PortalMessages } from '#shared/i18n';
import { SectionErrorBoundary } from '#shared/ui/SectionErrorBoundary';
import {
  LazyAboutSection,
  LazyAccountSection,
  LazyAppearanceSection,
  LazyNotificationsPanel,
  LazyTeamSection,
} from './RoutePrimitives';

export const CORE_SETTINGS_SECTION_IDS = ['team', 'notifications', 'account', 'appearance', 'about'] as const;

export type CoreSettingsSectionId = (typeof CORE_SETTINGS_SECTION_IDS)[number];

export interface SettingsNavItem {
  readonly id: string;
  readonly label: string;
  readonly icon: LucideIcon;
  /** Renders the section content inside SettingsOverlay's Suspense boundary. */
  readonly render: () => ReactNode;
}

export interface SettingsNavGroup {
  readonly id: string;
  readonly label: string;
  readonly items: readonly SettingsNavItem[];
}

export interface SettingsOverlayProps {
  readonly open: boolean;
  readonly section: string;
  readonly groups: readonly SettingsNavGroup[];
  readonly onClose: () => void;
  readonly onSelectSection: (section: string) => void;
  /** Changing this key resets any caught section error boundary (for example on team switch). */
  readonly sectionResetKey?: string;
}

export function buildCoreSettingsGroups(m: PortalMessages): readonly SettingsNavGroup[] {
  return [
    {
      id: 'workspace',
      label: m.nav_groupWorkspace(),
      items: [
        {
          id: 'team',
          label: m.nav_team(),
          icon: Users,
          render: () => <LazyTeamSection />,
        },
        {
          id: 'notifications',
          label: m.nav_notifications(),
          icon: Bell,
          render: () => <LazyNotificationsPanel />,
        },
      ],
    },
    {
      id: 'system',
      label: m.nav_groupSystem(),
      items: [
        {
          id: 'account',
          label: m.nav_account(),
          icon: CircleUserRound,
          render: () => <LazyAccountSection />,
        },
        {
          id: 'appearance',
          label: m.nav_appearance(),
          icon: Palette,
          render: () => <LazyAppearanceSection />,
        },
        {
          id: 'about',
          label: m.nav_about(),
          icon: Info,
          render: () => <LazyAboutSection />,
        },
      ],
    },
  ];
}

export function useCoreSettingsGroups(): readonly SettingsNavGroup[] {
  const m = useMessages();
  return buildCoreSettingsGroups(m);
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
  groups,
  onClose,
  onSelectSection,
  sectionResetKey,
}: SettingsOverlayProps) {
  const m = useMessages();

  const visibleGroups = groups.filter((group) => group.items.length > 0);
  const allItems = visibleGroups.flatMap((group) => group.items);
  const activeItem =
    allItems.find((item) => item.id === section) ?? allItems.find((item) => item.id === 'account') ?? allItems[0];

  const sidebar = (
    <div className="flex h-full flex-col overflow-y-auto px-3 py-3.5">
      {visibleGroups.map((group, idx) => (
        <Fragment key={group.id}>
          {idx > 0 && <Separator className="mx-2 my-2.5 w-auto" />}
          <div
            data-sentry-unmask=""
            className="px-2.5 pt-0.5 pb-1.5 text-[11.5px] font-medium tracking-[0.01em] text-ink-3 select-none"
          >
            {group.label}
          </div>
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
                    'flex h-8.5 w-full cursor-pointer items-center gap-2.5 rounded-[var(--radius-item)] px-2.5 text-left text-[13.5px] transition-colors outline-none select-none focus-visible:ring-2 focus-visible:ring-accent/40',
                    isActive
                      ? 'bg-rail-selected font-medium text-ink'
                      : 'text-sidebar-ink hover:bg-rail-hover hover:text-ink',
                  )}
                >
                  <Icon
                    size={16}
                    strokeWidth={1.7}
                    className={cn('shrink-0', isActive ? 'text-ink' : 'text-ink-3')}
                    aria-hidden="true"
                  />
                  <span data-sentry-unmask="" className="truncate">
                    {item.label}
                  </span>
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
      title={<span data-sentry-unmask="">{activeItem?.label ?? m.nav_settings()}</span>}
      ariaTitle={activeItem?.label ?? m.nav_settings()}
      closeLabel={m.common_close()}
      menuLabel={m.nav_settings()}
      scrollResetKey={activeItem?.id ?? section}
      sidebar={sidebar}
    >
      {open && activeItem ? (
        <SectionErrorBoundary
          key={activeItem.id}
          featureName={activeItem.id}
          resetKey={`${activeItem.id}:${sectionResetKey ?? ''}`}
        >
          <Suspense fallback={<SectionSkeleton />}>{activeItem.render()}</Suspense>
        </SectionErrorBoundary>
      ) : null}
    </ModalShell>
  );
}
