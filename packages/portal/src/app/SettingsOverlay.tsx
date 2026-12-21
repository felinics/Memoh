import type { SiteCapabilities, TenantMembership } from '@memoh/api-sdk';
import {
  AlertDialog,
  Avatar,
  BorderlessFields,
  Button,
  EmptyState,
  GroupedCard,
  ModalShell,
  Skeleton,
  cn,
  useIsMobileViewport,
  type ModalShellMobileView,
} from '@memoh/ui';
import {
  Bell,
  Check,
  ChevronRight,
  CircleUserRound,
  Info,
  LogOut,
  Palette,
  Plus,
  ShieldAlert,
  Users,
  type LucideIcon,
} from 'lucide-react';
import { Fragment, Suspense, useEffect, useEffectEvent, useState, type ReactNode } from 'react';
import { hasFeatureRoleAccess, isMultiTenantDeployment, type FeatureRoleGate } from '#shared/auth/capabilities';
import { DEFAULT_SETTINGS_SECTION, type OssSettingsSection } from '#shared/deeplink/catalog';
import { useMessages, type PortalMessages } from '#shared/i18n';
import { SectionErrorBoundary } from '#shared/ui/SectionErrorBoundary';
import {
  LazyAboutSection,
  LazyAccountSection,
  LazyAppearanceSection,
  LazyNotificationsPanel,
  LazyTenantSection,
} from './RoutePrimitives';

export const CORE_SETTINGS_SECTION_IDS = [
  'team',
  'notifications',
  'account',
  'appearance',
  'about',
] as const satisfies readonly OssSettingsSection[];

export type CoreSettingsSectionId = (typeof CORE_SETTINGS_SECTION_IDS)[number];

export interface SettingsNavItem {
  readonly id: string;
  readonly label: string;
  readonly icon: LucideIcon;
  /** Renders the section content inside SettingsOverlay's Suspense boundary. Required for route-backed sections; omit for action-only items using `onSelect`. */
  readonly render?: () => ReactNode;
  /** Optional click handler for action-only navigation entries (for example launching a host modal instead of switching settings sections). */
  readonly onSelect?: () => void;
  /** When true, show this entry only in the mobile settings index and omit it from the desktop settings sidebar. */
  readonly mobileOnly?: boolean;
  /** Optional preloader invoked on tab hover/focus or when SettingsOverlay opens. */
  readonly preload?: () => void;
  /**
   * Optional feature/role gate. When unmet, the item is omitted from sidebar navigation and direct
   * navigation renders a localized, non-disclosing access-denied panel instead of silently redirecting.
   */
  readonly gate?: FeatureRoleGate;
  /** Optional explicit access-denied flag for custom host-composed access checks. */
  readonly accessDenied?: boolean;
}

export type SettingsSectionDescriptor = SettingsNavItem;

export interface SettingsNavGroup {
  readonly id: string;
  readonly label: string;
  readonly items: readonly SettingsNavItem[];
}

export interface SettingsOverlayProps {
  readonly open: boolean;
  readonly section: string;
  readonly groups: readonly SettingsNavGroup[];
  readonly capabilities?: SiteCapabilities;
  readonly currentRole?: string;
  readonly onClose: () => void;
  readonly onSelectSection: (section: string) => void;
  /** Changing this key resets any caught section error boundary (for example on tenant switch). */
  readonly sectionResetKey?: string;
  /** Initial mobile drill-down stack view when the overlay opens (`'detail'` for deep-links, `'index'` for top-level entry). */
  readonly initialMobileView?: ModalShellMobileView;
  /** Optional hook invoked when SettingsOverlay opens to preload host-composed sections. */
  readonly onPreloadSettings?: () => void;
  /** Multi-tenant memberships shown in the mobile settings index so touch users can switch tenants. */
  readonly tenants?: readonly TenantMembership[];
  readonly activeTenantId?: string | null;
  readonly onSwitchTenant?: (tenantId: string) => void;
  readonly onCreateTenant?: () => void;
  /** Sign-out handler exposed in the mobile settings index with confirmation dialog. */
  readonly onLogout?: () => void | Promise<unknown>;
  readonly loggingOut?: boolean;
}

function isSettingsItemDenied(
  item: SettingsNavItem,
  capabilities: SiteCapabilities | undefined,
  currentRole: string | undefined,
): boolean {
  if (item.accessDenied) return true;
  if (!item.gate) return false;
  return !hasFeatureRoleAccess(item.gate, capabilities, currentRole);
}

function isRenderableSection(item: SettingsNavItem): item is SettingsNavItem & { readonly render: () => ReactNode } {
  return typeof item.render === 'function' && !item.onSelect;
}

