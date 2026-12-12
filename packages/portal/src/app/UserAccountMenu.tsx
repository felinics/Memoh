import type { SiteCapabilities, TeamMembership, User } from '@memoh/api-sdk';
import {
  AlertDialog,
  Avatar,
  Badge,
  Menu,
  MenuContent,
  MenuGroupLabel,
  MenuItem,
  MenuSeparator,
  MenuTrigger,
  cn,
} from '@memoh/ui';
import { ArrowUpRight, Bell, BookText, Check, Info, LogOut, Settings, User as UserIcon } from 'lucide-react';
import { useState, type ReactNode } from 'react';
import { isMultiTenantDeployment } from '#shared/auth/capabilities';
import { useMessages } from '#shared/i18n';

const DOCS_URL = 'https://docs.memoh.ai';

export interface UserAccountMenuProps {
  readonly user: User | undefined;
  readonly teams: readonly TeamMembership[];
  readonly activeTeamId: string | null;
  readonly capabilities: SiteCapabilities | undefined;
  readonly unreadBadge?: string | null;
  readonly collapsed?: boolean;
  /** Optional host-composed menu items rendered directly above Notifications. */
  readonly extraMenuItems?: ReactNode;
  readonly onSwitchTeam: (teamId: string) => void;
  readonly onOpenSettings: (section?: string) => void;
  readonly onLogout: () => void | Promise<unknown>;
  readonly loggingOut?: boolean;
}

export function UserAccountMenu({
  user,
  teams,
  activeTeamId,
  capabilities,
  unreadBadge = null,
  collapsed = false,
  extraMenuItems,
  onSwitchTeam,
  onOpenSettings,
  onLogout,
  loggingOut = false,
}: UserAccountMenuProps) {
  const m = useMessages();
  const [confirmLogoutOpen, setConfirmLogoutOpen] = useState(false);
  const [logoutPending, setLogoutPending] = useState(false);
  const isLoggingOut = loggingOut || logoutPending;

  async function handleConfirmLogout() {
    if (isLoggingOut) return;
    setLogoutPending(true);
    try {
      await onLogout();
    } catch {
      // Logout failure handling is owned by the caller's mutation.
    } finally {
      setLogoutPending(false);
      setConfirmLogoutOpen(false);
    }
  }

  const identityName = (user?.displayName || user?.email || '').trim();
  const displayName = identityName || m.nav_account();
  const showTeamSwitcher = isMultiTenantDeployment(capabilities) && teams.length > 1;

  return (
    <>
      <Menu>
        <MenuTrigger
          render={
            <button
              type="button"
              aria-label={displayName}
              className={cn(
                collapsed
                  ? 'relative grid size-9 shrink-0 cursor-pointer place-items-center rounded-full outline-none select-none hover:bg-hover focus-visible:bg-hover'
                  : 'relative inline-flex h-9 max-w-full shrink-0 cursor-pointer items-center gap-2 rounded-full bg-capsule py-0 pr-3.5 pl-0 text-[13.5px] font-medium text-ink ring-1 ring-inset ring-card-border shadow-[var(--capsule-shadow)] outline-none select-none transition-colors duration-150 hover:bg-selected focus-visible:ring-2 focus-visible:ring-accent',
              )}
            >
              <span className="relative inline-flex shrink-0">
                <Avatar
                  name={identityName || undefined}
                  fallback={
                    identityName ? undefined : (
                      <UserIcon size={14} strokeWidth={1.75} className="text-ink-2" aria-hidden="true" />
                    )
                  }
                  size={collapsed ? 'sm' : 'md'}
                  className={cn(
                    collapsed ? 'size-7 text-[11px] ring-1 ring-inset ring-selected-ring' : 'size-9 text-ink',
                  )}
                />
                {unreadBadge && (
                  <span
                    aria-hidden="true"
                    data-slot="unread-indicator"
                    className="absolute -top-0.5 -right-0.5 size-2.5 rounded-full bg-accent ring-2 ring-rail"
                  />
                )}
              </span>
              {!collapsed && <span className="min-w-0 truncate leading-none">{displayName}</span>}
              {!collapsed && unreadBadge && (
                <Badge tone="accent" className="ml-0.5 text-[10.5px]">
                  {unreadBadge}
                </Badge>
              )}
            </button>
          }
        />

        <MenuContent side="top" align="start" sideOffset={8} className="w-60">
          <div className="flex items-center gap-2.5 px-2.5 py-2">
            <Avatar
              name={identityName || undefined}
              fallback={
                identityName ? undefined : (
                  <UserIcon size={14} strokeWidth={1.75} className="text-ink-2" aria-hidden="true" />
                )
              }
              size="sm"
            />
            <div className="min-w-0 flex-1">
              <div className="truncate text-[13px] font-medium text-ink">{displayName}</div>
              {user?.email && <div className="truncate text-[12px] text-ink-3">{user.email}</div>}
            </div>
          </div>
          <MenuSeparator />

          {extraMenuItems}
          <MenuItem
            icon={<Bell size={15} />}
            trailing={unreadBadge ? <Badge tone="accent">{unreadBadge}</Badge> : undefined}
            onClick={() => onOpenSettings('notifications')}
          >
            <span data-sentry-unmask="">{m.nav_notifications()}</span>
          </MenuItem>
          <MenuSeparator />

          <MenuItem
            icon={<Settings size={15} />}
            trailing={<span data-sentry-unmask="">⌘,</span>}
            onClick={() => onOpenSettings('account')}
          >
            <span data-sentry-unmask="">{m.nav_settings()}</span>
          </MenuItem>
          <MenuItem icon={<Info size={15} />} onClick={() => onOpenSettings('about')}>
            <span data-sentry-unmask="">{m.nav_about()}</span>
          </MenuItem>
          <MenuItem
            icon={<BookText size={15} />}
            trailing={<ArrowUpRight size={13} />}
            onClick={() => window.open(DOCS_URL, '_blank', 'noopener,noreferrer')}
          >
            <span data-sentry-unmask="">{m.nav_docs()}</span>
          </MenuItem>

          {showTeamSwitcher && (
            <>
              <MenuSeparator />
              <MenuGroupLabel>
                <span data-sentry-unmask="">{m.nav_switchTeam()}</span>
              </MenuGroupLabel>
              {teams.map((membership) => {
                const team = membership.team;
                if (!team) return null;
                const isActive = team.id === activeTeamId;
                return (
                  <MenuItem
                    key={team.id}
                    trailing={isActive ? <Check size={14} className="text-accent" /> : undefined}
                    onClick={() => {
                      if (!isActive) {
                        onSwitchTeam(team.id);
                      }
                    }}
                  >
                    {team.displayName || team.slug}
                  </MenuItem>
                );
              })}
            </>
          )}

          <MenuSeparator />
          <MenuItem
            icon={<LogOut size={15} />}
            danger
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
