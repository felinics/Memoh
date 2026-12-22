import {
  InfoIcon,
  LogoutIcon,
  SettingsIcon,
  SupportIcon,
} from '@memohai/icon/ui'
import {
  Menu,
  MenuContent,
  MenuGroup,
  MenuItem,
  MenuSeparator,
  MenuSubmenu,
  MenuSubmenuContent,
  MenuSubmenuTrigger,
  MenuTrigger,
  Tooltip,
  cn,
  createReturnFocusOnKeyboard,
  touchFeedback,
  useIsMobileViewport,
  type MenuContentProps,
} from '@memohai/ui'
import { useQueryClient } from '@tanstack/react-query'
import { useRouter } from '@tanstack/react-router'
import { ArrowUpRight, BookText, RefreshCw, User } from 'lucide-react'
import { createContext, useContext, useEffect, useRef, useState, type ReactNode } from 'react'
import {
  useCurrentTeamId,
  useCurrentUserQuery,
  useDataPlaneUserQuery,
  useKeyboardShortcuts,
} from '@/data'
import { activeEdition, type Edition, type UserAccountMenuItem } from '@/editions'
import { getBrowserHost } from '@/infra/browser-host'
import { applyDesktopUpdateState, useDesktopUpdates } from '@/infra/desktop-updates'
import { useMessages } from '@/infra/i18n'
import { getNativeSettingsPlugin } from '@/infra/native-mobile'
import { useChatRuntimeStore } from '@/modules/chat'
import { warmAccountAvatar } from '@/shared/avatar-editor/useAvatarPreview'
import { openSettingsOverlay } from '@/shared/routing'
import { prefetchSettingsWorkspace, refreshUserMenuWorkspace } from './prefetch-settings'

export type { UserAccountMenuItem }

const DOCS_URL = 'https://docs.memoh.ai'
const IDLE_PREFETCH_DELAY_MS = 400
const IDLE_PREFETCH_TIMEOUT_MS = 1000

export interface UserAccountProfile {
  readonly name?: string | null
  readonly email?: string | null
  readonly avatarUrl?: string | null
}

const UserAccountMenuAfterSelectContext = createContext<(() => void) | null>(null)

export function UserAccountMenuActionScope({
  onAfterSelect,
  children,
}: {
  readonly onAfterSelect?: () => void
  readonly children: ReactNode
}) {
  return (
    <UserAccountMenuAfterSelectContext.Provider value={onAfterSelect ?? null}>
      {children}
    </UserAccountMenuAfterSelectContext.Provider>
  )
}

export interface UserAccountMenuProps {
  readonly user?: UserAccountProfile | null
  readonly edition?: Edition
  readonly avatarSize?: 20 | 28 | 36
  /** Render a single full-bleed circular trigger (no nested inner avatar ring). */
  readonly singleCircle?: boolean
  readonly onOpenSettings?: () => void
  readonly settingsShortcut?: string
  readonly workspaceItems?: readonly UserAccountMenuItem[]
  readonly onLogout?: () => void
  readonly onAfterSelect?: () => void
  readonly side?: MenuContentProps['side']
  readonly align?: MenuContentProps['align']
  readonly sideOffset?: number
  readonly tabIndex?: number
  readonly className?: string
}

const EMPTY_WORKSPACE_ITEMS: readonly UserAccountMenuItem[] = []

function useEditionWorkspaceItems(edition: Edition): readonly UserAccountMenuItem[] {
  return edition.slots.useUserMenuWorkspaceItems?.() ?? EMPTY_WORKSPACE_ITEMS
}

function extractUserInitial(profile?: UserAccountProfile | null): string {
  const source = (profile?.name ?? profile?.email ?? '').trim()
  if (!source) return ''
  const first = Array.from(source)[0] ?? ''
  return /[a-z]/.test(first) ? first.toUpperCase() : first
}

