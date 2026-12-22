import type { SiteCapabilities, TenantMembership, User } from '@memoh/api-sdk';
import {
  AlertDialog,
  Avatar,
  Badge,
  Menu,
  MenuContent,
  MenuGroupLabel,
  MenuItem,
  MenuSeparator,
  MenuSubmenu,
  MenuSubmenuContent,
  MenuSubmenuTrigger,
  MenuTrigger,
  Tooltip,
  TooltipContent,
  TooltipTrigger,
  cn,
  useIsMobileViewport,
} from '@memoh/ui';
import {
  ArrowUpRight,
  Bell,
  BookText,
  Check,
  Info,
  LifeBuoy,
  LogOut,
  Plus,
  Settings,
  User as UserIcon,
} from 'lucide-react';
import { useState, type ReactNode } from 'react';
import { isMultiTenantDeployment } from '#shared/auth/capabilities';
import type { SettingsHrefQuery } from '#shared/deeplink/catalog';
import { useMessages } from '#shared/i18n';

const DOCS_URL = 'https://docs.memoh.ai';

function getSettingsShortcutLabel(): string {
  if (typeof navigator === 'undefined') {
    return 'Ctrl+,';
  }
  const nav = navigator as Navigator & { readonly userAgentData?: { readonly platform?: string } };
  const platform = nav.userAgentData?.platform ?? navigator.platform ?? navigator.userAgent ?? '';
  return /mac|iphone|ipad|ipod/i.test(platform) ? '⌘,' : 'Ctrl+,';
}

export interface UserAccountMenuProps {
  readonly user: User | undefined;
  readonly tenants: readonly TenantMembership[];
  readonly activeTenantId: string | null;
  readonly capabilities: SiteCapabilities | undefined;
  readonly unreadBadge?: string | null;
  /** Renders a round avatar-only trigger (with a side tooltip) for the narrow desktop rail. */
  readonly collapsed?: boolean;
  /** Uses a 44px touch-height row, e.g. inside the mobile navigation drawer. */
  readonly touch?: boolean;
  /** Optional host-composed menu items rendered directly above Notifications. */
  readonly extraMenuItems?: ReactNode;
  /** Optional host-composed menu items rendered inside the Help & support submenu above About. */
  readonly supportMenuItems?: ReactNode;
  readonly onSwitchTenant: (tenantId: string) => void;
  readonly onOpenSettings: (section?: string, query?: SettingsHrefQuery) => void;
  /** Optional preloader invoked on hover/focus of account and settings triggers. */
  readonly onPreloadSettings?: () => void;
  readonly onLogout: () => void | Promise<unknown>;
  readonly loggingOut?: boolean;
}

