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
  CalendarClock,
  Check,
  ChevronRight,
  CircleUserRound,
  Info,
  LogOut,
  Palette,
  Plug,
  Plus,
  ShieldAlert,
  SquareTerminal,
  Users,
  Wrench,
  type LucideIcon,
} from 'lucide-react';
import { Fragment, Suspense, useEffect, useEffectEvent, useMemo, useRef, useState, type ReactNode } from 'react';
import { hasFeatureRoleAccess, isMultiTenantDeployment, type FeatureRoleGate } from '#shared/auth/capabilities';
import { DEFAULT_SETTINGS_SECTION, type OssSettingsSection, type SettingsHrefQuery } from '#shared/deeplink/catalog';
import { useOptionalPortalLocation } from '#shared/deeplink/routerLocation';
import { useMessages, type PortalMessages } from '#shared/i18n';
import { SectionErrorBoundary } from '#shared/ui/SectionErrorBoundary';
import {
  LazyAboutSection,
  LazyAccountSection,
  LazyAppearanceSection,
  LazyMcpSection,
  LazyNotificationsPanel,
  LazyProvidersSection,
  LazySchedulesSection,
  LazyTenantSection,
  LazyWorkspacePage,
  McpSection,
  ProvidersSection,
  SchedulesSection,
  WorkspacesSection,
} from './RoutePrimitives';
import { buildCoreSettingsSearchEntries, type SettingsSearchEntry } from './settingsSearch';
import { SettingsSearchCombobox } from './SettingsSearchList';

export const CORE_SETTINGS_SECTION_IDS = [
  'team',
  'providers',
  'mcp',
  'schedules',
  'workspaces',
  'notifications',
  'account',
  'appearance',
  'about',
] as const satisfies readonly OssSettingsSection[];

export type CoreSettingsSectionId = (typeof CORE_SETTINGS_SECTION_IDS)[number];

