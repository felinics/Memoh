import type { SiteCapabilities } from '@memoh/api-sdk';
import { IconButton, Tooltip, cn, useIsMobileViewport, type ModalShellMobileView } from '@memoh/ui';
import { useQueryClient } from '@tanstack/react-query';
import { Link, Outlet, useNavigate, useRouterState } from '@tanstack/react-router';
import { Menu as MenuIcon, MessageCircle, PanelLeftClose, PanelLeftOpen, X } from 'lucide-react';
import { useEffect, useEffectEvent, useLayoutEffect, useRef, useState, type ReactNode, type RefObject } from 'react';
import { toast } from 'sonner';
import memohLogoUrl from '#assets/memoh-logo.svg';
import { PasskeyEnrollPrompt } from '#features/account/PasskeyEnrollPrompt';
import { RecoveryCodesDialog } from '#features/account/RecoveryCodesDialog';
import { ChatSessions, useChatSessions } from '#features/chat/ChatSessions';
import { ConversationBrowser } from '#features/chat/ConversationBrowser';
import { accountClient } from '#shared/api/clients';
import { portalQueryKeys } from '#shared/api/queryKeys';
import { FEATURE_IAM_PASSKEY, hasSiteFeature } from '#shared/auth/capabilities';
import {
  useLogoutMutation,
  useMeQuery,
  usePortalAccess,
  useSwitchTenant,
  useUnreadCountQuery,
} from '#shared/auth/useAuth';
import {
  DEFAULT_SETTINGS_SECTION,
  PORTAL_ROUTE_PATHS,
  ossPortalHref,
  parseSettingsPathname,
  type SettingsHrefQuery,
} from '#shared/deeplink/catalog';
import { useMessages } from '#shared/i18n';
import { formatBadgeCount } from '#shared/lib/format';
import {
  isConditionalCreationAvailable,
  performConditionalPasskeyRegistration,
  supportsWebAuthn,
} from '#shared/lib/webauthn';
import {
  clearPendingConditionalPasskeyUpgrade,
  hasPendingConditionalPasskeyUpgrade,
} from '#shared/session/conditionalPasskeyUpgrade';
import { subscribePortalSessionEnded } from '#shared/session/sessionSync';
import { useActiveTenantUserId } from '#shared/session/tenantStore';
import { OfflineBanner } from './OfflineBanner';
import { isLegacyWorkspacePathname, preloadCoreSettingsSections, useChatAccess } from './RoutePrimitives';
import { SettingsOverlay, canToggleSettings, useCoreSettingsGroups, type SettingsNavGroup } from './SettingsOverlay';
import { useCoreSettingsSearchEntries, type SettingsSearchEntry } from './settingsSearch';
import { UserAccountMenu } from './UserAccountMenu';

export interface AppShellSlotContext {
  readonly openSettings: (section?: string, query?: SettingsHrefQuery) => void;
  readonly closeSettings: () => void;
  readonly capabilities: SiteCapabilities | undefined;
  readonly currentRole: string | undefined;
  readonly activeTenantId: string | null;
}

export interface AppShellSettingsContext extends AppShellSlotContext {
  readonly coreGroups: readonly SettingsNavGroup[];
}

export interface AppShellSettingsSearchContext extends AppShellSlotContext {
  readonly coreEntries: readonly SettingsSearchEntry[];
}

export interface AppShellFrameProps {
  /** Optional top banners rendered above <main> (e.g. site announcements). */
  readonly topBanners?: ReactNode | ((ctx: AppShellSlotContext) => ReactNode);
  /** Optional extra menu items rendered in UserAccountMenu directly above Notifications. */
  readonly userMenuItems?: ReactNode | ((ctx: AppShellSlotContext) => ReactNode);
  /** Optional host-composed menu items rendered inside the Help & support submenu above About. */
  readonly userMenuSupportItems?: ReactNode | ((ctx: AppShellSlotContext) => ReactNode);
  /**
   * Settings groups rendered inside SettingsOverlay.
   * Defaults to core OSS settings groups when omitted.
   */
  readonly settingsGroups?:
    | readonly SettingsNavGroup[]
    | ((ctx: AppShellSettingsContext) => readonly SettingsNavGroup[]);
  /**
   * Search entries indexed inside SettingsOverlay.
   * Defaults to core OSS settings search entries when omitted.
   */
  readonly settingsSearchEntries?:
    | readonly SettingsSearchEntry[]
    | ((ctx: AppShellSettingsSearchContext) => readonly SettingsSearchEntry[]);
  /** Optional host-composed overlay dialogs rendered alongside SettingsOverlay. */
  readonly extraOverlays?: ReactNode | ((ctx: AppShellSlotContext) => ReactNode);
  /** Optional main region override; defaults to TanStack Router <Outlet />. */
  readonly children?: ReactNode;
  /** Optional hook invoked on settings trigger hover/focus or overlay open to preload host sections. */
  readonly onPreloadSettings?: () => void;
}