export function UserAccountMenu({
  user,
  edition = activeEdition,
  avatarSize = 36,
  singleCircle = false,
  onOpenSettings,
  settingsShortcut,
  workspaceItems,
  onLogout,
  onAfterSelect,
  side = 'top',
  align = 'start',
  sideOffset = 8,
  tabIndex,
  className,
}: UserAccountMenuProps) {
  const m = useMessages()
  const { settingsHint } = useKeyboardShortcuts()
  const router = useRouter()
  const queryClient = useQueryClient()
  const { teamId: activeTeamId } = useCurrentTeamId()
  const activeBotId = useChatRuntimeStore((state) => state.activeBotId)
  const isMobile = useIsMobileViewport()
  const contextAfterSelect = useContext(UserAccountMenuAfterSelectContext)
  const [menuOpen, setMenuOpen] = useState(false)
  const [failedAvatarUrl, setFailedAvatarUrl] = useState<string | null>(null)
  const triggerRef = useRef<HTMLButtonElement>(null)

  const supportsPlatformAccount = edition.authProvider.supportsPlatformAccount
  const UserMenuPrimarySection = edition.slots.userMenuPrimarySection
  const UserMenuSupportItems = edition.slots.userMenuSupportItems
  const UserMenuTeamSection = edition.slots.userMenuTeamSection

  edition.slots.useUserMenuData?.(!isMobile)

  const { bridge: desktopUpdatesBridge, state: desktopUpdate } = useDesktopUpdates()
  const updateReady = desktopUpdate?.status === 'downloaded'

  const avatarUrl = (user?.avatarUrl ?? '').trim()
  useEffect(() => {
    if (singleCircle && getNativeSettingsPlugin()) return warmAccountAvatar(avatarUrl)
  }, [avatarUrl, singleCircle])
  const showAvatarImage = Boolean(avatarUrl) && failedAvatarUrl !== avatarUrl
  const displayName = (user?.name ?? user?.email ?? '').trim()
  const initial = extractUserInitial(user)
  const showLabel = !singleCircle && (!isMobile || avatarSize === 36)

  useEffect(() => {
    if (isMobile) return
    let idleHandle: number | undefined
    const timer = window.setTimeout(() => {
      const runPrefetch = () => {
        prefetchSettingsWorkspace(queryClient, activeTeamId, activeBotId, {
          supportsPlatformAccount,
        })
      }
      if ('requestIdleCallback' in window) {
        idleHandle = window.requestIdleCallback(runPrefetch, {
          timeout: IDLE_PREFETCH_TIMEOUT_MS,
        })
      } else {
        runPrefetch()
      }
    }, IDLE_PREFETCH_DELAY_MS)

    return () => {
      window.clearTimeout(timer)
      if (idleHandle !== undefined && 'cancelIdleCallback' in window) {
        window.cancelIdleCallback(idleHandle)
      }
    }
  }, [activeBotId, activeTeamId, isMobile, queryClient, supportsPlatformAccount])

  function warmSettingsCache() {
    prefetchSettingsWorkspace(queryClient, activeTeamId, activeBotId, {
      supportsPlatformAccount,
    })
  }

  function handleOpenChange(nextOpen: boolean) {
    setMenuOpen(nextOpen)
    if (nextOpen) {
      warmSettingsCache()
      refreshUserMenuWorkspace(queryClient, activeTeamId, {
        supportsPlatformAccount,
      })
    }
  }

  function handleMenuAction(action: () => void) {
    setMenuOpen(false)
    action()
    onAfterSelect?.()
    contextAfterSelect?.()
  }

  const avatarCircle = (
    <span data-account-avatar="" className="relative inline-flex shrink-0">
      <span
        className={cn(
          'grid shrink-0 place-items-center overflow-hidden rounded-full font-medium text-ink',
          avatarSize === 36 && showLabel
            ? isMobile
              ? 'size-11 bg-avatar-bg text-[14px]'
              : 'size-9 bg-ink/10 text-[15px] leading-5'
            : 'size-7 bg-ink/10 text-[12px] leading-4',
          avatarSize === 20 && 'size-5 text-[11px] leading-none',
        )}
      >
        {showAvatarImage ? (
          <img
            src={avatarUrl}
            alt={displayName}
            loading="lazy"
            decoding="async"
            draggable={false}
            onError={() => setFailedAvatarUrl(avatarUrl)}
            className="h-full w-full object-cover"
          />
        ) : initial ? (
          <span aria-hidden="true">{initial}</span>
        ) : (
          <User size={avatarSize === 36 ? 15 : 13} strokeWidth={1.75} className="text-ink-2" aria-hidden="true" />
        )}
      </span>
      {updateReady && (
        <span
          aria-hidden="true"
          className={cn(
            'absolute right-0 bottom-0 size-2.5 rounded-full bg-accent ring-2 ring-capsule',
            avatarSize === 20 && 'size-2 ring-1 ring-rail',
          )}
        />
      )}
    </span>
  )

  const singleCircleTriggerContent = (
    <>
      {showAvatarImage ? (
        <img
          src={avatarUrl}
          alt={displayName}
          loading="eager"
          decoding="async"
          draggable={false}
          onError={() => setFailedAvatarUrl(avatarUrl)}
          className="h-full w-full rounded-full object-cover"
        />
      ) : initial ? (
        <span aria-hidden="true" className="text-[15.5px] leading-none font-medium text-ink">
          {initial}
        </span>
      ) : (
        <User size={19} strokeWidth={1.85} className="text-ink-2" aria-hidden="true" />
      )}
      {updateReady && (
        <span
          aria-hidden="true"
          className="absolute right-0.5 bottom-0.5 size-2.5 rounded-full bg-accent ring-2 ring-page"
        />
      )}
    </>
  )

  if (isMobile) {
    return (
      <button
        {...touchFeedback}
        ref={triggerRef}
        type="button"
        tabIndex={tabIndex}
        aria-label={m.sidebar_settings()}
        onClick={() => {
          if (onOpenSettings) {
            onOpenSettings()
          } else {
            openSettingsOverlay(router, undefined, undefined, { replace: false })
          }
          onAfterSelect?.()
          contextAfterSelect?.()
        }}
        className={cn(
          singleCircle
            ? 'relative grid size-12 shrink-0 cursor-pointer place-items-center overflow-hidden rounded-full border border-card-border bg-surface text-ink outline-none select-none transition-colors duration-100 pointer-fine:active:bg-press-layer focus-visible:ring-2 focus-visible:ring-accent'
            : showLabel
              ? 'inline-flex h-11 max-w-full shrink-0 cursor-pointer items-center gap-2.5 rounded-full bg-capsule py-0 pr-4 pl-0 text-[14.5px] font-medium text-ink ring-1 ring-inset ring-card-border shadow-[var(--capsule-shadow)] outline-none select-none transition-colors duration-150 pointer-fine:active:bg-press-layer'
              : 'grid size-11 shrink-0 cursor-pointer place-items-center rounded-full outline-none select-none pointer-fine:active:bg-hover',
          className,
        )}
      >
        {singleCircle ? singleCircleTriggerContent : avatarCircle}
        {showLabel && (
          <span className="min-w-0 truncate leading-none">
            {displayName || m.v15_userMenu_accountMenu()}
          </span>
        )}
      </button>
    )
  }

  return (
    <Menu open={menuOpen} onOpenChange={handleOpenChange}>
      <Tooltip
        label={displayName || m.v15_userMenu_accountMenu()}
        side="right"
        disabled={menuOpen || showLabel}
        render={
          <MenuTrigger
            ref={triggerRef}
            tabIndex={tabIndex}
            aria-label={displayName || m.v15_userMenu_accountMenu()}
            onPointerEnter={warmSettingsCache}
            onFocus={warmSettingsCache}
            className={cn(
              'inline-flex h-9 max-w-full shrink-0 cursor-pointer items-center outline-none select-none hover:bg-rail-hover focus-visible:ring-2 focus-visible:ring-accent data-[popup-open]:bg-rail-selected',
              showLabel
                ? 'gap-2 rounded-xl px-2.5 text-[14px] leading-5 font-normal text-sidebar-ink'
                : 'w-9 justify-center rounded-full',
              className,
            )}
          >
            {avatarCircle}
            {showLabel && (
              <span data-account-label="" className="min-w-0 truncate">
                {displayName || m.v15_userMenu_accountMenu()}
              </span>
            )}
          </MenuTrigger>
        }
      />

      <MenuContent
        side={side}
        align={align}
        sideOffset={sideOffset}
        width={avatarSize === 20 ? 'w-60' : 'w-56'}
        finalFocus={(closeType) => createReturnFocusOnKeyboard(triggerRef)(closeType)}
      >
        <MenuGroup>
          {updateReady && (
            <>
              <MenuItem
                icon={<RefreshCw size={16} strokeWidth={1.75} className="text-accent" aria-hidden="true" />}
                onClick={() =>
                  handleMenuAction(() => {
                    if (!desktopUpdatesBridge) return
                    void desktopUpdatesBridge
                      .install()
                      .then((next) => applyDesktopUpdateState(next))
                      .catch(() => {})
                  })
                }
              >
                {m.about_restartToUpdate()}
              </MenuItem>
              <MenuSeparator />
            </>
          )}

          {UserMenuPrimarySection && (
            <UserMenuPrimarySection
              onAction={handleMenuAction}
              onWarmSettings={warmSettingsCache}
            />
          )}

          <MenuSubmenu>
            <MenuSubmenuTrigger
              icon={<SupportIcon size={16} strokeWidth={1.75} aria-hidden="true" />}
            >
              {m.sidebar_support()}
            </MenuSubmenuTrigger>
            <MenuSubmenuContent width="w-48" align="start">
              {UserMenuSupportItems && (
                <UserMenuSupportItems
                  onAction={handleMenuAction}
                  onWarmSettings={warmSettingsCache}
                />
              )}
              <MenuItem
                icon={<InfoIcon size={16} strokeWidth={1.75} aria-hidden="true" />}
                onClick={() => handleMenuAction(() => openSettingsOverlay(router, 'about'))}
              >
                {m.sidebar_about()}
              </MenuItem>
              <MenuSeparator />
              <MenuItem
                icon={<BookText size={16} strokeWidth={1.75} aria-hidden="true" />}
                trailing={
                  <ArrowUpRight
                    size={14}
                    strokeWidth={1.75}
                    className="text-ink-3"
                    aria-hidden="true"
                  />
                }
                onClick={() =>
                  handleMenuAction(() => {
                    void getBrowserHost().openExternal(DOCS_URL).catch(() => {})
                  })
                }
              >
                {m.sidebar_docs()}
              </MenuItem>
            </MenuSubmenuContent>
          </MenuSubmenu>

          {onOpenSettings && (
            <MenuItem
              icon={<SettingsIcon size={16} strokeWidth={1.75} aria-hidden="true" />}
              trailing={settingsShortcut ?? settingsHint}
              onPointerEnter={warmSettingsCache}
              onClick={() => handleMenuAction(onOpenSettings)}
            >
              {m.sidebar_settings()}
            </MenuItem>
          )}

          {workspaceItems?.map((item) => (
            <MenuItem
              key={item.id}
              icon={item.icon}
              trailing={item.trailing}
              danger={item.danger}
              disabled={item.disabled}
              onClick={() => handleMenuAction(item.onSelect)}
            >
              {item.label}
            </MenuItem>
          ))}
        </MenuGroup>

        {UserMenuTeamSection && (
          <UserMenuTeamSection
            onAction={handleMenuAction}
            onWarmSettings={warmSettingsCache}
          />
        )}

        {onLogout && (
          <>
            <MenuSeparator />
            <MenuGroup>
              <MenuItem
                icon={<LogoutIcon size={16} strokeWidth={1.75} aria-hidden="true" />}
                onClick={() => handleMenuAction(onLogout)}
              >
                {m.auth_logout()}
              </MenuItem>
            </MenuGroup>
          </>
        )}
      </MenuContent>
    </Menu>
  )
}

