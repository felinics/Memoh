import type { SiteCapabilities, TeamMembership, User } from '@memoh/api-sdk';
import { ArrowUpRight, Bell, BookText, Check, Info, LogOut, Settings, User as UserIcon } from 'lucide-react';
import { useState } from 'react';
import { isMultiTenantDeployment } from '#shared/auth/capabilities';
import { isExtensionAllowed, usePortalExtensions } from '#shared/extensions/types';
import { useI18n } from '#shared/i18n';
import { cn } from '#shared/lib/cn';
import { AlertDialog, Menu, MenuContent, MenuGroupLabel, MenuItem, MenuSeparator, MenuTrigger } from '#shared/ui';

const DOCS_URL = 'https://docs.memoh.ai';

export interface UserAccountMenuProps {
  readonly user: User | undefined;
  readonly teams: readonly TeamMembership[];
  readonly activeTeamId: string | null;
  readonly capabilities: SiteCapabilities | undefined;
  readonly currentRole: string | undefined;
  readonly collapsed?: boolean;
  readonly onSwitchTeam: (teamId: string) => void;
  readonly onOpenSettings: (section?: string) => void;
  readonly onOpenNotifications: () => void;
  readonly onLogout: () => void;
  readonly loggingOut?: boolean;
}

function getInitial(user: User | undefined): string {
  const source = (user?.displayName || user?.email || '').trim();
  if (!source) return '';
  const first = Array.from(source)[0] ?? '';
  return /[a-z]/.test(first) ? first.toUpperCase() : first;
}

export function UserAccountMenu({
  user,
  teams,
  activeTeamId,
  capabilities,
  currentRole,
  collapsed = false,
  onSwitchTeam,
  onOpenSettings,
  onOpenNotifications,
  onLogout,
  loggingOut = false,
}: UserAccountMenuProps) {
  const { m, locale } = useI18n();
  const extensions = usePortalExtensions();
  const [confirmLogoutOpen, setConfirmLogoutOpen] = useState(false);

  const displayName = (user?.displayName || user?.email || m.nav.account).trim();
  const initial = getInitial(user);
  const showTeamSwitcher = isMultiTenantDeployment(capabilities) && teams.length > 1;
  const userMenuSections = extensions.settingsSections.filter(
    (section) => Boolean(section.showInUserMenu) && isExtensionAllowed(section, capabilities, currentRole),
  );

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
                  ? 'grid size-9 shrink-0 cursor-pointer place-items-center rounded-full outline-none select-none hover:bg-hover focus-visible:bg-hover'
                  : 'inline-flex h-9 max-w-full shrink-0 cursor-pointer items-center gap-2 rounded-full bg-capsule py-0 pr-3.5 pl-0 text-[13.5px] font-medium text-ink ring-1 ring-inset ring-card-border shadow-[var(--capsule-shadow)] outline-none select-none transition-colors duration-150 hover:bg-selected focus-visible:ring-2 focus-visible:ring-accent',
              )}
            >
              <span
                className={cn(
                  'grid shrink-0 place-items-center rounded-full bg-avatar-bg font-medium text-ink',
                  collapsed ? 'size-7 text-[12px] ring-1 ring-inset ring-selected-ring' : 'size-9 text-[13px]',
                )}
              >
                {initial ? (
                  <span aria-hidden="true">{initial}</span>
                ) : (
                  <UserIcon size={14} strokeWidth={1.75} className="text-ink-2" aria-hidden="true" />
                )}
              </span>
              {!collapsed && <span className="min-w-0 truncate leading-none">{displayName}</span>}
            </button>
          }
        />

        <MenuContent side="top" align="start" sideOffset={8} className="w-60">
          <div className="px-2.5 py-2">
            <div className="truncate text-[13px] font-medium text-ink">{displayName}</div>
            {user?.email && <div className="truncate text-[12px] text-ink-3">{user.email}</div>}
          </div>
          <MenuSeparator />

          {userMenuSections.map((section) => {
            const Icon = section.icon;
            return (
              <MenuItem key={section.id} icon={<Icon size={15} />} onClick={() => onOpenSettings(section.id)}>
                {section.getLabel(locale)}
              </MenuItem>
            );
          })}
          <MenuItem icon={<Bell size={15} />} onClick={onOpenNotifications}>
            {m.nav.notifications}
          </MenuItem>
          <MenuItem icon={<Settings size={15} />} trailing="⌘," onClick={() => onOpenSettings('account')}>
            {m.nav.settings}
          </MenuItem>
          <MenuItem icon={<Info size={15} />} onClick={() => onOpenSettings('about')}>
            {m.nav.about}
          </MenuItem>
          <MenuItem
            icon={<BookText size={15} />}
            trailing={<ArrowUpRight size={13} />}
            onClick={() => window.open(DOCS_URL, '_blank', 'noopener,noreferrer')}
          >
            {m.nav.docs}
          </MenuItem>

          {showTeamSwitcher && (
            <>
              <MenuSeparator />
              <MenuGroupLabel>{m.nav.switchTeam}</MenuGroupLabel>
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
          <MenuItem icon={<LogOut size={15} />} danger onClick={() => setConfirmLogoutOpen(true)}>
            {m.nav.logout}
          </MenuItem>
        </MenuContent>
      </Menu>

      <AlertDialog
        open={confirmLogoutOpen}
        onOpenChange={setConfirmLogoutOpen}
        title={m.nav.logoutConfirmTitle}
        description={m.nav.logoutConfirmDesc}
        confirmLabel={m.nav.logout}
        cancelLabel={m.common.cancel}
        tone="danger"
        loading={loggingOut}
        onConfirm={() => {
          setConfirmLogoutOpen(false);
          onLogout();
        }}
      />
    </>
  );
}