const noop = () => undefined;

/**
 * Gives the mobile navigation drawer modal keyboard semantics: focus moves into the drawer while it is
 * open, Escape dismisses it, and focus returns to the element that opened it once it closes, so keyboard
 * and screen-reader focus never stays behind the scrim.
 */
function useModalDrawer(open: boolean, panel: RefObject<HTMLElement | null>, onDismiss: () => void) {
  useLayoutEffect(() => {
    const drawer = panel.current;
    if (!open || !drawer) return noop;
    const opener = document.activeElement;
    drawer.focus({ preventScroll: true });
    return () => {
      // The main column drops `inert` in this same commit; wait for it before restoring focus there.
      queueMicrotask(() => {
        const active = document.activeElement;
        if (active && active !== document.body && !drawer.contains(active)) return;
        if (opener instanceof HTMLElement && opener.isConnected) opener.focus({ preventScroll: true });
      });
    };
  }, [open, panel]);

  const dismiss = useEffectEvent(onDismiss);
  useEffect(() => {
    const drawer = panel.current;
    if (!open || !drawer) return noop;
    // A native listener on the drawer only sees keys pressed inside its DOM subtree; portaled popups
    // (menus, confirm dialogs) opened from the drawer keep handling their own Escape.
    function onKeyDown(event: KeyboardEvent) {
      if (event.key !== 'Escape' || event.defaultPrevented) return;
      event.stopPropagation();
      dismiss();
    }
    drawer.addEventListener('keydown', onKeyDown);
    return () => drawer.removeEventListener('keydown', onKeyDown);
  }, [open, panel]);
}