export function UserAccountMenu({
  user,
  tenants,
  activeTenantId,
  capabilities,
  unreadBadge = null,
  collapsed = false,
  touch = false,
  extraMenuItems,
  supportMenuItems,
  onSwitchTenant,
  onOpenSettings,
  onPreloadSettings,
  onLogout,
  loggingOut = false,
}: UserAccountMenuProps) {
  const m = useMessages();
  const isMobile = useIsMobileViewport();
  const [menuOpen, setMenuOpen] = useState(false);
  const [confirmLogoutOpen, setConfirmLogoutOpen] = useState(false);
  const [logoutPending, setLogoutPending] = useState(false);
  const isLoggingOut = loggingOut || logoutPending;
  const settingsShortcut = getSettingsShortcutLabel();

  async function handleConfirmLogout() {
    if (isLoggingOut) return;
    setLogoutPending(true);
    try {
      await onLogout();
      setConfirmLogoutOpen(false);
    } catch {
      // Keep the confirmation dialog open on confirmed-logout failure so the user can retry
      // immediately or cancel while the mutation emits one localized error toast.
    } finally {
      setLogoutPending(false);
    }
  }

  const identityName = (user?.displayName || user?.email || '').trim();
  const displayName = identityName || m.nav_account();
  const multiTenant = isMultiTenantDeployment(capabilities);
  const showTenantSwitcher = multiTenant && tenants.length > 1;
  const activeTenant = tenants.find((entry) => entry.tenant?.id === activeTenantId)?.tenant;
  const activeTenantLabel = (activeTenant?.displayName || activeTenant?.slug || '').trim();
  const activeTenantName = activeTenantLabel || m.nav_noTenant();

  // The sidebar trigger is a flat rail row (not a raised pill) so it reads as part of the navigation list.
  const largeAvatar = collapsed || touch;
  const triggerContent = (
    <>
      <span className="relative inline-flex shrink-0">
        <Avatar
          src={user?.avatarUrl || null}
          name={identityName || undefined}
          fallback={
            identityName ? undefined : (
              <UserIcon size={largeAvatar ? 14 : 12} strokeWidth={1.75} className="text-ink-2" aria-hidden="true" />
            )
          }
          size="xs"
          className={cn('bg-ink/10 text-ink', largeAvatar ? 'size-7 text-[12px]' : 'size-5 text-[11px]')}
        />
        {unreadBadge && (
          <span
            aria-hidden="true"
            data-slot="unread-indicator"
            className={cn(
              'absolute rounded-full bg-accent',
              largeAvatar
                ? '-top-0.5 -right-0.5 size-2.5 ring-2 ring-rail'
                : '-top-px -right-px size-2 ring-1 ring-rail',
            )}
          />
        )}
      </span>
      {!collapsed && <span className="min-w-0 flex-1 truncate">{displayName}</span>}
      {!collapsed && unreadBadge && (
        <Badge tone="accent" className="shrink-0 text-[10.5px]">
          {unreadBadge}
        </Badge>
      )}
    </>
  );

  if (isMobile) {
    return (
      <button
        type="button"
        aria-label={m.nav_settings()}
        onMouseEnter={onPreloadSettings}
        onFocus={onPreloadSettings}
        onClick={() => onOpenSettings()}
        className={cn(
          'relative shrink-0 cursor-pointer outline-none select-none focus-visible:ring-2 focus-visible:ring-accent',
          collapsed
            ? 'inline-flex size-9 items-center justify-center rounded-full hover:bg-rail-hover enabled:active:bg-press'
            : cn(
                'inline-flex min-w-0 flex-1 items-center text-left leading-5 font-normal text-sidebar-ink hover:bg-rail-selected enabled:active:bg-ink/15',
                touch
                  ? 'h-11 gap-2.5 rounded-[10px] px-2 text-[15px]'
                  : 'h-[34px] gap-[7px] rounded-[9px] px-[7px] text-[14px]',
              ),
        )}
      >
        {triggerContent}
      </button>
    );
  }

  const triggerButton = (
    <button
      type="button"
      aria-label={displayName}
      onMouseEnter={onPreloadSettings}
      onFocus={onPreloadSettings}
      className={cn(
        'relative shrink-0 cursor-pointer outline-none select-none focus-visible:ring-2 focus-visible:ring-accent',
        collapsed
          ? 'inline-flex size-9 items-center justify-center rounded-full hover:bg-rail-hover enabled:active:bg-press data-[popup-open]:bg-rail-selected'
          : cn(
              'inline-flex min-w-0 flex-1 items-center text-left leading-5 font-normal text-sidebar-ink hover:bg-rail-selected enabled:active:bg-ink/15 data-[popup-open]:bg-press',
              touch
                ? 'h-11 gap-2.5 rounded-[10px] px-2 text-[15px]'
                : 'h-[34px] gap-[7px] rounded-[9px] px-[7px] text-[14px]',
            ),
      )}
    >
      {triggerContent}
    </button>
  );

  return (
    <>
      <Menu
        open={menuOpen}
        onOpenChange={(next) => {
          setMenuOpen(next);
          if (next) onPreloadSettings?.();
        }}
      >
        {collapsed ? (
          <Tooltip disabled={menuOpen}>
            <MenuTrigger render={<TooltipTrigger render={triggerButton} />} />
            <TooltipContent side="right">{displayName}</TooltipContent>
          </Tooltip>
        ) : (
          <MenuTrigger render={triggerButton} />
        )}

        <MenuContent side="top" align="start" sideOffset={6} className="w-60">
          {extraMenuItems}
          <MenuItem
            icon={<Bell size={16} strokeWidth={1.75} aria-hidden="true" />}
            trailing={unreadBadge ? <Badge tone="accent">{unreadBadge}</Badge> : undefined}
            onClick={() => onOpenSettings('notifications')}
          >
            <span data-sentry-unmask="">{m.nav_notifications()}</span>
          </MenuItem>

          <MenuSubmenu>
            <MenuSubmenuTrigger icon={<LifeBuoy size={16} strokeWidth={1.75} aria-hidden="true" />}>
              <span data-sentry-unmask="">{m.nav_helpSupport()}</span>
            </MenuSubmenuTrigger>
            <MenuSubmenuContent align="start" className="w-48">
              {supportMenuItems}
              <MenuItem
                icon={<Info size={16} strokeWidth={1.75} aria-hidden="true" />}
                onClick={() => {
                  setMenuOpen(false);
                  onOpenSettings('about');
                }}
              >
                <span data-sentry-unmask="">{m.nav_about()}</span>
              </MenuItem>
              <MenuSeparator />
              <MenuItem
                icon={<BookText size={16} strokeWidth={1.75} aria-hidden="true" />}
                trailing={<ArrowUpRight size={14} strokeWidth={1.75} className="text-ink-3" aria-hidden="true" />}
                onClick={() => {
                  setMenuOpen(false);
                  window.open(DOCS_URL, '_blank', 'noopener,noreferrer');
                }}
              >
                <span data-sentry-unmask="">{m.nav_docs()}</span>
              </MenuItem>
            </MenuSubmenuContent>
          </MenuSubmenu>

          <MenuItem
            icon={<Settings size={16} strokeWidth={1.75} aria-hidden="true" />}
            trailing={<span data-sentry-unmask="">{settingsShortcut}</span>}
            onClick={() => onOpenSettings('account')}
          >
            <span data-sentry-unmask="">{m.nav_settings()}</span>
          </MenuItem>

          {showTenantSwitcher && (
            <>
              <MenuSeparator />
              <MenuSubmenu>
                <MenuSubmenuTrigger
                  icon={
                    <Avatar
                      src={activeTenant?.avatarUrl || null}
                      name={activeTenantLabel || undefined}
                      alt=""
                      shape="square"
                      size="xs"
                      className="size-4 text-[10px]"
                    />
                  }
                >
                  {activeTenantName}
                </MenuSubmenuTrigger>
                <MenuSubmenuContent align="end" className="max-h-72 w-64 overflow-y-auto">
                  <MenuGroupLabel>
                    <span data-sentry-unmask="">{m.nav_switchTenant()}</span>
                  </MenuGroupLabel>
                  {tenants.map((membership) => {
                    const tenant = membership.tenant;
                    if (!tenant) return null;
                    const tenantName = tenant.displayName || tenant.slug;
                    const isActive = tenant.id === activeTenantId;
                    return (
                      <MenuItem
                        key={tenant.id}
                        icon={
                          <Avatar
                            src={tenant.avatarUrl || null}
                            name={tenantName || undefined}
                            alt=""
                            shape="square"
                            size="xs"
                            className="size-4 text-[10px]"
                          />
                        }
                        trailing={isActive ? <Check size={14} className="text-accent" /> : undefined}
                        onClick={() => {
                          setMenuOpen(false);
                          if (!isActive) {
                            onSwitchTenant(tenant.id);
                          }
                        }}
                      >
                        {tenantName}
                      </MenuItem>
                    );
                  })}
                  {multiTenant && (
                    <>
                      <MenuSeparator />
                      <MenuItem
                        icon={<Plus size={15} />}
                        onClick={() => {
                          setMenuOpen(false);
                          onOpenSettings('team', { modal: 'create-team' });
                        }}
                      >
                        <span data-sentry-unmask="">{m.tenant_createTenant()}</span>
                      </MenuItem>
                    </>
                  )}
                </MenuSubmenuContent>
              </MenuSubmenu>
            </>
          )}

          <MenuSeparator />
          <MenuItem
            icon={<LogOut size={16} strokeWidth={1.75} aria-hidden="true" />}
            disabled={isLoggingOut}
            onClick={() => setConfirmLogoutOpen(true)}
          >
            <span data-sentry-unmask="">{m.nav_logout()}</span>
          </MenuItem>
        </MenuContent>
      </Menu>

      <AlertDialog
        open={confirmLogoutOpen}
        onOpenChange={(next) => {
          if (!isLoggingOut) {
            setConfirmLogoutOpen(next);
          }
        }}
        title={<span data-sentry-unmask="">{m.nav_logoutConfirmTitle()}</span>}
        description={<span data-sentry-unmask="">{m.nav_logoutConfirmDesc()}</span>}
        confirmLabel={m.nav_logout()}
        cancelLabel={m.common_cancel()}
        tone="danger"
        loading={isLoggingOut}
        onConfirm={() => void handleConfirmLogout()}
      />
    </>
  );
}
