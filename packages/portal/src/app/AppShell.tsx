import {
  Bell,
  Check,
  ChevronsUpDown,
  CircleUserRound,
  LayoutGrid,
  Menu as MenuIcon,
  PanelLeftClose,
  PanelLeftOpen,
  Settings,
  Users,
  X,
} from 'lucide-react';
import { useEffect, useState } from 'react';
import { NavLink, Outlet, useLocation, useNavigate } from 'react-router';
import memohLogoUrl from '#assets/memoh-logo.svg';
import { isMultiTenantDeployment } from '#shared/auth/capabilities';
import {
  useLogoutMutation,
  useMeQuery,
  useMyTeamsQuery,
  useSiteMetaQuery,
  useSwitchTeam,
  useUnreadCountQuery,
} from '#shared/auth/useAuth';
import { isExtensionAllowed, usePortalExtensions } from '#shared/extensions/types';
import { useI18n } from '#shared/i18n';
import { cn } from '#shared/lib/cn';
import { formatBadgeCount } from '#shared/lib/format';
import { useActiveTeamId } from '#shared/session/teamStore';
import { Badge, IconButton, Menu, MenuContent, MenuItem, MenuTrigger } from '#shared/ui';
import { CORE_SETTINGS_SECTION_IDS, SettingsOverlay } from './SettingsOverlay';
import { UserAccountMenu } from './UserAccountMenu';

function parseSettingsPath(
  pathname: string,
  allowedSections: ReadonlySet<string>,
): { readonly open: boolean; readonly section: string } {
  if (pathname === '/settings' || pathname === '/settings/') {
    return { open: true, section: 'account' };
  }
  if (pathname.startsWith('/settings/')) {
    const raw = pathname.slice('/settings/'.length).split('/')[0] ?? '';
    if (allowedSections.has(raw)) {
      return { open: true, section: raw };
    }
    return { open: true, section: 'account' };
  }
  return { open: false, section: 'account' };
}

