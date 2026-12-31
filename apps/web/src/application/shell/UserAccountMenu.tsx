import { LogoutIcon, SettingsIcon } from '@memohai/icon/ui'
import {
  Menu,
  MenuContent,
  MenuItem,
  MenuSeparator,
  MenuSubmenu,
  MenuSubmenuContent,
  MenuSubmenuTrigger,
  MenuTrigger,
  Tooltip,
  cn,
  createReturnFocusOnKeyboard,
  useIsMobileViewport,
  type MenuContentProps,
} from '@memohai/ui'
import { useRouter } from '@tanstack/react-router'
import { RefreshCw, User, Users } from 'lucide-react'
import { createContext, useContext, useRef, useState, type ReactNode } from 'react'
import {
  currentWorkspaceSessionKey,
  invalidateAccessSessionCache,
  useCurrentUserQuery,
  useKeyboardShortcuts,
  useTeamsQuery,
  useWorkspaceSessionKey,
} from '@/data'
import { activeEdition, type Edition } from '@/editions'
import { FileEditGuard } from '@/embeds/file-preview/file-edit'
import { applyDesktopUpdateState, useDesktopUpdates } from '@/infra/desktop-updates'
import { useMessages } from '@/infra/i18n'
import { clearPendingReturnTo } from '@/shared/routing'

const UserAccountMenuAfterSelectContext = createContext<(() => void) | null>(null)

export function UserAccountMenuActionScope({ onAfterSelect, children }: {
  readonly onAfterSelect?: () => void
  readonly children: ReactNode
}) {
  return (
    <UserAccountMenuAfterSelectContext.Provider value={onAfterSelect ?? null}>
      {children}
    </UserAccountMenuAfterSelectContext.Provider>
  )
}

interface BrandAccountMenuProps {
  readonly teamId?: string
  readonly edition?: Edition
  readonly avatarSize?: 20 | 28 | 36
  readonly singleCircle?: boolean
  readonly side?: MenuContentProps['side']
  readonly align?: MenuContentProps['align']
  readonly sideOffset?: number
  readonly onOpenSettings: () => void
  readonly onLogout: () => void
  readonly className?: string
}

export function BrandAccountMenu({
  teamId,
  edition = activeEdition,
  avatarSize = 36,
  singleCircle = false,
  side = 'top',
  align = 'start',
  sideOffset = 8,
  onOpenSettings,
  onLogout,
  className,
}: BrandAccountMenuProps) {
  const m = useMessages()
  const { settingsHint } = useKeyboardShortcuts()
  const router = useRouter()
  const isMobile = useIsMobileViewport()
  const afterSelect = useContext(UserAccountMenuAfterSelectContext)
  const { confirmDiscard } = useContext(FileEditGuard)
  const scope = useWorkspaceSessionKey()
  const [open, setOpen] = useState(false)
  const [failedAvatarUrl, setFailedAvatarUrl] = useState<string | null>(null)
  const triggerRef = useRef<HTMLButtonElement>(null)
  const { data: user } = useCurrentUserQuery()
  const { data: teams = [] } = useTeamsQuery({ enabled: open && edition.authProvider.supportsMultiTeam })
  const currentTeam = teams.find(team => team.team_id === teamId)
  const { bridge, state: desktopUpdate } = useDesktopUpdates()
  const updateReady = bridge && desktopUpdate?.status === 'downloaded'
  const avatarUrl = user?.avatar_url?.trim()
  const displayName = user?.display_name || user?.username || user?.email || ''
  const label = displayName || m.v15_userMenu_accountMenu()
  const initial = Array.from(displayName.trim())[0]?.toUpperCase()

  function select(action: () => void) {
    setOpen(false)
    action()
    afterSelect?.()
  }

  function switchTeam(id: string) {
    if (id === teamId) return
    confirmDiscard(() => {
      if (!scope || scope !== currentWorkspaceSessionKey()) return
      clearPendingReturnTo()
      // Let the route guard verify membership before changing the active query scope.
      void invalidateAccessSessionCache()
      router.history.replace('/?' + new URLSearchParams({ team_id: id }).toString())
    })
  }

  return (
    <Menu open={open} onOpenChange={setOpen}>
      <Tooltip
        label={label}
        side="right"
        disabled={open || !singleCircle || isMobile}
        render={
          <MenuTrigger
            ref={triggerRef}
            aria-label={label}
            className={cn(
              'relative inline-flex h-9 max-w-full shrink-0 cursor-pointer items-center outline-none select-none hover:bg-rail-hover focus-visible:ring-2 focus-visible:ring-accent data-[popup-open]:bg-rail-selected',
              singleCircle ? 'w-9 justify-center rounded-full' : 'gap-2 rounded-xl px-2.5 text-[14px] text-sidebar-ink',
              className,
            )}
          >
            <span data-account-avatar="" className={cn(
              'relative grid shrink-0 place-items-center overflow-hidden rounded-full bg-avatar-bg font-medium text-ink',
              singleCircle ? 'size-full text-[15px]' : avatarSize === 20 ? 'size-5 text-[11px]' : 'size-9 text-[15px]',
            )}>
              {avatarUrl && failedAvatarUrl !== avatarUrl ? (
                <img src={avatarUrl} alt="" draggable={false} onError={() => setFailedAvatarUrl(avatarUrl)} className="size-full object-cover" />
              ) : initial || <User size={16} aria-hidden="true" />}
            </span>
            {!singleCircle && <span data-account-label="" className="min-w-0 truncate">{label}</span>}
            {updateReady && <span aria-hidden className="absolute right-0 bottom-0 size-2.5 rounded-full bg-accent ring-2 ring-rail" />}
          </MenuTrigger>
        }
      />
      <MenuContent
        side={side}
        align={align}
        sideOffset={sideOffset}
        width="w-56"
        finalFocus={(closeType) => createReturnFocusOnKeyboard(triggerRef)(closeType)}
      >
        {updateReady && (
          <MenuItem
            icon={<RefreshCw size={16} className="text-accent" aria-hidden />}
            onClick={() => select(() => { void bridge.install().then(applyDesktopUpdateState).catch(() => {}) })}
          >
            {m.about_restartToUpdate()}
          </MenuItem>
        )}
        {edition.authProvider.supportsMultiTeam && teams.length > 1 && currentTeam && (
          <MenuSubmenu>
            <MenuSubmenuTrigger icon={<Users size={16} aria-hidden />}>
              <span className="truncate">{currentTeam.name || currentTeam.slug || currentTeam.team_id}</span>
            </MenuSubmenuTrigger>
            <MenuSubmenuContent width="w-56" align="start">
              {teams.map(team => (
                <MenuItem
                  key={team.team_id}
                  checked={team.team_id === teamId}
                  onClick={() => select(() => switchTeam(team.team_id))}
                >
                  <span className="truncate">{team.name || team.slug || team.team_id}</span>
                </MenuItem>
              ))}
            </MenuSubmenuContent>
          </MenuSubmenu>
        )}
        <MenuItem icon={<SettingsIcon size={16} aria-hidden />} trailing={isMobile ? undefined : settingsHint} onClick={() => select(onOpenSettings)}>
          {m.sidebar_settings()}
        </MenuItem>
        <MenuSeparator />
        <MenuItem icon={<LogoutIcon size={16} aria-hidden />} onClick={() => select(onLogout)}>
          {m.auth_logout()}
        </MenuItem>
      </MenuContent>
    </Menu>
  )
}
