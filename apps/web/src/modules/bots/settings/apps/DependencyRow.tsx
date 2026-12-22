import {
  Button,
  Collapse,
  IconButton,
  ActionMenu,
  RowLabel,
  SettingsRow,
  Spinner,
  Tooltip,
  cn,
} from '@memohai/ui'
import { ChevronDown, ChevronRight, Download, FileCode, MoreHorizontal, RotateCw, Undo2 } from 'lucide-react'
import { useState } from 'react'
import {
  dependencyText,
  formatDependencyVersion,
  type DependencyItem,
  type DependencyWorkspaceState,
} from '@/data'
import { useLocale, useMessages } from '@/infra/i18n'
import { ErrorCorrelation } from '@/shared/errors'
import {
  dependencyMenuActions,
  dependencyPrimaryAction,
  dependencyStatusBadge,
  resolveDependencyIconUrl,
  resolveDependencyLastError,
  type DependencyMenuAction,
  type DependencyMenuActionKind,
  type DependencyPrimaryAction,
} from './app-helpers'
import { DependencyIcon } from './DependencyIcon'

export interface DependencyRowProps {
  readonly item: DependencyItem
  readonly workspaceState?: DependencyWorkspaceState
  readonly busy?: boolean
  readonly ownsStream?: boolean
  readonly shared?: boolean
  readonly appDescription?: string
  readonly versionRow?: boolean
  readonly onPrimary: (action: DependencyPrimaryAction) => void
  readonly onMenu: (action: DependencyMenuAction) => void
}

function renderMenuIcon(kind: DependencyMenuActionKind) {
  switch (kind) {
    case 'install':
      return <Download size={14} strokeWidth={1.7} aria-hidden="true" />
    case 'reinstall':
      return <RotateCw size={14} strokeWidth={1.7} aria-hidden="true" />
    case 'rollback':
      return <Undo2 size={14} strokeWidth={1.7} aria-hidden="true" />
    default:
      return <FileCode size={14} strokeWidth={1.7} aria-hidden="true" />
  }
}

