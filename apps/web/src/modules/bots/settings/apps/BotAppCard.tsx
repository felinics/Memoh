import {
  Button,
  IconButton,
  ActionMenu,
  RowLabel,
  SettingsRow,
  SettingsRowLink,
  Spinner,
  cn,
} from '@memohai/ui'
import { ExternalLink, MoreHorizontal, Package, Trash2 } from 'lucide-react'
import type { MouseEvent } from 'react'
import {
  appDisplayDescription,
  appDisplayName,
  appInProgress,
  formatDependencyVersion,
  type AppItem,
  type DependencyWorkspaceState,
} from '@/data'
import { getBrowserHost } from '@/infra/browser-host'
import { useLocale, useMessages } from '@/infra/i18n'
import { SkillIcon } from '@/shared/icons'
import {
  appCanTry,
  appPrimaryAction,
  resolveAppFallbackIconUrl,
  safeExternalHref,
  type AppRowAction,
} from './app-helpers'
import { DependencyIcon } from './DependencyIcon'

export interface BotAppCardProps {
  readonly item: AppItem
  readonly detail?: boolean
  readonly hideVersion?: boolean
  readonly workspaceState?: DependencyWorkspaceState
  readonly busy?: boolean
  readonly ownsStream?: boolean
  readonly onAction: (action: AppRowAction) => void
}

export function BotAppCard({
  item,
  detail = false,
  hideVersion = false,
  workspaceState,
  busy = false,
  ownsStream = false,
  onAction,
}: BotAppCardProps) {
  const m = useMessages()
  const { locale } = useLocale()

  const name = appDisplayName(item, locale)
  const description = appDisplayDescription(item, locale)
  const version = hideVersion ? '' : formatDependencyVersion(item.version)
  const fallbackIconUrl = resolveAppFallbackIconUrl(item)
  const homepageHref = safeExternalHref(item.homepage)

  const discovered = item.status === 'discovered' || !item.installation_id
  const inProgress = appInProgress(item)
  const readonly = workspaceState !== 'running' && workspaceState !== undefined
  const canTry = detail && appCanTry(item, { readonly })
  const primary = appPrimaryAction(item, { busy, ownsStream, readonly }, m)
  const canRemove = !discovered && !inProgress

  function handleHomepageClick(event: MouseEvent<HTMLAnchorElement>) {
    if (homepageHref && getBrowserHost().kind === 'desktop') {
      event.preventDefault()
      void getBrowserHost().openExternal(homepageHref)
    }
  }

  const summary = (
    <>
      <span className="flex size-9 shrink-0 items-center justify-center overflow-hidden rounded-lg bg-hover-soft">
        {item.icon ? (
          <SkillIcon icon={item.icon} />
        ) : fallbackIconUrl ? (
          <DependencyIcon iconUrl={fallbackIconUrl} sizeClass="size-5" />
        ) : (
          <Package size={18} strokeWidth={1.65} className="text-ink-3" aria-hidden="true" />
        )}
      </span>
      <RowLabel
        text={
          <span className="flex min-w-0 flex-wrap items-center gap-x-1.5">
            <span className={detail ? 'wrap-anywhere' : 'truncate'} title={name}>
              {name}
            </span>
            {version && (
              <span className="truncate text-[12px] text-ink-2 tabular-nums" title={version}>
                v{version}
              </span>
            )}
            {homepageHref && (
              <a
                href={homepageHref}
                target="_blank"
                rel="noopener noreferrer"
                aria-label={m.supermarket_homepage()}
                onClick={handleHomepageClick}
                className="pointer-events-auto shrink-0 text-ink-3 hover:text-ink"
              >
                <ExternalLink size={13} strokeWidth={1.75} aria-hidden />
              </a>
            )}
          </span>
        }
        sub={
          <span className={cn('wrap-anywhere', !detail && 'line-clamp-1')}>
            {description || m.supermarket_noDescription()}
          </span>
        }
      />
    </>
  )

  return (
    <SettingsRow first stack={detail ? 'sm' : 'never'} summary>
      {detail ? (
        <div className="flex min-w-0 flex-1 items-center gap-3">{summary}</div>
      ) : (
        <SettingsRowLink label={name} onClick={() => onAction('open')}>
          {summary}
        </SettingsRowLink>
      )}

      <div className={cn(
        'relative flex flex-wrap items-center justify-end gap-1.5',
        detail ? 'max-w-full' : 'max-w-[50%]',
      )}>
        {inProgress && <Spinner size="xs" className="text-ink-2" />}
        {canTry && (
          <Button size="xs" variant="secondary" onClick={() => onAction('tryIt')}>
            {m.apps_action_tryIt()}
          </Button>
        )}
        {primary && (
          <Button
            size="xs"
            variant={detail ? primary.variant : 'secondary'}
            disabled={primary.disabled}
            onClick={() => onAction(primary.action)}
          >
            {primary.label}
          </Button>
        )}
        <ActionMenu
          trigger={
            <IconButton label={m.common_actions()} size="xs" quiet>
              <MoreHorizontal size={14} strokeWidth={1.7} aria-hidden />
            </IconButton>
          }
          content={{ align: 'end' }}
          items={[
            {
              id: 'open',
              label: m.apps_action_open(),
              icon: <ExternalLink size={14} strokeWidth={1.7} aria-hidden />,
              onSelect: () => onAction('openSupermarket'),
            },
            canRemove && {
              id: 'remove',
              label: m.apps_action_remove(),
              icon: <Trash2 size={14} strokeWidth={1.7} aria-hidden />,
              separate: true,
              destructive: true,
              disabled: busy || readonly,
              onSelect: () => onAction('remove'),
            },
          ]}
        />
      </div>
    </SettingsRow>
  )
}