export function AppShell() {
  const { m, locale } = useI18n();
  const location = useLocation();
  const navigate = useNavigate();
  const extensions = usePortalExtensions();

  const siteMetaQuery = useSiteMetaQuery();
  const meQuery = useMeQuery();
  const teamsQuery = useMyTeamsQuery();
  const unreadQuery = useUnreadCountQuery();
  const activeTeamId = useActiveTeamId();
  const switchTeam = useSwitchTeam();
  const logoutMutation = useLogoutMutation();

  const [collapsed, setCollapsed] = useState(false);
  const [mobileNavPath, setMobileNavPath] = useState<string | null>(null);
  const mobileOpen = mobileNavPath === location.pathname;

  const capabilities = siteMetaQuery.data?.capabilities;
  const teams = teamsQuery.data?.items ?? [];
  const activeMembership = teams.find((item) => item.team?.id === activeTeamId) ?? teams[0];
  const currentRole = activeMembership?.member?.role;
  const activeTeamName = activeMembership?.team?.displayName || activeMembership?.team?.slug || m.nav.noTeam;
  const multiTenant = isMultiTenantDeployment(capabilities);
  const unreadBadge = formatBadgeCount(unreadQuery.data?.unreadCount);

  const allowedPluginSections = extensions.settingsSections.filter((item) =>
    isExtensionAllowed(item, capabilities, currentRole),
  );
  const allowedSectionIds = new Set<string>([
    ...CORE_SETTINGS_SECTION_IDS,
    ...allowedPluginSections.map((item) => item.id),
  ]);
  const settingsState = parseSettingsPath(location.pathname, allowedSectionIds);

  const visibleTopBanners = extensions.topBanners.filter((banner) =>
    isExtensionAllowed(banner, capabilities, currentRole),
  );
  const visiblePluginPrimaryNav = extensions.primaryNavItems.filter((item) =>
    isExtensionAllowed(item, capabilities, currentRole),
  );
  const sidebarPluginSections = allowedPluginSections.filter((item) => Boolean(item.showInSidebarShortcut));

  useEffect(() => {
    function onKeyDown(event: KeyboardEvent) {
      if ((event.metaKey || event.ctrlKey) && event.key === ',') {
        event.preventDefault();
        if (settingsState.open) {
          void navigate('/');
        } else {
          void navigate('/settings/account');
        }
      }
    }
    window.addEventListener('keydown', onKeyDown);
    return () => window.removeEventListener('keydown', onKeyDown);
  }, [navigate, settingsState.open]);

  function openSettings(section = 'account') {
    setMobileNavPath(null);
    void navigate(`/settings/${section}`);
  }

  function closeSettings() {
    void navigate('/', { replace: true });
  }

  const primaryNav = [
    { id: 'workspace', to: '/', label: m.nav.workspace, icon: LayoutGrid, badge: null as string | null, end: true },
    {
      id: 'notifications',
      to: '/notifications',
      label: m.nav.notifications,
      icon: Bell,
      badge: unreadBadge,
      end: false,
    },
    ...visiblePluginPrimaryNav.map((item) => ({
      id: item.id,
      to: item.to,
      label: item.getLabel(locale),
      icon: item.icon,
      badge: null as string | null,
      end: false,
    })),
  ];

  const platformSettingsNav = [
    { section: 'team', label: m.nav.team, icon: Users },
    ...sidebarPluginSections.map((item) => ({
      section: item.id,
      label: item.getLabel(locale),
      icon: item.icon,
    })),
    { section: 'account', label: m.nav.account, icon: CircleUserRound },
  ];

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
              onClick={() => void navigate('/')}
              className="flex min-w-0 cursor-pointer items-center gap-2 rounded-[var(--radius-item)] px-1.5 py-1 text-left outline-none hover:bg-rail-hover"
            >
              <img src={memohLogoUrl} alt="" aria-hidden="true" className="size-6 shrink-0" />
              <span className="truncate text-[14.5px] font-semibold tracking-[-0.02em] text-ink">
                {m.common.appName}
              </span>
              <Badge tone="neutral" className="text-[10.5px]">
                2.0
              </Badge>
            </button>
          )}
          {isMobileDrawer ? (
            <IconButton label={m.common.close} size="sm" onClick={() => setMobileNavPath(null)}>
              <X size={16} />
            </IconButton>
          ) : (
            <IconButton
              label={isNarrow ? m.nav.expandSidebar : m.nav.collapseSidebar}
              size="sm"
              onClick={() => setCollapsed((prev) => !prev)}
            >
              {isNarrow ? <PanelLeftOpen size={16} /> : <PanelLeftClose size={16} />}
            </IconButton>
          )}
        </div>

        {!isNarrow && multiTenant && teams.length > 0 && (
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

        <div className="min-h-0 flex-1 overflow-y-auto px-2 py-1">
          <div className="flex flex-col gap-0.5">
            {primaryNav.map((item) => {
              const Icon = item.icon;
              return (
                <NavLink
                  key={item.id}
                  to={item.to}
                  end={item.end}
                  title={isNarrow ? item.label : undefined}
                  onClick={() => setMobileNavPath(null)}
                  className={({ isActive }) =>
                    cn(
                      'flex h-9 items-center gap-2.5 rounded-[var(--radius-item)] px-2.5 text-[13.5px] transition-colors outline-none select-none',
                      isNarrow && 'justify-center px-0',
                      isActive && !settingsState.open
                        ? 'bg-rail-selected font-medium text-ink'
                        : 'text-sidebar-ink hover:bg-rail-hover hover:text-ink',
                    )
                  }
                >
                  <Icon size={16} strokeWidth={1.75} className="shrink-0" aria-hidden="true" />
                  {!isNarrow && <span className="min-w-0 flex-1 truncate">{item.label}</span>}
                  {!isNarrow && item.badge && <Badge tone="accent">{item.badge}</Badge>}
                </NavLink>
              );
            })}
          </div>

          <hr className="mx-2 my-2.5 border-0 border-t border-line" />

          {!isNarrow && (
            <div className="px-2.5 pb-1 text-[11px] font-medium text-ink-3 select-none">{m.nav.groupWorkspace}</div>
          )}
          <div className="flex flex-col gap-0.5">
            {platformSettingsNav.map((item) => {
              const Icon = item.icon;
              const active = settingsState.open && settingsState.section === item.section;
              return (
                <button
                  key={item.section}
                  type="button"
                  title={isNarrow ? item.label : undefined}
                  onClick={() => openSettings(item.section)}
                  className={cn(
                    'flex h-9 w-full cursor-pointer items-center gap-2.5 rounded-[var(--radius-item)] px-2.5 text-left text-[13.5px] transition-colors outline-none select-none',
                    isNarrow && 'justify-center px-0',
                    active
                      ? 'bg-rail-selected font-medium text-ink'
                      : 'text-sidebar-ink hover:bg-rail-hover hover:text-ink',
                  )}
                >
                  <Icon size={16} strokeWidth={1.75} className="shrink-0" aria-hidden="true" />
                  {!isNarrow && <span className="min-w-0 flex-1 truncate">{item.label}</span>}
                </button>
              );
            })}
          </div>
        </div>

        <div
          className={cn(
            'flex shrink-0 items-center border-t border-line/70 px-2.5 py-2.5',
            isNarrow ? 'justify-center' : 'justify-between gap-2',
          )}
        >
          <UserAccountMenu
            user={meQuery.data?.user}
            teams={teams}
            activeTeamId={activeTeamId}
            capabilities={capabilities}
            currentRole={currentRole}
            collapsed={isNarrow}
            onSwitchTeam={switchTeam}
            onOpenSettings={openSettings}
            onOpenNotifications={() => {
              setMobileNavPath(null);
              void navigate('/notifications');
            }}
            onLogout={() => logoutMutation.mutate()}
            loggingOut={logoutMutation.isPending}
          />
          {!isNarrow && (
            <IconButton label={m.nav.settings} size="sm" onClick={() => openSettings('account')}>
              <Settings size={16} strokeWidth={1.7} />
            </IconButton>
          )}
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
        <header className="flex h-12 shrink-0 items-center justify-between gap-2 border-b border-line bg-surface px-3 md:hidden">
          <div className="flex min-w-0 items-center gap-2">
            <IconButton label={m.nav.expandSidebar} size="sm" onClick={() => setMobileNavPath(location.pathname)}>
              <MenuIcon size={17} />
            </IconButton>
            <img src={memohLogoUrl} alt="" aria-hidden="true" className="size-5 shrink-0" />
            <span className="truncate text-[14px] font-medium text-ink">{activeTeamName}</span>
          </div>
          <IconButton label={m.nav.settings} size="sm" onClick={() => openSettings('account')}>
            <Settings size={16} />
          </IconButton>
        </header>

        {visibleTopBanners.map((banner) => {
          const BannerComponent = banner.Component;
          return <BannerComponent key={banner.id} />;
        })}

        <main className="min-h-0 flex-1 overflow-y-auto">
          <Outlet />
        </main>
      </div>

      <SettingsOverlay
        open={settingsState.open}
        section={settingsState.section}
        capabilities={capabilities}
        currentRole={currentRole}
        onClose={closeSettings}
        onSelectSection={(next) => openSettings(next)}
      />
    </div>
  );
}