export interface BrandAccountMenuProps {
  readonly teamId?: string
  readonly edition?: Edition
  readonly avatarSize?: UserAccountMenuProps['avatarSize']
  readonly singleCircle?: boolean
  readonly side?: MenuContentProps['side']
  readonly align?: MenuContentProps['align']
  readonly sideOffset?: number
  readonly onOpenSettings?: () => void
  readonly onLogout?: () => void
  readonly onAfterSelect?: () => void
  readonly tabIndex?: number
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
  onAfterSelect,
  tabIndex,
  className,
}: BrandAccountMenuProps) {
  const platformUserQuery = useCurrentUserQuery()
  const dataPlaneUserQuery = useDataPlaneUserQuery({ teamId })
  const workspaceItems = useEditionWorkspaceItems(edition)

  const platformUser = platformUserQuery.data
  const dataPlaneUser = dataPlaneUserQuery.data

  const userProfile: UserAccountProfile = {
    name:
      platformUser?.display_name
      || dataPlaneUser?.display_name
      || platformUser?.username
      || dataPlaneUser?.username
      || platformUser?.email
      || dataPlaneUser?.email
      || '',
    email: platformUser?.email || dataPlaneUser?.email || '',
    avatarUrl: platformUser?.avatar_url || dataPlaneUser?.avatar_url || '',
  }

  return (
    <UserAccountMenu
      user={userProfile}
      edition={edition}
      avatarSize={avatarSize}
      singleCircle={singleCircle}
      workspaceItems={workspaceItems}
      onOpenSettings={onOpenSettings}
      onLogout={onLogout}
      onAfterSelect={onAfterSelect}
      side={side}
      align={align}
      sideOffset={sideOffset}
      tabIndex={tabIndex}
      className={className}
    />
  )
}