interface SettingsNavItemBase {
  readonly id: string;
  readonly label: string;
  readonly icon: LucideIcon;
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

export interface SettingsSectionNavItem extends SettingsNavItemBase {
  readonly kind: 'section';
  /** Renders the section content inside SettingsOverlay's Suspense boundary. */
  readonly render: () => ReactNode;
}

export interface SettingsActionNavItem extends SettingsNavItemBase {
  readonly kind: 'action';
  /** Click handler for action-only navigation entries (for example launching a host modal instead of switching settings sections). */
  readonly onSelect: () => void;
}

export type SettingsNavItem = SettingsSectionNavItem | SettingsActionNavItem;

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
  readonly onSelectSection: (section: string, query?: SettingsHrefQuery) => void;
  /** Search entries indexed in the SettingsOverlay combobox. Defaults to core OSS entries when omitted. */
  readonly searchEntries?: readonly SettingsSearchEntry[];
  /** Invoked when a user selects a search result. Falls back to handling settings, route, and action destinations. */
  readonly onSelectSearchEntry?: (entry: SettingsSearchEntry) => void;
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

function isRenderableSection(item: SettingsNavItem): item is SettingsSectionNavItem {
  return item.kind === 'section';
}

const settingsRoot = 'portal-settings-root';

function settingsShortcut(event: KeyboardEvent) {
  if (event.defaultPrevented || event.isComposing || event.keyCode === 229 || event.altKey) return null;
  if (!event.metaKey && !event.ctrlKey) return event.key === '/' ? 'search' : null;
  if (event.shiftKey) return null;
  if (event.key === ',') return 'toggle';
  return event.key.toLowerCase() === 'k' ? 'search' : null;
}

export function canToggleSettings(event: KeyboardEvent, open: boolean) {
  if (settingsShortcut(event) !== 'toggle') return false;
  for (const dialog of document.querySelectorAll('[role="dialog"], [role="alertdialog"], dialog[open]')) {
    if (open && dialog.classList.contains(settingsRoot)) continue;
    if (dialog.matches('[data-closed], [data-ending-style]')) continue;
    if (!dialog.closest('[hidden], [inert], [aria-hidden="true"]')) return false;
  }
  return true;
}

function isEditableTarget(target: EventTarget | null): boolean {
  if (!(target instanceof HTMLElement)) {
    return false;
  }
  const tag = target.tagName;
  if (tag === 'INPUT' || tag === 'TEXTAREA' || tag === 'SELECT') {
    return true;
  }
  if (target.isContentEditable) {
    return true;
  }
  return Boolean(target.closest('[contenteditable=""], [contenteditable="true"], [contenteditable="plaintext-only"]'));
}

export function buildCoreSettingsGroups(m: PortalMessages): readonly SettingsNavGroup[] {
  return [
    {
      id: 'team',
      label: m.nav_groupTenant(),
      items: [
        {
          kind: 'section',
          id: 'team',
          label: m.nav_tenant(),
          icon: Users,
          render: () => <LazyTenantSection />,
          preload: () => void LazyTenantSection.preload(),
        },
        {
          kind: 'section',
          id: 'providers',
          label: m.chat_provider_title(),
          icon: Plug,
          render: () => <ProvidersSection />,
          preload: () => void LazyProvidersSection.preload(),
        },
        {
          kind: 'section',
          id: 'mcp',
          label: m.mcp_title(),
          icon: Wrench,
          render: () => <McpSection />,
          preload: () => void LazyMcpSection.preload(),
        },
        {
          kind: 'section',
          id: 'schedules',
          label: m.schedule_title(),
          icon: CalendarClock,
          render: () => <SchedulesSection />,
          preload: () => void LazySchedulesSection.preload(),
        },
        {
          kind: 'section',
          id: 'workspaces',
          label: m.settings_workspaces(),
          icon: SquareTerminal,
          render: () => <WorkspacesSection />,
          preload: () => void LazyWorkspacePage.preload(),
        },
      ],
    },
    {
      id: 'system',
      label: m.nav_groupSystem(),
      items: [
        {
          kind: 'section',
          id: 'account',
          label: m.nav_account(),
          icon: CircleUserRound,
          render: () => <LazyAccountSection />,
          preload: () => void LazyAccountSection.preload(),
        },
        {
          kind: 'section',
          id: 'notifications',
          label: m.nav_notifications(),
          icon: Bell,
          render: () => <LazyNotificationsPanel />,
          preload: () => void LazyNotificationsPanel.preload(),
        },
        {
          kind: 'section',
          id: 'appearance',
          label: m.nav_appearance(),
          icon: Palette,
          render: () => <LazyAppearanceSection />,
          preload: () => void LazyAppearanceSection.preload(),
        },
        {
          kind: 'section',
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

const EMPTY_TENANTS: readonly TenantMembership[] = [];
const EMPTY_SEARCH_ENTRIES: readonly SettingsSearchEntry[] = [];

export function SettingsOverlay({
  open,
  section,
  groups,
  capabilities,
  currentRole,
  onClose,
  onSelectSection,
  searchEntries,
  onSelectSearchEntry,
  sectionResetKey,
  initialMobileView = 'detail',
  onPreloadSettings,
  tenants = EMPTY_TENANTS,
  activeTenantId = null,
  onSwitchTenant,
  onCreateTenant,
  onLogout,
  loggingOut = false,
}: SettingsOverlayProps) {
  const m = useMessages();
  const location = useOptionalPortalLocation();
  const isMobile = useIsMobileViewport();
  const [confirmLogoutOpen, setConfirmLogoutOpen] = useState(false);
  const [logoutPending, setLogoutPending] = useState(false);
  const [searchQuery, setSearchQuery] = useState('');
  const searchInputRef = useRef<HTMLInputElement | null>(null);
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

  const defaultSearchEntries = useMemo(
    () =>
      searchEntries
        ? EMPTY_SEARCH_ENTRIES
        : buildCoreSettingsSearchEntries(m, { capabilities, currentRole, activeTenantId }),
    [activeTenantId, capabilities, currentRole, m, searchEntries],
  );
  const eligibleSearchEntries = useMemo(() => {
    const resolved = searchEntries ?? defaultSearchEntries;
    const deniedSectionIds = new Set(
      groups
        .flatMap((group) => group.items)
        .filter((item) => isSettingsItemDenied(item, capabilities, currentRole))
        .map((item) => item.id),
    );
    if (deniedSectionIds.size === 0) {
      return resolved;
    }
    return resolved.filter((entry) => {
      if (entry.destination.kind === 'settings') {
        return !deniedSectionIds.has(entry.sectionId) && !deniedSectionIds.has(entry.destination.section);
      }
      if (!entry.gate && deniedSectionIds.has(entry.sectionId)) {
        return false;
      }
      return true;
    });
  }, [capabilities, currentRole, defaultSearchEntries, groups, searchEntries]);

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
  const normalizedTenantKey = `${activeTenantId ?? ''}:${sectionResetKey ?? ''}`;
  const [mobileView, setMobileView] = useState<ModalShellMobileView>(() => initialMobileView);
  const [prevSync, setPrevSync] = useState<{
    readonly open: boolean;
    readonly section: string;
    readonly tenantKey: string;
  }>({
    open,
    section: normalizedSection,
    tenantKey: normalizedTenantKey,
  });
  if (open !== prevSync.open || normalizedSection !== prevSync.section || normalizedTenantKey !== prevSync.tenantKey) {
    const justOpened = open && !prevSync.open;
    const justClosed = !open && prevSync.open;
    const sectionChangedWhileOpen = open && prevSync.open && normalizedSection !== prevSync.section;
    const tenantChangedWhileOpen = open && prevSync.open && normalizedTenantKey !== prevSync.tenantKey;
    setPrevSync({ open, section: normalizedSection, tenantKey: normalizedTenantKey });
    if (justOpened) {
      setMobileView(initialMobileView);
      setSearchQuery('');
    } else if (justClosed) {
      setSearchQuery('');
    } else {
      if (tenantChangedWhileOpen) {
        setSearchQuery('');
      }
      if (sectionChangedWhileOpen) {
        setMobileView('detail');
      }
    }
  }

  const handleQuickFocusShortcut = useEffectEvent((event: KeyboardEvent) => {
    if (!open || confirmLogoutOpen || settingsShortcut(event) !== 'search') return;
    if (isEditableTarget(event.target) || isEditableTarget(document.activeElement)) {
      return;
    }
    const input = searchInputRef.current;
    if (!input || input.disabled || input.closest('[inert], [aria-hidden="true"]')) {
      return;
    }
    const activeDialog =
      document.activeElement instanceof HTMLElement
        ? document.activeElement.closest('[role="dialog"], [role="alertdialog"]')
        : null;
    if (activeDialog && !activeDialog.contains(input)) {
      return;
    }
    const openDialogs = Array.from(document.querySelectorAll('[role="dialog"], [role="alertdialog"]')).filter(
      (node) => !node.closest('[aria-hidden="true"], [inert]'),
    );
    const topDialog = openDialogs[openDialogs.length - 1];
    if (topDialog && !topDialog.contains(input)) {
      return;
    }
    event.preventDefault();
    input.focus();
    input.select();
  });

  useEffect(() => {
    if (!open) return undefined;
    window.addEventListener('keydown', handleQuickFocusShortcut);
    return () => window.removeEventListener('keydown', handleQuickFocusShortcut);
  }, [open]);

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

  function handleSelectSection(nextSection: string, query?: SettingsHrefQuery) {
    setMobileView('detail');
    if (query !== undefined) {
      onSelectSection(nextSection, query);
    } else {
      onSelectSection(nextSection);
    }
  }

  function handleActivateItem(item: SettingsNavItem) {
    if (item.kind === 'action') {
      item.onSelect();
      return;
    }
    handleSelectSection(item.id);
  }

  function handleSelectSearchEntry(entry: SettingsSearchEntry) {
    if (entry.destination.kind === 'settings') {
      setMobileView('detail');
    }
    if (onSelectSearchEntry) {
      onSelectSearchEntry(entry);
      return;
    }
    if (entry.destination.kind === 'settings') {
      onSelectSection(entry.destination.section, entry.destination.query);
      return;
    }
    if (entry.destination.kind === 'route') {
      location.navigateHref(entry.destination.href);
      onClose();
      return;
    }
    if (entry.destination.kind === 'action') {
      entry.destination.onSelect();
    }
  }

  const desktopNavGroups = (
    <>
      {visibleDesktopGroups.map((group, idx) => (
        <Fragment key={group.id}>
          {idx > 0 && <hr className="mx-2.5 my-2.5 h-px border-0 bg-line" />}
          <div className="flex flex-col gap-0.5">
            {group.items.map((item) => {
              const Icon = item.icon;
              const isActive = !isDenied && item.kind === 'section' && item.id === activeItem?.id;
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
    </>
  );

  const sidebar = (
    <SettingsSearchCombobox
      entries={eligibleSearchEntries}
      query={searchQuery}
      onQueryChange={setSearchQuery}
      onSelect={handleSelectSearchEntry}
      capabilities={capabilities}
      currentRole={currentRole}
      mobile={false}
      ref={searchInputRef}
      idleContent={desktopNavGroups}
    />
  );

  const mobileIndexSections = (
    <>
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
                    <Avatar
                      src={tenant.avatarUrl || null}
                      name={tenantName || undefined}
                      alt=""
                      shape="square"
                      size="xs"
                      className="size-5 shrink-0 text-[10px]"
                    />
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
    </>
  );

  const mobileIndexContent = (
    <SettingsSearchCombobox
      entries={eligibleSearchEntries}
      query={searchQuery}
      onQueryChange={setSearchQuery}
      onSelect={handleSelectSearchEntry}
      capabilities={capabilities}
      currentRole={currentRole}
      mobile
      ref={searchInputRef}
      className="mx-auto flex w-full max-w-[580px] flex-col gap-4"
      idleContent={mobileIndexSections}
    />
  );

  return (
    <>
      <ModalShell
        className={settingsRoot}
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
                <Suspense fallback={<SectionSkeleton />}>
                  {isMobile && mobileView !== 'detail' && activeItem.id === 'workspaces' ? null : activeItem.render()}
                </Suspense>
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
