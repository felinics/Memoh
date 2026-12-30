import { ChevronRight, Folder } from 'lucide-react'
import { useState, type KeyboardEvent } from 'react'
import { Button, Spinner, cn } from '@memohai/ui'
import { apiErrorStatus, resolveApiErrorMessage, useBotWorkdirDirectoriesQuery } from '@/data'
import { type Messages, useMessages } from '@/infra/i18n'

export interface DirectoryPickerProps {
  readonly botId: string
  readonly teamId?: string
  readonly targetId?: string
  readonly rootPath?: string
  readonly rootLabel: string
  readonly selectedPath: string
  readonly onSelect: (path: string) => void
}

interface DirectoryPickerNodeProps {
  readonly botId: string
  readonly teamId?: string
  readonly targetId: string
  readonly path: string
  readonly name: string
  readonly depth: number
  readonly selectedPath: string
  readonly expandOnMount?: boolean
  readonly onSelect: (path: string) => void
}

function resolveBrowseErrorMessage(error: unknown, m: Messages): string {
  const status = apiErrorStatus(error)
  if (status === 503) return m.bots_folders_form_browseUnreachable()
  if (status === 403) return m.bots_folders_form_browseForbidden()
  return resolveApiErrorMessage(error, m.bots_folders_form_browseFailed())
}

function DirectoryPickerNode({
  botId,
  teamId,
  targetId,
  path,
  name,
  depth,
  selectedPath,
  expandOnMount = false,
  onSelect,
}: DirectoryPickerNodeProps) {
  const m = useMessages()
  const [expanded, setExpanded] = useState(expandOnMount)

  const directoriesQuery = useBotWorkdirDirectoriesQuery(
    botId,
    {
      workspace_target_id: targetId,
      path: path || undefined,
    },
    {
      enabled: expanded,
      teamId,
    },
  )

  const resolvedPath = directoriesQuery.data?.path ?? path
  const children = (directoriesQuery.data?.directories ?? [])
    .filter(
      (entry) =>
        Boolean((entry.name ?? '').trim())
        && Boolean(entry.path)
        && !(entry.name ?? '').startsWith('.'),
    )
    .map((entry) => ({
      name: entry.name ?? '',
      path: entry.path ?? '',
    }))
    .sort((left, right) => left.name.localeCompare(right.name))

  const isSelected = Boolean(resolvedPath) && selectedPath === resolvedPath
  const isLoading = expanded && directoriesQuery.isPending
  const hasError = expanded && directoriesQuery.isError

  function handleRowClick() {
    if (resolvedPath) {
      onSelect(resolvedPath)
    }
    if (!expanded) {
      setExpanded(true)
    }
  }

  function handleRowKeyDown(event: KeyboardEvent<HTMLDivElement>) {
    if (event.key === 'Enter' || event.key === ' ') {
      event.preventDefault()
      handleRowClick()
    }
  }

  return (
    <div>
      <div
        role="button"
        tabIndex={0}
        onClick={handleRowClick}
        onKeyDown={handleRowKeyDown}
        style={{ paddingLeft: `${depth * 16 + 8}px` }}
        className={cn(
          'flex min-h-8 cursor-pointer items-center gap-1.5 rounded-lg pr-2.5 text-[13px] outline-none select-none focus-visible:ring-2 focus-visible:ring-accent',
          isSelected
            ? 'bg-selected font-medium text-ink'
            : 'text-ink-2 hover:bg-hover-soft hover:text-ink',
        )}
      >
        <button
          type="button"
          tabIndex={-1}
          aria-label={expanded ? m.chat_runtimeProject_collapse() : m.chat_runtimeProject_expand()}
          onClick={(event) => {
            event.stopPropagation()
            setExpanded((prev) => !prev)
          }}
          className="flex size-5 shrink-0 items-center justify-center rounded text-ink-3 hover:text-ink"
        >
          {isLoading ? (
            <Spinner size="xs" />
          ) : (
            <ChevronRight
              size={14}
              strokeWidth={1.65}
              className={cn(
                'transition-transform duration-150',
                expanded && (directoriesQuery.isSuccess || hasError) && 'rotate-90',
              )}
              aria-hidden="true"
            />
          )}
        </button>

        <Folder size={14} strokeWidth={1.6} className="shrink-0 text-ink-3" aria-hidden="true" />
        <span className="min-w-0 flex-1 truncate">{name}</span>
      </div>

      {expanded && (
        <div>
          {hasError ? (
            <div
              style={{ paddingLeft: `${(depth + 1) * 16 + 12}px` }}
              className="flex items-center justify-between gap-2 py-1.5 pr-2.5 text-[12px]"
            >
              <span className="min-w-0 flex-1 truncate text-danger">
                {resolveBrowseErrorMessage(directoriesQuery.error, m)}
              </span>
              <Button
                type="button"
                variant="ghost"
                size="xs"
                onClick={(event) => {
                  event.stopPropagation()
                  void directoriesQuery.refetch()
                }}
              >
                {m.bots_folders_form_browseRetry()}
              </Button>
            </div>
          ) : directoriesQuery.isSuccess && children.length === 0 ? (
            <div
              style={{ paddingLeft: `${(depth + 1) * 16 + 12}px` }}
              className="py-1 pr-2.5 text-[12px] text-ink-3"
            >
              {m.bots_folders_form_browseEmpty()}
            </div>
          ) : (
            children.map((child) => (
              <DirectoryPickerNode
                key={child.path}
                botId={botId}
                teamId={teamId}
                targetId={targetId}
                path={child.path}
                name={child.name}
                depth={depth + 1}
                selectedPath={selectedPath}
                onSelect={onSelect}
              />
            ))
          )}
        </div>
      )}
    </div>
  )
}

export function DirectoryPicker({
  botId,
  teamId,
  targetId = 'native',
  rootPath = '',
  rootLabel,
  selectedPath,
  onSelect,
}: DirectoryPickerProps) {
  return (
    <div className="overflow-hidden rounded-xl border border-line bg-rail">
      <div className="scroll-thin max-h-56 overflow-y-auto p-1">
        <DirectoryPickerNode
          key={`${botId}:${targetId}:${rootPath}`}
          botId={botId}
          teamId={teamId}
          targetId={targetId}
          path={rootPath}
          name={rootLabel}
          depth={0}
          selectedPath={selectedPath}
          expandOnMount
          onSelect={onSelect}
        />
      </div>
    </div>
  )
}
