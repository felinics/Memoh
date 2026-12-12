import type { SiteCapabilities } from '@memoh/api-sdk';
import { Badge, IconButton, Menu, MenuContent, MenuItem, MenuTrigger, Tooltip, cn } from '@memoh/ui';
import { Outlet, useLocation, useNavigate } from '@tanstack/react-router';
import { Check, ChevronsUpDown, Menu as MenuIcon, PanelLeftClose, PanelLeftOpen, X } from 'lucide-react';
import { useEffect, useState, type ReactNode } from 'react';
import memohLogoUrl from '#assets/memoh-logo.svg';
import { isMultiTenantDeployment } from '#shared/auth/capabilities';
import {
  useLogoutMutation,
  useMeQuery,
  usePortalAccess,
  useSwitchTeam,
  useUnreadCountQuery,
} from '#shared/auth/useAuth';
import { useMessages } from '#shared/i18n';
import { formatBadgeCount } from '#shared/lib/format';
import { buildSettingsHash, parseSettingsHash } from '#shared/lib/settingsHash';
import { OfflineBanner } from './OfflineBanner';
import { SettingsOverlay, useCoreSettingsGroups, type SettingsNavGroup } from './SettingsOverlay';
import { UserAccountMenu } from './UserAccountMenu';

export interface AppShellSlotContext {
  readonly openSettings: (section?: string) => void;
  readonly closeSettings: () => void;
  readonly capabilities: SiteCapabilities | undefined;
  readonly currentRole: string | undefined;
  readonly activeTeamId: string | null;
}

export interface AppShellSettingsContext extends AppShellSlotContext {
  readonly coreGroups: readonly SettingsNavGroup[];
}

export interface AppShellFrameProps {
  /** Optional top banners rendered above <main> (e.g. site announcements). */
  readonly topBanners?: ReactNode | ((ctx: AppShellSlotContext) => ReactNode);
  /** Optional extra menu items rendered in UserAccountMenu directly above Notifications. */
  readonly userMenuItems?: ReactNode | ((ctx: AppShellSlotContext) => ReactNode);
  /**
   * Settings groups rendered inside SettingsOverlay.
   * Defaults to core OSS settings groups when omitted.
   */
  readonly settingsGroups?:
    | readonly SettingsNavGroup[]
    | ((ctx: AppShellSettingsContext) => readonly SettingsNavGroup[]);
  /** Optional main region override; defaults to TanStack Router <Outlet />. */
  readonly children?: ReactNode;
  /** Optional hook invoked when switching teams from the shell. */
  readonly onTeamChanged?: (teamId: string) => void;
  /** Optional hook invoked after logging out from the shell. */
  readonly onLoggedOut?: () => void;
}