export function AppShellFrame({
  topBanners,
  userMenuItems,
  userMenuSupportItems,
  settingsGroups,
  settingsSearchEntries,
  extraOverlays,
  children,
  onPreloadSettings,
}: AppShellFrameProps = {}) {
  const m = useMessages();
  // Subscribe only to pathname and non-settings href so search changes (?tab=, ?modal=, ?focus=)
  // inside SettingsOverlay do not re-render the outer shell or sidebar.
  const pathname = useRouterState({
    select: (state) => state.location.pathname,
  });
  const nonSettingsHref = useRouterState({
    select: (state) => {
      if (
        parseSettingsPathname(state.location.pathname).isSettingsRoute ||
        isLegacyWorkspacePathname(state.location.pathname)
      ) {
        return null;
      }
      return state.location.href || '/';
    },
  });
  const navigate = useNavigate();
  const queryClient = useQueryClient();

  const access = usePortalAccess();
  const { capabilities, tenants, activeTenantId, currentRole } = access;
  const activeTenantUserId = useActiveTenantUserId();
  const meQuery = useMeQuery();
  const unreadQuery = useUnreadCountQuery();
  const switchTenant = useSwitchTenant();
  const logoutMutation = useLogoutMutation();
  const coreGroups = useCoreSettingsGroups();
  const coreSearchEntries = useCoreSettingsSearchEntries({ capabilities, currentRole, activeTenantId });

  const authenticatedUserId = meQuery.data?.user?.id?.trim() ?? '';
  const sectionResetKey = `${authenticatedUserId}:${activeTenantUserId ?? ''}:${activeTenantId ?? ''}`;
  const capabilitiesLoaded = capabilities !== undefined;
  const passkeyFeatureEnabled = hasSiteFeature(capabilities, FEATURE_IAM_PASSKEY);
  const [conditionalUpgradeRecoveryCodes, setConditionalUpgradeRecoveryCodes] = useState<string[] | null>(null);
  const [conditionalUpgradePending, setConditionalUpgradePending] = useState<boolean>(() =>
    hasPendingConditionalPasskeyUpgrade(),
  );

  const notifyPasskeyUpgradeSaved = useEffectEvent(() => {
    toast.success(m.common_saved());
  });

  useEffect(() => {
    if (!authenticatedUserId || !capabilitiesLoaded) {
      return undefined;
    }
    if (!hasPendingConditionalPasskeyUpgrade(authenticatedUserId)) {
      clearPendingConditionalPasskeyUpgrade();
      setConditionalUpgradePending(false);
      return undefined;
    }
    if (!passkeyFeatureEnabled || !supportsWebAuthn()) {
      clearPendingConditionalPasskeyUpgrade();
      setConditionalUpgradePending(false);
      return undefined;
    }

    const controller = new AbortController();
    let canceled = false;
    setConditionalUpgradePending(true);

    void (async () => {
      try {
        const available = await isConditionalCreationAvailable();
        if (canceled || controller.signal.aborted) {
          return;
        }
        clearPendingConditionalPasskeyUpgrade();
        if (!available) {
          return;
        }
        const mfaStatus = await accountClient.getMFAStatus({});
        if (canceled || controller.signal.aborted || mfaStatus.passkeyCount > 0) {
          return;
        }
        const beginResp = await accountClient.beginPasskeyRegistration({});
        if (canceled || controller.signal.aborted) {
          return;
        }
        const attestationJson = await performConditionalPasskeyRegistration(beginResp.optionsJson, controller.signal);
        if (!attestationJson || canceled || controller.signal.aborted) {
          return;
        }
        const finishResp = await accountClient.finishPasskeyRegistration({
          challengeId: beginResp.challengeId,
          nickname: '',
          credentialCreationResponseJson: attestationJson,
          requireLoginMfa: false,
        });
        void queryClient.invalidateQueries({ queryKey: portalQueryKeys.passkeys });
        if (!canceled && finishResp.recoveryCodes.length > 0) {
          setConditionalUpgradeRecoveryCodes([...finishResp.recoveryCodes]);
          notifyPasskeyUpgradeSaved();
        }
        await queryClient.invalidateQueries({ queryKey: portalQueryKeys.mfaStatus });
      } catch {
        // Best-effort post-login passkey upgrade; silently ignore declines, aborts, or unavailable ceremonies.
      } finally {
        if (!canceled) {
          setConditionalUpgradePending(false);
        }
      }
    })();

    return () => {
      canceled = true;
      controller.abort();
    };
  }, [authenticatedUserId, capabilitiesLoaded, passkeyFeatureEnabled, queryClient]);

  const [collapsed, setCollapsed] = useState(false);
  const mobile = useIsMobileViewport();
  const [mobileNavPath, setMobileNavPath] = useState<string | null>(null);
  const [settingsMobileInitialView, setSettingsMobileInitialView] = useState<ModalShellMobileView>('detail');
  const mobileOpen = mobile && mobileNavPath === pathname;
  const chatAccess = useChatAccess(access);
  const chats = useChatSessions(
    chatAccess === 'active',
    pathname === PORTAL_ROUTE_PATHS.settingsSchedules || (mobile ? mobileOpen : !collapsed),
  );
  const mobileDrawerRef = useRef<HTMLDialogElement>(null);
  useModalDrawer(mobileOpen, mobileDrawerRef, () => setMobileNavPath(null));

  const unreadBadge = formatBadgeCount(unreadQuery.data?.unreadCount);

  const settingsRoute = parseSettingsPathname(pathname);
  const settingsOpen = settingsRoute.isSettingsRoute;
  const activeSettingsSection = settingsRoute.section ?? DEFAULT_SETTINGS_SECTION;

  const [lastNonSettingsState, setLastNonSettingsState] = useState<{
    readonly resetKey: string;
    readonly href: string;
  }>(() => ({
    resetKey: sectionResetKey,
    href: nonSettingsHref ?? '/',
  }));
  useEffect(() => {
    return subscribePortalSessionEnded(() => {
      clearPendingConditionalPasskeyUpgrade();
      setLastNonSettingsState({
        resetKey: '',
        href: '/',
      });
    });
  }, []);
  const lastNonSettingsHref = lastNonSettingsState.resetKey === sectionResetKey ? lastNonSettingsState.href : '/';
  if (lastNonSettingsState.resetKey !== sectionResetKey) {
    setLastNonSettingsState({
      resetKey: sectionResetKey,
      href: nonSettingsHref ?? '/',
    });
  } else if (nonSettingsHref !== null && nonSettingsHref !== lastNonSettingsState.href) {
    setLastNonSettingsState({
      resetKey: sectionResetKey,
      href: nonSettingsHref,
    });
  }

  function handlePreloadSettings() {
    preloadCoreSettingsSections();
    onPreloadSettings?.();
  }

  function openSettings(section?: string, query?: SettingsHrefQuery) {
    setMobileNavPath(null);
    setSettingsMobileInitialView(section === undefined ? 'index' : 'detail');
    void navigate({
      href: ossPortalHref.settings(section ?? DEFAULT_SETTINGS_SECTION, query),
      replace: settingsOpen,
    });
  }

  function closeSettings() {
    setSettingsMobileInitialView('detail');
    void navigate({
      href: lastNonSettingsHref || '/',
      replace: true,
    });
  }

  const slotContext: AppShellSlotContext = {
    openSettings,
    closeSettings,
    capabilities,
    currentRole,
    activeTenantId,
  };

  const resolvedSettingsGroups =
    typeof settingsGroups === 'function'
      ? settingsGroups({ ...slotContext, coreGroups })
      : (settingsGroups ?? coreGroups);

  const resolvedSettingsSearchEntries =
    typeof settingsSearchEntries === 'function'
      ? settingsSearchEntries({ ...slotContext, coreEntries: coreSearchEntries })
      : (settingsSearchEntries ?? coreSearchEntries);

  function handleSelectSearchEntry(entry: SettingsSearchEntry) {
    const dest = entry.destination;
    if (dest.kind === 'settings') {
      openSettings(dest.section, dest.query);
      return;
    }
    if (dest.kind === 'route') {
      setMobileNavPath(null);
      setSettingsMobileInitialView('detail');
      void navigate({ href: dest.href, replace: settingsOpen });
      return;
    }
    dest.onSelect();
  }

  const renderedTopBanners = typeof topBanners === 'function' ? topBanners(slotContext) : topBanners;
  const renderedUserMenuItems = typeof userMenuItems === 'function' ? userMenuItems(slotContext) : userMenuItems;
  const renderedSupportMenuItems =
    typeof userMenuSupportItems === 'function' ? userMenuSupportItems(slotContext) : userMenuSupportItems;
  const renderedExtraOverlays = typeof extraOverlays === 'function' ? extraOverlays(slotContext) : extraOverlays;

  const toggleSettingsShortcut = useEffectEvent((event: KeyboardEvent) => {
    if (!canToggleSettings(event, settingsOpen)) return;
    event.preventDefault();
    if (settingsOpen) closeSettings();
    else openSettings(DEFAULT_SETTINGS_SECTION);
  });

  useEffect(() => {
    window.addEventListener('keydown', toggleSettingsShortcut);
    return () => window.removeEventListener('keydown', toggleSettingsShortcut);
  }, []);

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

        <div className="min-h-0 flex-1 overflow-y-auto px-2 py-1" data-slot="sidebar-sessions-rail">
          {chats && (
            <Link
              to={PORTAL_ROUTE_PATHS.chat}
              onClick={() => setMobileNavPath(null)}
              aria-label={m.chat_nav_label()}
              title={isNarrow ? m.chat_nav_label() : undefined}
              className={cn(
                'flex h-9 items-center gap-2.5 rounded-item px-2.5 text-[14px] hover:bg-rail-hover focus-visible:ring-2 focus-visible:ring-accent focus-visible:ring-inset',
                isNarrow && 'justify-center',
              )}
              activeProps={{ className: 'bg-rail-selected text-ink' }}
            >
              <MessageCircle size={17} aria-hidden="true" />
              {!isNarrow && <span data-sentry-unmask="">{m.chat_nav_label()}</span>}
            </Link>
          )}
          {chats && !isNarrow && mobile === isMobileDrawer && (
            <ConversationBrowser
              conversationID={pathname === PORTAL_ROUTE_PATHS.chat ? chats.session.conversationId : ''}
              directory={chats.directory}
              onDeleted={chats.onDeleted}
              onSelect={(id) => {
                chats.select(id);
                setMobileNavPath(null);
                if (pathname !== PORTAL_ROUTE_PATHS.chat) void navigate({ to: PORTAL_ROUTE_PATHS.chat });
              }}
            />
          )}
        </div>

        <div className="relative shrink-0 bg-rail p-2.5">
          <div
            aria-hidden="true"
            className="pointer-events-none absolute inset-x-0 -top-4 h-4 bg-[linear-gradient(to_top,var(--rail),transparent)]"
          />
          <div className={cn('flex min-w-0 items-center gap-2', isNarrow && 'justify-center')}>
            <UserAccountMenu
              user={meQuery.data?.user}
              tenants={tenants}
              activeTenantId={activeTenantId}
              capabilities={capabilities}
              unreadBadge={unreadBadge}
              collapsed={isNarrow}
              touch={isMobileDrawer}
              extraMenuItems={renderedUserMenuItems}
              supportMenuItems={renderedSupportMenuItems}
              onSwitchTenant={switchTenant}
              onOpenSettings={openSettings}
              onPreloadSettings={handlePreloadSettings}
              onLogout={() => logoutMutation.mutateAsync()}
              loggingOut={logoutMutation.isPending}
            />
          </div>
        </div>
      </div>
    );
  };

  return (
    <div className="flex h-dvh w-full overflow-hidden bg-page text-ink">
      <aside
        className={cn(
          'hidden h-full shrink-0 border-r border-line transition-[width] duration-200 md:block',
          collapsed ? 'w-[64px]' : 'w-[292px]',
        )}
      >
        {sidebarContent(false)}
      </aside>

      {mobileOpen && (
        <div className="fixed inset-0 z-40 flex md:hidden">
          <div className="fixed inset-0 bg-scrim" onClick={() => setMobileNavPath(null)} aria-hidden="true" />
          {/*
            Rendered as an open non-modal <dialog> (not showModal) because the drawer's menus portal to
            <body>, which a native modal dialog would make inert; modality comes from aria-modal, the
            inert main column, and the focus/Escape handling in useModalDrawer.
          */}
          <dialog
            ref={mobileDrawerRef}
            open
            aria-modal="true"
            aria-label={m.nav_navigation()}
            tabIndex={-1}
            className="relative inset-auto z-50 m-0 h-full max-h-none w-[272px] max-w-[85vw] border-r border-line bg-rail p-0 text-sidebar-ink shadow-[var(--modal-shadow)] outline-none"
          >
            {sidebarContent(true)}
          </dialog>
        </div>
      )}

      <div className="flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden" inert={mobileOpen || undefined}>
        <header className="flex h-[var(--phone-bar-height,52px)] shrink-0 items-center gap-2 border-b border-line bg-rail px-3 md:hidden">
          <IconButton label={m.nav_expandSidebar()} size="sm" onClick={() => setMobileNavPath(pathname)}>
            <MenuIcon size={17} />
          </IconButton>
          <span data-sentry-unmask="" className="truncate text-[20px] font-semibold tracking-[-0.02em] text-ink">
            {m.common_appName()}
          </span>
        </header>

        <OfflineBanner />

        {renderedTopBanners}

        {!conditionalUpgradePending && conditionalUpgradeRecoveryCodes === null && (
          <PasskeyEnrollPrompt capabilities={capabilities} userId={meQuery.data?.user?.id} />
        )}

        <RecoveryCodesDialog
          codes={conditionalUpgradeRecoveryCodes}
          onClose={() => setConditionalUpgradeRecoveryCodes(null)}
        />

        <main className="min-h-0 flex-1 overflow-y-auto">
          <ChatSessions value={chats}>{children ?? <Outlet />}</ChatSessions>
        </main>
      </div>

      <ChatSessions value={chats}>
        <SettingsOverlay
          open={settingsOpen}
          section={activeSettingsSection}
          groups={resolvedSettingsGroups}
          capabilities={capabilities}
          currentRole={currentRole}
          initialMobileView={activeSettingsSection === DEFAULT_SETTINGS_SECTION ? settingsMobileInitialView : 'detail'}
          sectionResetKey={sectionResetKey}
          onClose={closeSettings}
          onSelectSection={(next, query) => openSettings(next, query)}
          searchEntries={resolvedSettingsSearchEntries}
          onSelectSearchEntry={handleSelectSearchEntry}
          onPreloadSettings={onPreloadSettings}
          tenants={tenants}
          activeTenantId={activeTenantId}
          onSwitchTenant={switchTenant}
          onCreateTenant={() => openSettings('team', { modal: 'create-team' })}
          onLogout={() => logoutMutation.mutateAsync()}
          loggingOut={logoutMutation.isPending}
        />
      </ChatSessions>

      {renderedExtraOverlays}
    </div>
  );
}