export function buildCoreSettingsGroups(m: PortalMessages): readonly SettingsNavGroup[] {
  return [
    {
      id: 'team',
      label: m.nav_groupTenant(),
      items: [
        {
          id: 'team',
          label: m.nav_tenant(),
          icon: Users,
          render: () => <LazyTenantSection />,
          preload: () => void LazyTenantSection.preload(),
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
          preload: () => void LazyAccountSection.preload(),
        },
        {
          id: 'notifications',
          label: m.nav_notifications(),
          icon: Bell,
          render: () => <LazyNotificationsPanel />,
          preload: () => void LazyNotificationsPanel.preload(),
        },
        {
          id: 'appearance',
          label: m.nav_appearance(),
          icon: Palette,
          render: () => <LazyAppearanceSection />,
          preload: () => void LazyAppearanceSection.preload(),
        },
        {
          id: 'about',
          label: m.nav_about(),
          icon: Info,
          render: () => <LazyAboutSection />,
          preload: () => void LazyAboutSection.preload(),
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
      <GroupedCard className="space-y-2.5 p-4">
        <Skeleton className="h-4 w-32" />
        <Skeleton className="h-9 w-full" />
        <Skeleton className="h-9 w-4/5" />
      </GroupedCard>
      <GroupedCard className="space-y-2.5 p-4">
        <Skeleton className="h-4 w-40" />
        <Skeleton className="h-9 w-full" />
      </GroupedCard>
    </div>
  );
}

function SettingsAccessDeniedPanel({ onGoToAccount }: { readonly onGoToAccount: () => void }) {
  const m = useMessages();
  return (
    <div className="py-6">
      <EmptyState
        icon={<ShieldAlert size={18} aria-hidden="true" />}
        title={<span data-sentry-unmask="">{m.settings_accessDeniedTitle()}</span>}
        description={<span data-sentry-unmask="">{m.settings_accessDeniedDesc()}</span>}
        action={
          <Button variant="primary" size="sm" data-sentry-unmask="" onClick={onGoToAccount}>
            {m.settings_goToAccount()}
          </Button>
        }
      />
    </div>
  );
}

export function SettingsOverlay({
  open,
  section,
  groups,
  capabilities,
  currentRole,
  onClose,
  onSelectSection,
  sectionResetKey,
  initialMobileView = 'detail',
  onPreloadSettings,
  tenants = [],
  activeTenantId = null,
  onSwitchTenant,
  onCreateTenant,
  onLogout,
  loggingOut = false,
}: SettingsOverlayProps) {
  const m = useMessages();
  const isMobile = useIsMobileViewport();
  const [confirmLogoutOpen, setConfirmLogoutOpen] = useState(false);
  const [logoutPending, setLogoutPending] = useState(false);
  const isLoggingOut = loggingOut || logoutPending;
  const multiTenant = isMultiTenantDeployment(capabilities);
  const showMobileTenantSwitcher = Boolean(onSwitchTenant) && multiTenant && tenants.length > 1;

  async function handleConfirmLogout() {
    if (!onLogout || isLoggingOut) return;
    setLogoutPending(true);
    try {
      await onLogout();
      setConfirmLogoutOpen(false);
    } catch {
      // Keep the confirmation dialog open on confirmed-logout failure so the user can retry.
    } finally {
      setLogoutPending(false);
    }
  }

  const visibleMobileGroups = groups
    .map((group) => ({
      ...group,
      items: group.items.filter((item) => !isSettingsItemDenied(item, capabilities, currentRole)),
    }))
    .filter((group) => group.items.length > 0);

  const visibleDesktopGroups = visibleMobileGroups
    .map((group) => ({
      ...group,
      items: group.items.filter((item) => !item.mobileOnly),
    }))
    .filter((group) => group.items.length > 0);

  const visibleMobileItems = visibleMobileGroups.flatMap((group) => group.items);
  const visibleDesktopItems = visibleDesktopGroups.flatMap((group) => group.items);
  const renderableVisibleItems = visibleMobileItems.filter(isRenderableSection);

  const preloadVisibleSections = useEffectEvent(() => {
    const itemsToPreload = isMobile ? visibleMobileItems : visibleDesktopItems;
    for (const item of itemsToPreload) {
      item.preload?.();
    }
    onPreloadSettings?.();
  });

  useEffect(() => {
    if (open) {
      preloadVisibleSections();
    }
  }, [open]);

  const normalizedSection = section.trim();
  const [mobileView, setMobileView] = useState<ModalShellMobileView>(() => initialMobileView);
  const [prevSync, setPrevSync] = useState<{ readonly open: boolean; readonly section: string }>({
    open,
    section: normalizedSection,
  });
  if (open !== prevSync.open || normalizedSection !== prevSync.section) {
    const justOpened = open && !prevSync.open;
    const sectionChangedWhileOpen = open && prevSync.open && normalizedSection !== prevSync.section;
    setPrevSync({ open, section: normalizedSection });
    if (justOpened) {
      setMobileView(initialMobileView);
    } else if (sectionChangedWhileOpen) {
      setMobileView('detail');
    }
  }

  const requestedItem = normalizedSection
    ? groups.flatMap((group) => group.items).find((item) => item.id === normalizedSection)
    : undefined;

  const isDenied = Boolean(
    normalizedSection &&
    (!requestedItem ||
      !isRenderableSection(requestedItem) ||
      isSettingsItemDenied(requestedItem, capabilities, currentRole)),
  );

  const activeItem = isDenied
    ? undefined
    : ((requestedItem && isRenderableSection(requestedItem) ? requestedItem : undefined) ??
      renderableVisibleItems.find((item) => item.id === DEFAULT_SETTINGS_SECTION) ??
      renderableVisibleItems[0]);

  const headerTitle = isDenied ? m.nav_settings() : (activeItem?.label ?? m.nav_settings());
  const hideVisibleTitle = !isDenied && activeItem?.id === 'about';

  function handleSelectSection(nextSection: string) {
    setMobileView('detail');
    onSelectSection(nextSection);
  }

  function handleActivateItem(item: SettingsNavItem) {
    if (item.onSelect) {
      item.onSelect();
      return;
    }
    handleSelectSection(item.id);
  }

  const sidebar = (
    <div className="flex h-full flex-col overflow-y-auto px-3 py-3.5">
      {visibleDesktopGroups.map((group, idx) => (
        <Fragment key={group.id}>
          {idx > 0 && <hr className="mx-2.5 my-2.5 h-px border-0 bg-line" />}
          <div className="flex flex-col gap-0.5">
            {group.items.map((item) => {
              const Icon = item.icon;
              const isActive = !isDenied && !item.onSelect && item.id === activeItem?.id;
              return (
                <button
                  key={item.id}
                  type="button"
                  aria-current={isActive ? 'page' : undefined}
                  onMouseEnter={() => item.preload?.()}
                  onFocus={() => item.preload?.()}
                  onClick={() => handleActivateItem(item)}
                  className={cn(
                    'group/nav flex h-9 w-full cursor-pointer items-center gap-2.5 rounded-item px-2.5 text-left text-[14px] leading-5 font-normal outline-none select-none focus-visible:ring-2 focus-visible:ring-accent focus-visible:ring-inset enabled:active:bg-rail-selected',
                    isActive
                      ? 'bg-rail-selected text-ink'
                      : 'text-sidebar-ink hover:bg-rail-hover hover:text-ink focus-visible:bg-rail-hover',
                  )}
                >
                  <Icon
                    size={17}
                    strokeWidth={1.75}
                    className={cn('shrink-0', isActive ? 'text-ink' : 'text-sidebar-ink group-hover/nav:text-ink')}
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

  const mobileIndexContent = (
    <div className="mx-auto flex w-full max-w-[580px] flex-col gap-4">
      {showMobileTenantSwitcher && onSwitchTenant && (
        <div className="flex flex-col gap-1.5">
          <div className="px-4 text-[12px] font-medium text-ink-3" data-sentry-unmask="">
            {m.nav_switchTenant()}
          </div>
          <GroupedCard mobile dividerInset="50px 1rem">
            <div className="max-h-60 overflow-y-auto divide-y divide-line">
              {tenants.map((membership) => {
                const tenant = membership.tenant;
                if (!tenant) return null;
                const tenantName = tenant.displayName || tenant.slug;
                const isActive = tenant.id === activeTenantId;
                return (
                  <button
                    key={tenant.id}
                    type="button"
                    aria-current={isActive ? 'true' : undefined}
                    onClick={() => onSwitchTenant(tenant.id)}
                    className="relative flex min-h-[52px] w-full cursor-pointer items-center gap-3.5 px-4 py-3 text-left text-[15.5px] font-normal text-ink outline-none select-none active:bg-hover-soft focus-visible:bg-hover-soft"
                  >
                    <Avatar name={tenantName || undefined} alt="" size="xs" className="size-5 shrink-0 text-[10px]" />
                    <span className="min-w-0 flex-1 truncate">{tenantName}</span>
                    {isActive && (
                      <Check size={17} strokeWidth={2} className="shrink-0 text-accent" aria-hidden="true" />
                    )}
                  </button>
                );
              })}
            </div>
            {onCreateTenant && (
              <button
                type="button"
                onClick={onCreateTenant}
                className="relative flex min-h-[52px] w-full cursor-pointer items-center gap-3.5 px-4 py-3 text-left text-[15.5px] font-normal text-ink outline-none select-none active:bg-hover-soft focus-visible:bg-hover-soft"
              >
                <Plus size={20} strokeWidth={1.75} className="shrink-0 text-ink-2" aria-hidden="true" />
                <span data-sentry-unmask="" className="min-w-0 flex-1 truncate">
                  {m.tenant_createTenant()}
                </span>
              </button>
            )}
          </GroupedCard>
        </div>
      )}

      {visibleMobileGroups.map((group) => (
        <GroupedCard key={group.id} mobile dividerInset="50px 1rem">
          {group.items.map((item) => {
            const Icon = item.icon;
            return (
              <button
                key={item.id}
                type="button"
                onMouseEnter={() => item.preload?.()}
                onFocus={() => item.preload?.()}
                onClick={() => handleActivateItem(item)}
                className="relative flex min-h-[52px] w-full cursor-pointer items-center gap-3.5 px-4 py-3 text-left text-[15.5px] font-normal text-ink outline-none select-none active:bg-hover-soft focus-visible:bg-hover-soft"
              >
                <Icon size={20} strokeWidth={1.75} className="shrink-0 text-ink-2" aria-hidden="true" />
                <span data-sentry-unmask="" className="min-w-0 flex-1 truncate">
                  {item.label}
                </span>
                <ChevronRight size={17} strokeWidth={1.65} className="shrink-0 text-ink-3" aria-hidden="true" />
              </button>
            );
          })}
        </GroupedCard>
      ))}

      {onLogout && (
        <GroupedCard mobile>
          <button
            type="button"
            disabled={isLoggingOut}
            onClick={() => setConfirmLogoutOpen(true)}
            className="relative flex min-h-[52px] w-full cursor-pointer items-center gap-3.5 px-4 py-3 text-left text-[15.5px] font-normal text-ink outline-none select-none active:bg-hover-soft focus-visible:bg-hover-soft disabled:opacity-45"
          >
            <LogOut size={20} strokeWidth={1.75} className="shrink-0 text-ink-2" aria-hidden="true" />
            <span data-sentry-unmask="" className="min-w-0 flex-1 truncate">
              {m.nav_logout()}
            </span>
          </button>
        </GroupedCard>
      )}
    </div>
  );

  return (
    <>
      <ModalShell
        open={open}
        onOpenChange={(next) => {
          if (!next) onClose();
        }}
        title={hideVisibleTitle ? null : <span data-sentry-unmask="">{headerTitle}</span>}
        ariaTitle={headerTitle}
        closeLabel={m.common_close()}
        scrollResetKey={isDenied ? `denied:${normalizedSection}` : (activeItem?.id ?? normalizedSection)}
        sidebar={sidebar}
        mobileLayout={isMobile}
        mobileView={mobileView}
        mobileIndexContent={mobileIndexContent}
        mobileIndexTitle={<span data-sentry-unmask="">{m.nav_settings()}</span>}
        onMobileBack={() => setMobileView('index')}
        mobileBackLabel={m.common_back()}
      >
        {open ? (
          isDenied ? (
            <SettingsAccessDeniedPanel onGoToAccount={() => handleSelectSection(DEFAULT_SETTINGS_SECTION)} />
          ) : activeItem ? (
            <SectionErrorBoundary
              key={activeItem.id}
              featureName={activeItem.id}
              resetKey={`${activeItem.id}:${sectionResetKey ?? ''}`}
            >
              <BorderlessFields value={true}>
                <Suspense fallback={<SectionSkeleton />}>{activeItem.render()}</Suspense>
              </BorderlessFields>
            </SectionErrorBoundary>
          ) : null
        ) : null}
      </ModalShell>

      {onLogout && (
        <AlertDialog
          open={confirmLogoutOpen}
          onOpenChange={(next) => {
            if (!next && isLoggingOut) return;
            setConfirmLogoutOpen(next);
          }}
          title={<span data-sentry-unmask="">{m.nav_logoutConfirmTitle()}</span>}
          description={<span data-sentry-unmask="">{m.nav_logoutConfirmDesc()}</span>}
          confirmLabel={m.nav_logout()}
          cancelLabel={m.common_cancel()}
          tone="danger"
          loading={isLoggingOut}
          onConfirm={() => void handleConfirmLogout()}
        />
      )}
    </>
  );
}