export function DependencyRow({
  item,
  workspaceState,
  busy = false,
  ownsStream = false,
  shared = false,
  appDescription,
  versionRow = false,
  onPrimary,
  onMenu,
}: DependencyRowProps) {
  const m = useMessages()
  const { locale } = useLocale()
  const [errorOpen, setErrorOpen] = useState(false)

  const name = dependencyText(item, 'name', locale)
  const description = dependencyText(item, 'description', locale)
  const version = formatDependencyVersion(item.installed_version)
  const iconUrl = resolveDependencyIconUrl(item)
  const badge = dependencyStatusBadge(item, m)
  const failed = item.status === 'failed'
  const lastError = resolveDependencyLastError(item, m)

  const primary = dependencyPrimaryAction(item, workspaceState, { ownsStream }, m)
  const menu = dependencyMenuActions(item, workspaceState, m)

  const primaryDisabled = Boolean(
    primary && (primary.disabled || (busy && primary.kind !== 'viewProgress')),
  )

  function isMenuDisabled(action: DependencyMenuAction): boolean {
    return action.disabled || (busy && action.kind !== 'viewScript')
  }

  // App updates already include eligible packages. The package menu still allows a specific version.
  const versionUpdate = primary?.kind === 'update' ? primary : null
  const showVersion = versionRow && Boolean(version)
  const showStatus = !version || badge.variant !== 'ok'
  const status = (
    <span
      className={cn(
        'inline-flex items-center gap-1',
        badge.variant === 'danger' && 'text-danger',
        badge.variant === 'warning' && 'text-status-warning',
      )}
      tabIndex={badge.tooltip ? 0 : undefined}
    >
      {badge.spinner && <Spinner size="xs" />}
      {badge.label}
    </span>
  )
  const hasDetails = (!versionRow && Boolean(version)) || showStatus || item.retired || shared
  const details = hasDetails ? (
    <span className="flex flex-wrap items-center gap-x-2 gap-y-0.5">
      {!versionRow && version && <span className="tabular-nums">{version}</span>}
      {showStatus && (badge.tooltip ? (
        <Tooltip label={badge.tooltip} side="bottom">{status}</Tooltip>
      ) : status)}
      {item.retired && <span>{m.bots_dependencies_status_retired()}</span>}
      {shared && <span>{m.apps_dependency_shared()}</span>}
    </span>
  ) : undefined
  const showDescription = description && description !== appDescription

  return (
    <SettingsRow
      stack={versionRow ? 'never' : 'sm'}
      align={failed && lastError ? 'start' : 'center'}
      summary={Boolean(hasDetails || showDescription)}
    >
      <div className="flex min-w-0 flex-1 items-center gap-3">
        {!versionRow && (
          <span className="flex size-9 shrink-0 items-center justify-center rounded-lg bg-hover-soft">
            <DependencyIcon iconUrl={iconUrl} sizeClass="size-5" />
          </span>
        )}

        <div className="min-w-0 flex-1">
          <RowLabel
            text={versionRow
              ? showVersion ? m.bots_dependencies_confirm_version() : m.common_status()
              : name}
            sub={showDescription ? (
              <>
                {details}
                <span className="block break-words">{description}</span>
              </>
            ) : details}
          />

          {failed && lastError && (
            <div className="mt-1">
              <button
                type="button"
                aria-expanded={errorOpen}
                onClick={() => setErrorOpen((prev) => !prev)}
                className="-ml-1 inline-flex items-center gap-1 rounded-md px-1 py-0.5 text-[12px] font-medium text-ink-2 outline-none hover:bg-hover-soft hover:text-ink focus-visible:bg-hover-soft"
              >
                <ChevronRight
                  size={13}
                  strokeWidth={1.75}
                  aria-hidden="true"
                  className={cn('transition-transform duration-150', errorOpen && 'rotate-90')}
                />
                <span>{m.bots_dependencies_errorDetails()}</span>
              </button>
              <Collapse open={errorOpen}>
                <div className="mt-1 space-y-1.5 rounded-xl border border-line bg-code p-2.5">
                  <pre className="m-0 max-h-40 overflow-y-auto font-mono text-[12px] leading-relaxed break-all whitespace-pre-wrap text-danger select-text">
                    {lastError}
                  </pre>
                  <ErrorCorrelation error={item} compact />
                </div>
              </Collapse>
            </div>
          )}
        </div>
      </div>

      {(primary || showVersion || menu.length > 0) && (
        <div className={cn(
          'flex flex-wrap items-center justify-end gap-1.5',
          versionRow && 'max-w-[60%]',
        )}>
          {primary && !versionUpdate && (
            <Button
              size="xs"
              variant={primary.variant}
              disabled={primaryDisabled}
              onClick={() => onPrimary(primary)}
            >
              {primary.label}
            </Button>
          )}

          {versionUpdate || menu.length > 0 ? (
            <ActionMenu
              trigger={showVersion ? (
                <Button
                  variant="ghost"
                  size="sm"
                  trailingIcon={<ChevronDown size={14} strokeWidth={1.75} aria-hidden />}
                  className="min-w-0 max-w-full px-2"
                >
                  <span className="truncate tabular-nums">{version}</span>
                </Button>
              ) : (
                <IconButton label={m.common_actions()} size="xs" quiet>
                  <MoreHorizontal size={14} strokeWidth={1.7} aria-hidden />
                </IconButton>
              )}
              content={{ align: 'end' }}
              items={[
                versionUpdate && {
                  id: 'update',
                  label: versionUpdate.label,
                  icon: <Download size={14} strokeWidth={1.7} aria-hidden />,
                  disabled: primaryDisabled,
                  onSelect: () => onPrimary(versionUpdate),
                },
                ...menu.map(action => ({
                  id: action.kind,
                  label: action.label,
                  icon: renderMenuIcon(action.kind),
                  destructive: action.destructive,
                  separate: action.separatorBefore,
                  disabled: isMenuDisabled(action),
                  onSelect: () => onMenu(action),
                })),
              ]}
            />
          ) : showVersion ? (
            <span className="truncate text-[13px] text-ink-2 tabular-nums">{version}</span>
          ) : null}
        </div>
      )}
    </SettingsRow>
  )
}