export function AppShellFrame({
  topBanners,
  userMenuItems,
  settingsGroups,
  children,
  onTeamChanged,
  onLoggedOut,
}: AppShellFrameProps = {}) {
  const m = useMessages();
  const location = useLocation();
  const navigate = useNavigate();

  const { capabilities, teams, activeTeamId, activeMembership, currentRole } = usePortalAccess();
  const meQuery = useMeQuery();
  const unreadQuery = useUnreadCountQuery();
  const switchTeam = useSwitchTeam({ onTeamChanged });
  const logoutMutation = useLogoutMutation({ onLoggedOut });
  const coreGroups = useCoreSettingsGroups();

  const [collapsed, setCollapsed] = useState(false);
  const [mobileNavPath, setMobileNavPath] = useState<string | null>(null);
  const mobileOpen = mobileNavPath === location.pathname;

  const activeTeamName = activeMembership?.team?.displayName || activeMembership?.team?.slug || m.nav_noTeam();
  const showTeamSwitcher = isMultiTenantDeployment(capabilities) && teams.length > 1;
  const unreadBadge = formatBadgeCount(unreadQuery.data?.unreadCount);

  const baseHref = `${location.pathname}${location.searchStr}`;

  function openSettings(section = 'account') {
    setMobileNavPath(null);
    const currentOpen = parseSettingsHash(location.hash).open;
    void navigate({
      href: `${baseHref}#${buildSettingsHash(section)}`,
      replace: currentOpen,
    });
  }

  function closeSettings() {
    void navigate({ href: baseHref, replace: true });
  }

  const slotContext: AppShellSlotContext = {
    openSettings,
    closeSettings,
    capabilities,
    currentRole,
    activeTeamId,
  };

  const resolvedSettingsGroups =
    typeof settingsGroups === 'function'
      ? settingsGroups({ ...slotContext, coreGroups })
      : (settingsGroups ?? coreGroups);

  const allowedSectionIds = new Set<string>(
    resolvedSettingsGroups.flatMap((group) => group.items.map((item) => item.id)),
  );
  const settingsState = parseSettingsHash(location.hash, allowedSectionIds);

  const renderedTopBanners = typeof topBanners === 'function' ? topBanners(slotContext) : topBanners;
  const renderedUserMenuItems = typeof userMenuItems === 'function' ? userMenuItems(slotContext) : userMenuItems;

  useEffect(() => {
    function onKeyDown(event: KeyboardEvent) {
      if ((event.metaKey || event.ctrlKey) && event.key === ',') {
        event.preventDefault();
        if (settingsState.open) {
          void navigate({ href: baseHref, replace: true });
        } else {
          void navigate({ href: `${baseHref}#${buildSettingsHash('account')}` });
        }
      }
    }
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [baseHref, navigate, settingsState.open]);

  const sidebarContent = (isMobileDrawer: boolean) => {
    const isNarrow = !isMobileDrawer && collapsed;
    return (
      <div className="flex h-full min-h-0 flex-col bg-rail text-sidebar-ink">
        <div
          className={cn(
            'flex h-[54px] shrink-0 items-center px-2.5',
            isNarrow ? 'justify-center' : 'justify-between gap-2',
          )}
        >
          {!isNarrow && (
            <button
              type="button"
              onClick={() => void navigate({ to: '/' })}
              className="flex min-w-0 cursor-pointer items-center gap-2 rounded-[var(--radius-item)] px-1.5 py-1 text-left outline-none hover:bg-rail-hover"
            >
              <img src={memohLogoUrl} alt="" aria-hidden="true" data-sentry-unblock="" className="size-6 shrink-0" />
              <span data-sentry-unmask="" className="truncate text-[14.5px] font-semibold tracking-[-0.02em] text-ink">
                {m.common_appName()}
              </span>
              <Badge tone="neutral" data-sentry-unmask="" className="text-[10.5px]">
                2.0
              </Badge>
            </button>
          )}
          {isMobileDrawer ? (
            <IconButton label={m.common_close()} size="sm" onClick={() => setMobileNavPath(null)}>
              <X size={16} />
            </IconButton>
          ) : (
            <Tooltip label={isNarrow ? m.nav_expandSidebar() : m.nav_collapseSidebar()} side="right">
              <IconButton
                label={isNarrow ? m.nav_expandSidebar() : m.nav_collapseSidebar()}
                size="sm"
                onClick={() => setCollapsed((prev) => !prev)}
              >
                {isNarrow ? <PanelLeftOpen size={16} /> : <PanelLeftClose size={16} />}
              </IconButton>
            </Tooltip>
          )}
        </div>

        {!isNarrow && showTeamSwitcher && (
          <div className="shrink-0 px-2.5 pb-2">
            <Menu>
              <MenuTrigger
                render={
                  <button
                    type="button"
                    className="flex h-9 w-full cursor-pointer items-center justify-between gap-2 rounded-[var(--radius-item)] border border-line bg-surface/70 px-2.5 text-left text-[13px] font-medium text-ink transition-colors outline-none hover:bg-rail-hover focus-visible:ring-2 focus-visible:ring-accent/40"
                  >
                    <span className="min-w-0 truncate">{activeTeamName}</span>
                    <ChevronsUpDown size={14} className="shrink-0 text-ink-3" />
                  </button>
                }
              />
              <MenuContent side="bottom" align="start" className="w-56">
                {teams.map((entry) => {
                  const team = entry.team;
                  if (!team) return null;
                  const active = team.id === activeTeamId;
                  return (
                    <MenuItem
                      key={team.id}
                      trailing={active ? <Check size={14} className="text-accent" /> : undefined}
                      onClick={() => {
                        if (!active) switchTeam(team.id);
                      }}
                    >
                      {team.displayName || team.slug}
                    </MenuItem>
                  );
                })}
              </MenuContent>
            </Menu>
          </div>
        )}

        {/* Reserved workspace/sessions rail region for upcoming conversation and bot modules. */}
        <div className="min-h-0 flex-1 overflow-y-auto px-2 py-1" data-slot="sidebar-workspace-rail" />

        <div className={cn('flex shrink-0 items-center px-2.5 py-2.5', isNarrow ? 'justify-center' : 'justify-start')}>
          <UserAccountMenu
            user={meQuery.data?.user}
            teams={teams}
            activeTeamId={activeTeamId}
            capabilities={capabilities}
            unreadBadge={unreadBadge}
            collapsed={isNarrow}
            extraMenuItems={renderedUserMenuItems}
            onSwitchTeam={switchTeam}
            onOpenSettings={openSettings}
            onLogout={async () => {
              try {
                await logoutMutation.mutateAsync();
              } catch {
                // Cleanup and redirect are handled in useLogoutMutation.onSettled.
              }
            }}
            loggingOut={logoutMutation.isPending}
          />
        </div>
      </div>
    );
  };

  return (
    <div className="flex h-dvh w-full overflow-hidden bg-page text-ink">
      <aside
        className={cn(
          'hidden h-full shrink-0 border-r border-line transition-[width] duration-200 md:block',
          collapsed ? 'w-[60px]' : 'w-[248px]',
        )}
      >
        {sidebarContent(false)}
      </aside>

      {mobileOpen && (
        <div className="fixed inset-0 z-40 flex md:hidden">
          <div className="fixed inset-0 bg-scrim" onClick={() => setMobileNavPath(null)} aria-hidden="true" />
          <aside className="relative z-50 h-full w-[272px] max-w-[85vw] border-r border-line shadow-[var(--modal-shadow)]">
            {sidebarContent(true)}
          </aside>
        </div>
      )}

      <div className="flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden">
        <header className="flex h-12 shrink-0 items-center gap-2 border-b border-line bg-surface px-3 md:hidden">
          <IconButton label={m.nav_expandSidebar()} size="sm" onClick={() => setMobileNavPath(location.pathname)}>
            <MenuIcon size={17} />
          </IconButton>
          <img src={memohLogoUrl} alt="" aria-hidden="true" data-sentry-unblock="" className="size-5 shrink-0" />
          <span data-sentry-unmask="" className="truncate text-[14px] font-medium text-ink">
            {m.common_appName()}
          </span>
        </header>

        <OfflineBanner />

        {renderedTopBanners}

        <main className="min-h-0 flex-1 overflow-y-auto">{children ?? <Outlet />}</main>
      </div>

      <SettingsOverlay
        open={settingsState.open}
        section={settingsState.section}
        groups={resolvedSettingsGroups}
        sectionResetKey={activeTeamId ?? ''}
        onClose={closeSettings}
        onSelectSection={(next) => openSettings(next)}
      />
    </div>
  );
}
